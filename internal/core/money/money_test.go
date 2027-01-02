package money_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/collab"
	"github.com/develoFavour/orbit-backend/internal/core/delivery"
	"github.com/develoFavour/orbit-backend/internal/core/fleet"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/core/money"
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/migrations"
)

const (
	platformEmail    = "platform@orbit.test"
	platformPassword = "platform-password-1234"
	userPassword     = "a-long-user-password"
	moneyTestDB      = "orbit_money_test"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t.UTC()
}

func (c *testClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d).UTC()
	return c.t
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func swapDatabase(t *testing.T, dsn, dbname string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse ORBIT_TEST_DATABASE_URL: %v", err)
	}
	u.Path = "/" + dbname
	return u.String()
}

// integrationServer creates a dedicated database, applies the real migrations
// and returns an HTTP handler wired like cmd/core plus the connection pool.
func integrationServer(t *testing.T, clock *testClock) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("ORBIT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORBIT_TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	adminDSN := swapDatabase(t, dsn, "postgres")
	testDSN := swapDatabase(t, dsn, moneyTestDB)

	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+moneyTestDB+` WITH (FORCE)`); err != nil {
		admin.Close()
		t.Fatalf("drop old test database: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+moneyTestDB); err != nil {
		admin.Close()
		t.Fatalf("create test database: %v", err)
	}
	admin.Close()

	var pool *pgxpool.Pool
	t.Cleanup(func() {
		if pool != nil {
			pool.Close()
		}
		dropCtx, dropCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer dropCancel()
		if cleanupAdmin, err := pgxpool.New(dropCtx, adminDSN); err == nil {
			_, _ = cleanupAdmin.Exec(dropCtx, `DROP DATABASE IF EXISTS `+moneyTestDB+` WITH (FORCE)`)
			cleanupAdmin.Close()
		}
	})

	pool, err = postgres.Connect(ctx, testDSN, 24, testLogger())
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	if _, err := postgres.Migrate(ctx, pool, migrations.FS, testLogger()); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	if created, err := identity.BootstrapPlatformAdmin(ctx, pool, platformEmail, platformPassword); err != nil || !created {
		t.Fatalf("bootstrap platform admin: created=%v err=%v", created, err)
	}

	return handlerWithPool(pool, clock), pool
}

// handlerWithPool builds the Core HTTP surface on top of an existing pool so
// tests can replay requests under a throwaway non-superuser role.
func handlerWithPool(pool *pgxpool.Pool, clock *testClock) http.Handler {
	authSvc := &auth.Service{Pool: pool}
	identitySvc := identity.NewService(pool, authSvc)
	fleetSvc := fleet.NewService(pool, authSvc)
	deliverySvc := delivery.NewService(pool, authSvc)
	collabSvc := collab.NewService(pool, authSvc)
	moneySvc := money.NewService(pool, authSvc)
	deliverySvc.Now = clock.Now
	collabSvc.Now = clock.Now
	moneySvc.Now = clock.Now
	return core.NewServer(testLogger(), pool, core.BuildInfo{Version: "test"},
		core.WithIdentity(identitySvc),
		core.WithFleet(fleetSvc),
		core.WithDeliveries(deliverySvc),
		core.WithCollab(collabSvc),
		core.WithMoney(moneySvc)).Handler()
}

func call(t *testing.T, h http.Handler, method, path, token string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(payload)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func mustStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) map[string]any {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, want, rec.Body.String())
	}
	if rec.Code == http.StatusNoContent || rec.Body.Len() == 0 {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON (%q): %v", rec.Body.String(), err)
	}
	return out
}

func sameJSON(a, b []byte) bool {
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func wantErr(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	body := mustStatus(t, rec, status)
	errObj, ok := body["error"].(map[string]any)
	if !ok {
		t.Fatalf("error envelope missing: %v", body)
	}
	if errObj["code"] != code {
		t.Fatalf("error code = %v, want %s (body %v)", errObj["code"], code, body)
	}
	if errObj["request_id"] == nil || errObj["request_id"] == "" {
		t.Errorf("error envelope has no request_id: %v", errObj)
	}
}

func decodeTime(t *testing.T, raw any) time.Time {
	t.Helper()
	s, ok := raw.(string)
	if !ok {
		t.Fatalf("timestamp value is %T (%v), want string", raw, raw)
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatalf("parse timestamp %q: %v", s, err)
	}
	return parsed.UTC()
}

func platformLogin(t *testing.T, h http.Handler) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/platform/auth/login", "", map[string]string{
		"email":    platformEmail,
		"password": platformPassword,
	}, nil)
	return mustStatus(t, rec, http.StatusOK)["token"].(string)
}

type onboarded struct {
	tenantID   string
	slug       string
	email      string
	adminToken string
}

func onboardTenant(t *testing.T, h http.Handler, platformToken, slug string) onboarded {
	t.Helper()
	email := "admin@" + slug + ".test"
	rec := call(t, h, http.MethodPost, "/v1/platform/tenants", platformToken, map[string]string{
		"slug":        slug,
		"name":        "Tenant " + slug,
		"country":     "NG",
		"currency":    "NGN",
		"admin_email": email,
	}, nil)
	body := mustStatus(t, rec, http.StatusCreated)
	tenant := body["tenant"].(map[string]any)
	secret := body["activation_secret"].(string)

	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": slug,
		"email":       email,
		"secret":      secret,
		"password":    userPassword,
	}, nil)
	activated := mustStatus(t, rec, http.StatusOK)
	return onboarded{
		tenantID:   tenant["id"].(string),
		slug:       slug,
		email:      email,
		adminToken: activated["token"].(string),
	}
}

func loginUser(t *testing.T, h http.Handler, slug, email string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": slug,
		"email":       email,
		"password":    userPassword,
	}, nil)
	return mustStatus(t, rec, http.StatusOK)["token"].(string)
}

func createUser(t *testing.T, h http.Handler, adminToken, email, role string) string {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/users", adminToken, map[string]string{
		"email": email, "password": userPassword, "role": role,
	}, nil)
	user := mustStatus(t, rec, http.StatusCreated)["user"].(map[string]any)
	return user["id"].(string)
}

func createVehicle(t *testing.T, h http.Handler, token, plate string) map[string]any {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/vehicles", token, map[string]any{
		"plate": plate, "kind": "truck", "capacity_kg": 1200,
	}, nil)
	return mustStatus(t, rec, http.StatusCreated)["vehicle"].(map[string]any)
}

func deliveryPayload(start time.Time) map[string]any {
	return map[string]any{
		"pickup_address":       "12 Allen Avenue, Ikeja",
		"dropoff_address":      "4 Adeola Odeku, Victoria Island",
		"window_start":         start.UTC().Format(time.RFC3339),
		"window_end":           start.Add(2 * time.Hour).UTC().Format(time.RFC3339),
		"consignee_name":       "Chidi Okafor",
		"consignee_phone":      "+2348012345678",
		"declared_value_minor": 2500000,
	}
}

func createDelivery(t *testing.T, h http.Handler, token string, start time.Time) map[string]any {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/deliveries", token, deliveryPayload(start), nil)
	return mustStatus(t, rec, http.StatusCreated)["delivery"].(map[string]any)
}

func offerPayload(toTenantID string, price int64, termDays int, expiresAt time.Time) map[string]any {
	return map[string]any{
		"to_tenant_id": toTenantID,
		"price_minor":  price,
		"term_days":    termDays,
		"expires_at":   expiresAt.UTC().Format(time.RFC3339),
	}
}

func createOffer(t *testing.T, h http.Handler, token, deliveryID string, body map[string]any, headers map[string]string) map[string]any {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/deliveries/"+deliveryID+"/offers", token, body, headers)
	return mustStatus(t, rec, http.StatusCreated)["offer"].(map[string]any)
}

func acceptOffer(t *testing.T, h http.Handler, token, offerID string, headers map[string]string) map[string]any {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", token, nil, headers)
	return mustStatus(t, rec, http.StatusCreated)
}

func podAt(t *testing.T, h http.Handler, token, deliveryID string, completedAt time.Time, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/v1/deliveries/"+deliveryID+"/pod", token,
		map[string]any{"completed_at": completedAt.UTC().Format(time.RFC3339)}, headers)
}

type testWorld struct {
	h                  http.Handler
	pool               *pgxpool.Pool
	testDSN            string
	clock              *testClock
	platformToken      string
	alpha, beta, gamma onboarded
	alphaDispatcherID  string
	alphaDispatcher    string
	alphaReadOnly      string
	betaDispatcherID   string
	betaDispatcher     string
	betaAdmin          string
	gammaDispatcherID  string
	gammaDispatcher    string
}

func newWorld(t *testing.T) *testWorld {
	t.Helper()
	clock := &testClock{t: time.Now().UTC().Truncate(time.Second)}
	h, pool := integrationServer(t, clock)
	pt := platformLogin(t, h)
	alpha := onboardTenant(t, h, pt, "alpha")
	beta := onboardTenant(t, h, pt, "beta")
	gamma := onboardTenant(t, h, pt, "gamma")
	alphaDispID := createUser(t, h, alpha.adminToken, "dispatcher@alpha.test", "dispatcher")
	createUser(t, h, alpha.adminToken, "read_only@alpha.test", "read_only")
	betaDispID := createUser(t, h, beta.adminToken, "dispatcher@beta.test", "dispatcher")
	gammaDispID := createUser(t, h, gamma.adminToken, "dispatcher@gamma.test", "dispatcher")
	return &testWorld{
		h:                 h,
		pool:              pool,
		testDSN:           swapDatabase(t, os.Getenv("ORBIT_TEST_DATABASE_URL"), moneyTestDB),
		clock:             clock,
		platformToken:     pt,
		alpha:             alpha,
		beta:              beta,
		gamma:             gamma,
		alphaDispatcherID: alphaDispID,
		alphaDispatcher:   loginUser(t, h, "alpha", "dispatcher@alpha.test"),
		alphaReadOnly:     loginUser(t, h, "alpha", "read_only@alpha.test"),
		betaDispatcherID:  betaDispID,
		betaDispatcher:    loginUser(t, h, "beta", "dispatcher@beta.test"),
		betaAdmin:         loginUser(t, h, "beta", beta.email),
		gammaDispatcherID: gammaDispID,
		gammaDispatcher:   loginUser(t, h, "gamma", "dispatcher@gamma.test"),
	}
}

type rlsWorld struct {
	w       *testWorld
	pool    *pgxpool.Pool
	handler http.Handler
	role    string
}

// newRLSWorld creates a throwaway LOGIN role with no superuser or bypassrls
// attribute, grants it ordinary privileges on the core schema and returns a
// pool + handler running every request as that role. RLS is ENABLEd and
// FORCEd on every tenant table, so the caller sees only what policies allow.
func (w *testWorld) newRLSWorld(t *testing.T) *rlsWorld {
	t.Helper()
	ctx := context.Background()
	role := fmt.Sprintf("orbit_money_rls_%d", time.Now().UnixNano())
	quotedRole := pgx.Identifier{role}.Sanitize()
	password := "orbit-rls-password-1234"
	if _, err := w.pool.Exec(ctx, `CREATE ROLE `+quotedRole+
		` LOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE PASSWORD '`+password+`'`); err != nil {
		t.Fatalf("create rls role: %v", err)
	}
	t.Cleanup(func() {
		_, _ = w.pool.Exec(context.Background(), `DROP OWNED BY `+quotedRole)
		_, _ = w.pool.Exec(context.Background(), `DROP ROLE `+quotedRole)
	})
	for _, stmt := range []string{
		`GRANT CONNECT ON DATABASE ` + pgx.Identifier{moneyTestDB}.Sanitize() + ` TO ` + quotedRole,
		`GRANT USAGE ON SCHEMA core TO ` + quotedRole,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA core TO ` + quotedRole,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA core TO ` + quotedRole,
		`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA core TO ` + quotedRole,
	} {
		if _, err := w.pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("grant rls privileges: %v", err)
		}
	}
	u, err := url.Parse(w.testDSN)
	if err != nil {
		t.Fatalf("parse test dsn: %v", err)
	}
	u.User = url.UserPassword(role, password)
	rolePool, err := postgres.Connect(ctx, u.String(), 8, testLogger())
	if err != nil {
		t.Fatalf("connect rls role: %v", err)
	}
	t.Cleanup(rolePool.Close)
	return &rlsWorld{
		w:       w,
		pool:    rolePool,
		handler: handlerWithPool(rolePool, w.clock),
		role:    role,
	}
}

// withTenant runs fn inside a transaction as the throwaway role with the
// same RLS settings store.WithTenant applies.
func (r *rlsWorld) withTenant(tenantID string, fn func(pgx.Tx) error) (err error) {
	ctx := context.Background()
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() {
		if p := recover(); p != nil {
			_ = tx.Rollback(ctx)
			panic(p)
		}
		if err != nil {
			_ = tx.Rollback(ctx)
		}
	}()
	if _, err = tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('app.platform_admin', 'false', true)`); err != nil {
		return err
	}
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *rlsWorld) count(t *testing.T, tenantID, query string, args ...any) int {
	t.Helper()
	var n int
	if err := r.withTenant(tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), query, args...).Scan(&n)
	}); err != nil {
		t.Fatalf("rls count %q as %s: %v", query, tenantID, err)
	}
	return n
}

// setGrantExpiry rewrites expires_at as the test superuser. The production
// trigger keeps grants immutable; the test disables it only for the update so
// a grant can be placed at a chosen expiry boundary without waiting hours.
func (w *testWorld) setGrantExpiry(t *testing.T, grantID string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	tx, err := w.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin set grant expiry: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `ALTER TABLE core.grants DISABLE TRIGGER grants_immutable_columns`); err != nil {
		t.Fatalf("disable grant trigger: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE core.grants SET expires_at = $2 WHERE id = $1`, grantID, at); err != nil {
		t.Fatalf("set grant expiry: %v", err)
	}
	if _, err := tx.Exec(ctx, `ALTER TABLE core.grants ENABLE TRIGGER grants_immutable_columns`); err != nil {
		t.Fatalf("re-enable grant trigger: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit set grant expiry: %v", err)
	}
}

func (w *testWorld) count(t *testing.T, query string, args ...any) int {
	t.Helper()
	var n int
	if err := w.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}

func (w *testWorld) assign(t *testing.T, token, deliveryID, vehicleID string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, w.h, http.MethodPost, "/v1/deliveries/"+deliveryID+"/assignments",
		token, map[string]any{"vehicle_id": vehicleID}, nil)
}

func (w *testWorld) auditCount(t *testing.T, tenantID, deliveryID, action string) int {
	t.Helper()
	return w.count(t, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND subject_type = 'delivery'
		   AND subject_id = $2 AND action = $3`, tenantID, deliveryID, action)
}

func (w *testWorld) auditActor(t *testing.T, tenantID, deliveryID, action string) string {
	t.Helper()
	var actor string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT actor_id::text FROM core.audit_events
		 WHERE tenant_id = $1 AND subject_type = 'delivery'
		   AND subject_id = $2 AND action = $3
		 ORDER BY id DESC LIMIT 1`, tenantID, deliveryID, action).Scan(&actor); err != nil {
		t.Fatalf("audit actor for %s/%s: %v", deliveryID, action, err)
	}
	return actor
}

type eventRow struct {
	Seq       int
	EventType string
	At        time.Time
	Payload   []byte
}

func (w *testWorld) events(t *testing.T, obligationID string) []eventRow {
	t.Helper()
	rows, err := w.pool.Query(context.Background(), `
		SELECT seq, event_type, at, payload
		  FROM core.obligation_events
		 WHERE obligation_id = $1
		 ORDER BY seq`, obligationID)
	if err != nil {
		t.Fatalf("query obligation events: %v", err)
	}
	defer rows.Close()
	var out []eventRow
	for rows.Next() {
		var e eventRow
		if err := rows.Scan(&e.Seq, &e.EventType, &e.At, &e.Payload); err != nil {
			t.Fatalf("scan obligation event: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("obligation events rows: %v", err)
	}
	return out
}

func (w *testWorld) setupGrantedDelivery(t *testing.T, windowStart time.Time, price int64, termDays int, vehiclePlate string) (deliveryID, offerID, grantID, obligationID, assignmentID string) {
	t.Helper()
	h := w.h
	t0 := w.clock.Now()
	d := createDelivery(t, h, w.alphaDispatcher, windowStart)
	deliveryID = d["id"].(string)
	offer := createOffer(t, h, w.alphaDispatcher, deliveryID,
		offerPayload(w.beta.tenantID, price, termDays, t0.Add(2*time.Hour)), nil)
	offerID = offer["id"].(string)
	accepted := acceptOffer(t, h, w.betaDispatcher, offerID, nil)
	grantID = accepted["grant"].(map[string]any)["id"].(string)
	obligationID = accepted["obligation"].(map[string]any)["id"].(string)
	v := createVehicle(t, h, w.betaAdmin, vehiclePlate)
	assign := mustStatus(t, w.assign(t, w.betaDispatcher, deliveryID, v["id"].(string)), http.StatusCreated)
	assignmentID = assign["assignment"].(map[string]any)["id"].(string)
	return deliveryID, offerID, grantID, obligationID, assignmentID
}

func TestFulfilmentLifecycleClaimsAndConfirmation(t *testing.T) {
	w := newWorld(t)
	h := w.h
	t0 := w.clock.Now()
	base := t0.Add(24 * time.Hour)

	d := createDelivery(t, h, w.alphaDispatcher, base)
	dID := d["id"].(string)

	// Auth and role boundaries for POD.
	podPath := "/v1/deliveries/" + dID + "/pod"
	wantErr(t, call(t, h, http.MethodPost, podPath, "", map[string]any{"completed_at": t0.Format(time.RFC3339)}, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	wantErr(t, call(t, h, http.MethodPost, podPath, w.platformToken, map[string]any{"completed_at": t0.Format(time.RFC3339)}, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, podPath, w.alphaReadOnly, map[string]any{"completed_at": t0.Format(time.RFC3339)}, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, podPath, w.alphaDispatcher, map[string]any{"completed_at": "tomorrow"}, nil),
		http.StatusBadRequest, "INVALID_COMPLETED_AT")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/not-a-uuid/pod", w.alphaDispatcher,
		map[string]any{"completed_at": t0.Format(time.RFC3339)}, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	// POD on an OPEN delivery with no assignment is a conflict.
	wantErr(t, podAt(t, h, w.alphaDispatcher, dID, t0, nil), http.StatusConflict, "DELIVERY_NOT_ASSIGNED")

	// Offer, accept, and early claim (obligation still EXPECTED) is refused.
	offer := createOffer(t, h, w.alphaDispatcher, dID,
		offerPayload(w.beta.tenantID, 1500000, 2, t0.Add(2*time.Hour)), nil)
	offerID := offer["id"].(string)
	accepted := acceptOffer(t, h, w.betaDispatcher, offerID, nil)
	grantID := accepted["grant"].(map[string]any)["id"].(string)
	obligationID := accepted["obligation"].(map[string]any)["id"].(string)
	if accepted["obligation"].(map[string]any)["status"] != "EXPECTED" {
		t.Fatalf("accepted obligation = %v", accepted["obligation"])
	}
	claimPath := "/v1/obligations/" + obligationID + "/claims"
	confirmPath := "/v1/obligations/" + obligationID + "/confirm"
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": "EARLY"}, nil),
		http.StatusConflict, "OBLIGATION_NOT_CLAIMABLE")

	vB := createVehicle(t, h, w.betaAdmin, "BETA-POD-1")
	assign := mustStatus(t, w.assign(t, w.betaDispatcher, dID, vB["id"].(string)), http.StatusCreated)
	assignment := assign["assignment"].(map[string]any)
	assignmentID := assignment["id"].(string)
	if assignment["grant_id"] != grantID || assignment["tenant_id"] != w.beta.tenantID {
		t.Fatalf("assignment = %v", assignment)
	}

	// Guards: future completion, completion before the assignment, wrong
	// assignee, and another tenant.
	tPod := w.clock.Advance(time.Hour)
	wantErr(t, podAt(t, h, w.betaDispatcher, dID, tPod.Add(time.Hour), nil),
		http.StatusBadRequest, "COMPLETED_AT_IN_FUTURE")
	wantErr(t, podAt(t, h, w.betaDispatcher, dID, t0.Add(-time.Minute), nil),
		http.StatusBadRequest, "COMPLETED_AT_BEFORE_ASSIGNMENT")
	wantErr(t, podAt(t, h, w.alphaDispatcher, dID, tPod, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, podAt(t, h, w.gammaDispatcher, dID, tPod, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// B submits POD with an idempotency key.
	podKey := map[string]string{"Idempotency-Key": "pod-1"}
	podRec := podAt(t, h, w.betaDispatcher, dID, tPod, podKey)
	podBody := mustStatus(t, podRec, http.StatusOK)
	podDelivery := podBody["delivery"].(map[string]any)
	if podDelivery["status"] != "DELIVERED" || podDelivery["effective_status"] != "DELIVERED" {
		t.Errorf("POD delivery status = %v / %v", podDelivery["status"], podDelivery["effective_status"])
	}
	if !decodeTime(t, podDelivery["pod_at"]).Equal(tPod) {
		t.Errorf("pod_at = %v, want %v", podDelivery["pod_at"], tPod)
	}
	if podDelivery["current_assignment"] != nil {
		t.Errorf("POD current_assignment = %v, want null", podDelivery["current_assignment"])
	}
	podAssignment := podBody["assignment"].(map[string]any)
	if podAssignment["id"] != assignmentID || podAssignment["tenant_id"] != w.beta.tenantID {
		t.Errorf("POD assignment = %v", podAssignment)
	}
	if !decodeTime(t, podAssignment["released_at"]).Equal(tPod) {
		t.Errorf("assignment released_at = %v, want %v", podAssignment["released_at"], tPod)
	}
	podObligation := podBody["obligation"].(map[string]any)
	if podObligation["id"] != obligationID || podObligation["status"] != "DUE" ||
		podObligation["kind"] != "SUBCONTRACT" || podObligation["currency"] != "NGN" ||
		podObligation["amount_minor"].(float64) != 1500000 || podObligation["term_days"].(float64) != 2 {
		t.Errorf("POD obligation = %v", podObligation)
	}
	if !decodeTime(t, podObligation["status_at"]).Equal(tPod) {
		t.Errorf("obligation status_at = %v, want %v", podObligation["status_at"], tPod)
	}
	if !decodeTime(t, podObligation["due_at"]).Equal(tPod.Add(48 * time.Hour)) {
		t.Errorf("obligation due_at = %v, want %v", podObligation["due_at"], tPod.Add(48*time.Hour))
	}
	if podObligation["overdue"] != false {
		t.Errorf("fresh DUE obligation overdue = %v", podObligation["overdue"])
	}

	// Event log: raw BORN then DUE with the completion payload.
	events := w.events(t, obligationID)
	if len(events) != 2 || events[0].Seq != 1 || events[0].EventType != "BORN" ||
		events[1].Seq != 2 || events[1].EventType != "DUE" {
		t.Fatalf("obligation events = %+v", events)
	}
	if !events[0].At.Equal(t0) || !events[1].At.Equal(tPod) {
		t.Errorf("event times = %v / %v, want %v / %v", events[0].At, events[1].At, t0, tPod)
	}
	var duePayload map[string]any
	if err := json.Unmarshal(events[1].Payload, &duePayload); err != nil {
		t.Fatalf("decode DUE payload: %v", err)
	}
	if duePayload["pod_at"] == nil || duePayload["completed_at"] == nil {
		t.Errorf("DUE payload = %v", duePayload)
	}

	// Audit rows land on the owner's timeline, preserving B as actor.
	if n := w.auditCount(t, w.alpha.tenantID, dID, "delivery.pod_recorded"); n != 1 {
		t.Errorf("delivery.pod_recorded audits = %d, want 1", n)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.due"); n != 1 {
		t.Errorf("obligation.due audits = %d, want 1", n)
	}
	if got := w.auditActor(t, w.alpha.tenantID, dID, "delivery.pod_recorded"); got != w.betaDispatcherID {
		t.Errorf("POD audit actor = %s, want %s", got, w.betaDispatcherID)
	}

	// Idempotent replay returns the stored response and writes nothing new.
	replay := podAt(t, h, w.betaDispatcher, dID, tPod, podKey)
	if replay.Code != http.StatusOK || !sameJSON(podRec.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatalf("POD replay status=%d body=%s", replay.Code, replay.Body.String())
	}
	if n := len(w.events(t, obligationID)); n != 2 {
		t.Errorf("events after POD replay = %d, want 2", n)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "delivery.pod_recorded"); n != 1 {
		t.Errorf("audits after POD replay = %d, want 1", n)
	}
	// Same key with different body is refused.
	wantErr(t, podAt(t, h, w.betaDispatcher, dID, tPod.Add(-time.Minute), podKey),
		http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	// B can no longer see the terminal delivery without the replay key; A
	// sees it and gets a conflict on a second POD.
	wantErr(t, podAt(t, h, w.betaDispatcher, dID, tPod, nil), http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, podAt(t, h, w.alphaDispatcher, dID, tPod, nil), http.StatusConflict, "DELIVERY_ALREADY_DELIVERED")

	// Accept replay after POD reports the derived obligation status.
	acceptReplay := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil, nil)
	acceptBody := mustStatus(t, acceptReplay, http.StatusOK)
	if acceptBody["obligation"].(map[string]any)["status"] != "DUE" {
		t.Errorf("accept replay obligation = %v", acceptBody["obligation"])
	}

	// Owner sees the delivered delivery and assignment history.
	gotDelivery := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID, w.alphaDispatcher, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if gotDelivery["status"] != "DELIVERED" || gotDelivery["current_assignment"] != nil {
		t.Errorf("delivered delivery = %v", gotDelivery)
	}
	history := gotDelivery["assignments"].([]any)
	if len(history) != 1 || history[0].(map[string]any)["id"] != assignmentID ||
		history[0].(map[string]any)["released_at"] == nil {
		t.Errorf("assignment history = %v", history)
	}

	// List and detail authorization/validation.
	for _, role := range []string{"", "sideways"} {
		wantErr(t, call(t, h, http.MethodGet, "/v1/obligations?role="+role, w.alphaDispatcher, nil, nil),
			http.StatusBadRequest, "INVALID_ROLE")
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/obligations?role=payer", w.alphaReadOnly, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodGet, "/v1/obligations?role=payer", w.platformToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	listObligation := func(token, role string) []any {
		body := mustStatus(t, call(t, h, http.MethodGet, "/v1/obligations?role="+role, token, nil, nil),
			http.StatusOK)
		return body["obligations"].([]any)
	}
	if list := listObligation(w.alphaDispatcher, "payer"); len(list) != 1 ||
		list[0].(map[string]any)["id"] != obligationID {
		t.Errorf("alpha payer obligations = %v", list)
	}
	if list := listObligation(w.alphaDispatcher, "payee"); len(list) != 0 {
		t.Errorf("alpha payee obligations = %v, want none", list)
	}
	if list := listObligation(w.betaDispatcher, "payee"); len(list) != 1 ||
		list[0].(map[string]any)["id"] != obligationID {
		t.Errorf("beta payee obligations = %v", list)
	}
	if list := listObligation(w.betaDispatcher, "payer"); len(list) != 0 {
		t.Errorf("beta payer obligations = %v, want none", list)
	}
	if list := listObligation(w.gammaDispatcher, "payer"); len(list) != 0 {
		t.Errorf("gamma payer obligations = %v, want none", list)
	}
	if list := listObligation(w.gammaDispatcher, "payee"); len(list) != 0 {
		t.Errorf("gamma payee obligations = %v, want none", list)
	}

	getDetail := func(token, id string) *httptest.ResponseRecorder {
		return call(t, h, http.MethodGet, "/v1/obligations/"+id, token, nil, nil)
	}
	wantErr(t, getDetail(w.gammaDispatcher, obligationID), http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	wantErr(t, getDetail(w.alphaDispatcher, "not-a-uuid"), http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	wantErr(t, getDetail(w.alphaReadOnly, obligationID), http.StatusForbidden, "FORBIDDEN")
	wantErr(t, getDetail(w.platformToken, obligationID), http.StatusForbidden, "FORBIDDEN")
	for _, token := range []string{w.alphaDispatcher, w.betaDispatcher} {
		detail := mustStatus(t, getDetail(token, obligationID), http.StatusOK)
		ob := detail["obligation"].(map[string]any)
		if ob["status"] != "DUE" {
			t.Errorf("detail obligation = %v", ob)
		}
		if len(detail["events"].([]any)) != 2 {
			t.Errorf("detail events = %v", detail["events"])
		}
		if len(detail["claims"].([]any)) != 0 {
			t.Errorf("detail claims = %v", detail["claims"])
		}
	}

	// Confirming before a claim is refused, and only the payee may confirm.
	wantErr(t, call(t, h, http.MethodPost, confirmPath, w.alphaDispatcher, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, confirmPath, w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, confirmPath, w.alphaReadOnly, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, confirmPath, w.platformToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, confirmPath, w.betaDispatcher, nil, nil),
		http.StatusConflict, "OBLIGATION_NOT_CONFIRMABLE")

	// Claim validation and party rules.
	tClaim := w.clock.Advance(5 * time.Minute)
	claimBody := map[string]any{"amount_minor": 1500000, "currency": "NGN", "reference": "TRX-001"}
	wantErr(t, call(t, h, http.MethodPost, claimPath, "", claimBody, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaReadOnly, claimBody, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.platformToken, claimBody, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.betaDispatcher, claimBody, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.gammaDispatcher, claimBody, nil),
		http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/obligations/not-a-uuid/claims", w.alphaDispatcher, claimBody, nil),
		http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	partial := map[string]any{"amount_minor": 1499999, "reference": "SHORT"}
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher, partial, nil),
		http.StatusBadRequest, "CLAIM_AMOUNT_MISMATCH")
	for _, amount := range []int64{0, -1} {
		wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
			map[string]any{"amount_minor": amount, "reference": "BAD"}, nil),
			http.StatusBadRequest, "INVALID_CLAIM_AMOUNT")
	}
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000}, nil),
		http.StatusBadRequest, "VALIDATION")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": strings.Repeat("r", 256)}, nil),
		http.StatusBadRequest, "VALIDATION")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": "BAD", "currency": "U$D"}, nil),
		http.StatusBadRequest, "INVALID_CURRENCY")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": "BAD", "currency": "USD"}, nil),
		http.StatusBadRequest, "CURRENCY_MISMATCH")
	if n := w.count(t, `SELECT count(*) FROM core.payment_claims WHERE obligation_id = $1`, obligationID); n != 0 {
		t.Fatalf("claims after validation failures = %d, want 0", n)
	}

	// A records the full-amount claim with an idempotency key.
	claimKey := map[string]string{"Idempotency-Key": "claim-1"}
	claimRec := call(t, h, http.MethodPost, claimPath, w.alphaDispatcher, claimBody, claimKey)
	claimResp := mustStatus(t, claimRec, http.StatusCreated)
	claim := claimResp["claim"].(map[string]any)
	claimID := claim["id"].(string)
	if claim["obligation_id"] != obligationID || claim["amount_minor"].(float64) != 1500000 ||
		claim["currency"] != "NGN" || claim["reference"] != "TRX-001" ||
		claim["claimed_by"] != w.alphaDispatcherID || !decodeTime(t, claim["claimed_at"]).Equal(tClaim) {
		t.Errorf("claim = %v", claim)
	}
	claimedObligation := claimResp["obligation"].(map[string]any)
	if claimedObligation["status"] != "PAYMENT_CLAIMED" ||
		!decodeTime(t, claimedObligation["status_at"]).Equal(tClaim) {
		t.Errorf("claimed obligation = %v", claimedObligation)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.claimed"); n != 1 {
		t.Errorf("obligation.claimed audits = %d, want 1", n)
	}
	if got := w.auditActor(t, w.alpha.tenantID, dID, "obligation.claimed"); got != w.alphaDispatcherID {
		t.Errorf("claim audit actor = %s, want %s", got, w.alphaDispatcherID)
	}
	// Replay returns the same 201 body and writes nothing else.
	claimReplay := call(t, h, http.MethodPost, claimPath, w.alphaDispatcher, claimBody, claimKey)
	if claimReplay.Code != http.StatusCreated || !sameJSON(claimRec.Body.Bytes(), claimReplay.Body.Bytes()) {
		t.Fatalf("claim replay status=%d body=%s", claimReplay.Code, claimReplay.Body.String())
	}
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": "OTHER"}, claimKey),
		http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	wantErr(t, call(t, h, http.MethodPost, claimPath, w.alphaDispatcher,
		map[string]any{"amount_minor": 1500000, "reference": "SECOND"}, nil),
		http.StatusConflict, "OBLIGATION_NOT_CLAIMABLE")
	if n := w.count(t, `SELECT count(*) FROM core.payment_claims WHERE obligation_id = $1`, obligationID); n != 1 {
		t.Errorf("claim rows = %d, want 1", n)
	}
	if events := w.events(t, obligationID); len(events) != 3 || events[2].EventType != "CLAIMED" ||
		!events[2].At.Equal(tClaim) {
		t.Errorf("events after claim = %+v", events)
	}

	// B (the payee) confirms settlement, with replay and a no-key repeat.
	tSettle := w.clock.Advance(5 * time.Minute)
	confirmKey := map[string]string{"Idempotency-Key": "confirm-1"}
	confirmRec := call(t, h, http.MethodPost, confirmPath, w.betaDispatcher, nil, confirmKey)
	settled := mustStatus(t, confirmRec, http.StatusOK)["obligation"].(map[string]any)
	if settled["status"] != "SETTLED" || !decodeTime(t, settled["status_at"]).Equal(tSettle) {
		t.Errorf("settled obligation = %v", settled)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.settled"); n != 1 {
		t.Errorf("obligation.settled audits = %d, want 1", n)
	}
	if got := w.auditActor(t, w.alpha.tenantID, dID, "obligation.settled"); got != w.betaDispatcherID {
		t.Errorf("settled audit actor = %s, want %s", got, w.betaDispatcherID)
	}
	confirmReplay := call(t, h, http.MethodPost, confirmPath, w.betaDispatcher, nil, confirmKey)
	if confirmReplay.Code != http.StatusOK || !sameJSON(confirmRec.Body.Bytes(), confirmReplay.Body.Bytes()) {
		t.Fatalf("confirm replay status=%d body=%s", confirmReplay.Code, confirmReplay.Body.String())
	}
	repeat := mustStatus(t, call(t, h, http.MethodPost, confirmPath, w.betaDispatcher, nil, nil),
		http.StatusOK)["obligation"].(map[string]any)
	if repeat["status"] != "SETTLED" || !sameJSON(confirmRec.Body.Bytes(), []byte(mustMarshal(t, map[string]any{"obligation": repeat}))) {
		t.Errorf("repeat confirmation = %v", repeat)
	}
	if events := w.events(t, obligationID); len(events) != 4 ||
		events[2].EventType != "CLAIMED" || events[3].EventType != "SETTLED" || !events[3].At.Equal(tSettle) {
		t.Errorf("events after settlement = %+v", events)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.settled"); n != 1 {
		t.Errorf("settled audits after repeat = %d, want 1", n)
	}

	// Full detail for both parties includes the event log and claim history.
	for _, token := range []string{w.alphaDispatcher, w.betaDispatcher} {
		detail := mustStatus(t, getDetail(token, obligationID), http.StatusOK)
		ob := detail["obligation"].(map[string]any)
		if ob["status"] != "SETTLED" || ob["overdue"] != false {
			t.Errorf("final obligation = %v", ob)
		}
		detailEvents := detail["events"].([]any)
		if len(detailEvents) != 4 {
			t.Fatalf("final events = %v", detailEvents)
		}
		wantTypes := []string{"BORN", "DUE", "CLAIMED", "SETTLED"}
		for i, want := range wantTypes {
			ev := detailEvents[i].(map[string]any)
			if ev["seq"].(float64) != float64(i+1) || ev["event_type"] != want {
				t.Errorf("event[%d] = %v, want %s", i, ev, want)
			}
		}
		claims := detail["claims"].([]any)
		if len(claims) != 1 {
			t.Fatalf("final claims = %v", claims)
		}
		c := claims[0].(map[string]any)
		if c["id"] != claimID || c["reference"] != "TRX-001" ||
			c["amount_minor"].(float64) != 1500000 || c["currency"] != "NGN" ||
			c["claimed_by"] != w.alphaDispatcherID {
			t.Errorf("final claim = %v", c)
		}
	}

	// The delivery timeline shows the fulfilment and money transitions with
	// the acting dispatchers preserved.
	timeline := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID+"/timeline", w.alphaDispatcher, nil, nil),
		http.StatusOK)["events"].([]any)
	actions := map[string]string{}
	for _, raw := range timeline {
		ev := raw.(map[string]any)
		actor, _ := ev["actor_id"].(string)
		actions[ev["action"].(string)] = actor
	}
	for action, actor := range map[string]string{
		"delivery.pod_recorded": w.betaDispatcherID,
		"obligation.due":        w.betaDispatcherID,
		"obligation.claimed":    w.alphaDispatcherID,
		"obligation.settled":    w.betaDispatcherID,
	} {
		if actions[action] != actor {
			t.Errorf("timeline %s actor = %q, want %q (all=%v)", action, actions[action], actor, actions)
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func wantPgCode(t *testing.T, err error, desc string, codes ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected PostgreSQL error with code %v, got nil", desc, codes)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("%s: expected *pgconn.PgError, got %T %v", desc, err, err)
	}
	for _, code := range codes {
		if pgErr.Code == code {
			return
		}
	}
	t.Fatalf("%s: SQLSTATE = %s (%s), want one of %v", desc, pgErr.Code, pgErr.Message, codes)
}

func TestPodAfterRevocationBoundariesUnderRls(t *testing.T) {
	w := newWorld(t)
	dID, _, grantID, obligationID, assignmentID := w.setupGrantedDelivery(t,
		w.clock.Now().Add(24*time.Hour), 800000, 3, "BETA-REVOKE-1")
	rls := w.newRLSWorld(t)
	rh := rls.handler

	// Revoke under RLS as the grantor (owner) tenant.
	tRev := w.clock.Advance(30 * time.Minute)
	revokeRec := call(t, rh, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.alphaDispatcher, nil, nil)
	revoked := mustStatus(t, revokeRec, http.StatusOK)["grant"].(map[string]any)
	if revoked["status"] != "REVOKED" || !decodeTime(t, revoked["revoked_at"]).Equal(tRev) {
		t.Fatalf("revoked grant = %v", revoked)
	}

	// Work completed after the revocation cutoff is refused and writes nothing.
	tSubmit := w.clock.Advance(10 * time.Minute)
	lateRec := podAt(t, rh, w.betaDispatcher, dID, tRev.Add(time.Minute), nil)
	wantErr(t, lateRec, http.StatusConflict, "GRANT_REVOKED_BEFORE_COMPLETION")
	if n := w.count(t, `SELECT count(*) FROM core.deliveries WHERE id = $1 AND status = 'ASSIGNED' AND pod_at IS NULL`, dID); n != 1 {
		t.Errorf("delivery after rejected POD = %d, want still ASSIGNED", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.assignments WHERE id = $1 AND released_at IS NULL`, assignmentID); n != 1 {
		t.Errorf("assignment after rejected POD = %d, want still open", n)
	}
	if events := w.events(t, obligationID); len(events) != 1 {
		t.Errorf("events after rejected POD = %+v, want only BORN", events)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "delivery.pod_recorded"); n != 0 {
		t.Errorf("audits after rejected POD = %d, want 0", n)
	}

	// Work completed exactly at the revocation instant is accepted (D-11:
	// completed_at <= revoked_at). The assignment closes at processing time.
	podRec := podAt(t, rh, w.betaDispatcher, dID, tRev, nil)
	pod := mustStatus(t, podRec, http.StatusOK)
	podDelivery := pod["delivery"].(map[string]any)
	if podDelivery["status"] != "DELIVERED" || !decodeTime(t, podDelivery["pod_at"]).Equal(tRev) {
		t.Errorf("POD delivery = %v", podDelivery)
	}
	podAssignment := pod["assignment"].(map[string]any)
	if podAssignment["id"] != assignmentID || !decodeTime(t, podAssignment["released_at"]).Equal(tSubmit) {
		t.Errorf("POD assignment = %v, want released_at %v", podAssignment, tSubmit)
	}
	podObligation := pod["obligation"].(map[string]any)
	if podObligation["status"] != "DUE" ||
		!decodeTime(t, podObligation["due_at"]).Equal(tRev.Add(72*time.Hour)) ||
		!decodeTime(t, podObligation["status_at"]).Equal(tSubmit) {
		t.Errorf("POD obligation = %v", podObligation)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "delivery.pod_recorded"); n != 1 {
		t.Errorf("delivery.pod_recorded audits = %d, want 1", n)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.due"); n != 1 {
		t.Errorf("obligation.due audits = %d, want 1", n)
	}

	// The terminal delivery is hidden from the grantee under RLS, but the
	// grantee still reads its own DUE obligation and due_at (the helper is
	// allowed only for the parties).
	wantErr(t, call(t, rh, http.MethodGet, "/v1/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, podAt(t, rh, w.betaDispatcher, dID, tRev, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	detail := mustStatus(t, call(t, rh, http.MethodGet, "/v1/obligations/"+obligationID, w.betaDispatcher, nil, nil),
		http.StatusOK)["obligation"].(map[string]any)
	if detail["status"] != "DUE" || !decodeTime(t, detail["due_at"]).Equal(tRev.Add(72*time.Hour)) {
		t.Errorf("grantee detail after POD = %v", detail)
	}
	ownerDelivery := mustStatus(t, call(t, rh, http.MethodGet, "/v1/deliveries/"+dID, w.alphaDispatcher, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if ownerDelivery["status"] != "DELIVERED" || ownerDelivery["current_assignment"] != nil {
		t.Errorf("owner delivered delivery = %v", ownerDelivery)
	}
}

func TestPodAfterGrantExpiryUnderRls(t *testing.T) {
	w := newWorld(t)
	realNow := time.Now().UTC().Truncate(time.Second)
	tStart := realNow.Add(-3 * time.Hour)
	w.clock.Set(tStart)

	dID, _, grantID, obligationID, _ := w.setupGrantedDelivery(t,
		tStart.Add(30*time.Minute), 900000, 4, "BETA-EXPIRY-1")

	// Put the grant cut-off in the past (real DB now) but after the
	// assignment, so the grant is expired under SQL now() while the work was
	// completed inside the allowed window.
	cutoff := realNow.Add(-30 * time.Minute)
	completedAt := realNow.Add(-1 * time.Hour)
	w.setGrantExpiry(t, grantID, cutoff)
	tSubmit := realNow.Add(time.Hour)
	w.clock.Set(tSubmit)

	rh := w.newRLSWorld(t).handler

	// The delivery is still visible to the grantee through the open
	// assignment even though the grant has passed expires_at; POD succeeds
	// under RLS.
	podRec := podAt(t, rh, w.betaDispatcher, dID, completedAt, nil)
	pod := mustStatus(t, podRec, http.StatusOK)
	podDelivery := pod["delivery"].(map[string]any)
	if podDelivery["status"] != "DELIVERED" || !decodeTime(t, podDelivery["pod_at"]).Equal(completedAt) {
		t.Errorf("expired-grant POD delivery = %v", podDelivery)
	}
	podObligation := pod["obligation"].(map[string]any)
	wantDue := completedAt.Add(4 * 24 * time.Hour)
	if podObligation["status"] != "DUE" || !decodeTime(t, podObligation["due_at"]).Equal(wantDue) {
		t.Errorf("expired-grant POD obligation = %v, want due_at %v", podObligation, wantDue)
	}

	// After POD the terminal delivery is hidden from B, yet B still reads
	// its obligation and due_at derived from delivery.pod_at.
	wantErr(t, call(t, rh, http.MethodGet, "/v1/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	detail := mustStatus(t, call(t, rh, http.MethodGet, "/v1/obligations/"+obligationID, w.betaDispatcher, nil, nil),
		http.StatusOK)["obligation"].(map[string]any)
	if detail["status"] != "DUE" || !decodeTime(t, detail["due_at"]).Equal(wantDue) {
		t.Errorf("expired-grant grantee obligation = %v, want due_at %v", detail, wantDue)
	}
	ownerDelivery := mustStatus(t, call(t, rh, http.MethodGet, "/v1/deliveries/"+dID, w.alphaDispatcher, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if ownerDelivery["status"] != "DELIVERED" {
		t.Errorf("expired-grant owner delivery = %v", ownerDelivery)
	}
}

func TestObligationDueAndOverdueDerivedAtReadTime(t *testing.T) {
	w := newWorld(t)
	t0 := time.Now().UTC().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	w.clock.Set(t0)

	dID, _, _, obligationID, _ := w.setupGrantedDelivery(t,
		t0.Add(24*time.Hour), 700000, 2, "BETA-OVERDUE-1")

	// Move the service clock to just after completion and complete the work
	// two hours after assignment; due_at is ten days in the past in wall time.
	tPod := t0.Add(3 * time.Hour)
	w.clock.Set(tPod)
	completedAt := t0.Add(2 * time.Hour)
	pod := mustStatus(t, podAt(t, w.h, w.betaDispatcher, dID, completedAt, nil), http.StatusOK)
	dueAt := completedAt.Add(48 * time.Hour)
	obligation := pod["obligation"].(map[string]any)
	if obligation["status"] != "DUE" || obligation["overdue"] != true ||
		!decodeTime(t, obligation["due_at"]).Equal(dueAt) {
		t.Errorf("overdue POD obligation = %v, want DUE overdue due_at %v", obligation, dueAt)
	}

	// Both parties list the obligation with the derived overdue flag and due_at.
	for _, tc := range []struct {
		token string
		role  string
	}{
		{w.alphaDispatcher, "payer"},
		{w.betaDispatcher, "payee"},
	} {
		list := mustStatus(t, call(t, w.h, http.MethodGet, "/v1/obligations?role="+tc.role, tc.token, nil, nil),
			http.StatusOK)["obligations"].([]any)
		if len(list) != 1 {
			t.Fatalf("%s obligations = %v, want 1", tc.role, list)
		}
		item := list[0].(map[string]any)
		if item["id"] != obligationID || item["status"] != "DUE" || item["overdue"] != true ||
			!decodeTime(t, item["due_at"]).Equal(dueAt) {
			t.Errorf("%s listed obligation = %v", tc.role, item)
		}
	}

	// Recording a claim moves the status to PAYMENT_CLAIMED; overdue is false
	// because only the DUE state can be overdue.
	claim := mustStatus(t, call(t, w.h, http.MethodPost, "/v1/obligations/"+obligationID+"/claims",
		w.alphaDispatcher, map[string]any{"amount_minor": 700000, "reference": "LATE-1"}, nil),
		http.StatusCreated)
	afterClaim := claim["obligation"].(map[string]any)
	if afterClaim["status"] != "PAYMENT_CLAIMED" || afterClaim["overdue"] != false ||
		!decodeTime(t, afterClaim["due_at"]).Equal(dueAt) {
		t.Errorf("claimed overdue obligation = %v", afterClaim)
	}

	// Confirmation settles it; due_at remains derived and overdue stays false.
	settled := mustStatus(t, call(t, w.h, http.MethodPost, "/v1/obligations/"+obligationID+"/confirm",
		w.betaDispatcher, nil, nil), http.StatusOK)["obligation"].(map[string]any)
	if settled["status"] != "SETTLED" || settled["overdue"] != false ||
		!decodeTime(t, settled["due_at"]).Equal(dueAt) {
		t.Errorf("settled overdue obligation = %v", settled)
	}
}

func TestClaimsConfirmAndDatabaseWallsUnderRls(t *testing.T) {
	w := newWorld(t)
	dID, _, _, obligationID, _ := w.setupGrantedDelivery(t,
		w.clock.Now().Add(24*time.Hour), 1250000, 2, "BETA-RLS-CLAIM")
	rls := w.newRLSWorld(t)
	rh := rls.handler

	tPod := w.clock.Advance(time.Minute)
	pod := mustStatus(t, podAt(t, rh, w.betaDispatcher, dID, tPod, nil), http.StatusOK)
	dueAt := tPod.Add(48 * time.Hour)
	if ob := pod["obligation"].(map[string]any); ob["status"] != "DUE" || !decodeTime(t, ob["due_at"]).Equal(dueAt) {
		t.Fatalf("RLS POD obligation = %v", ob)
	}
	claimPath := "/v1/obligations/" + obligationID + "/claims"
	confirmPath := "/v1/obligations/" + obligationID + "/confirm"

	// The view is security_invoker: a third tenant cannot see the row, while
	// both parties can, including the payee after the delivery is terminal.
	if n := rls.count(t, w.gamma.tenantID, `SELECT count(*) FROM core.obligation_current`); n != 0 {
		t.Errorf("RLS gamma view count = %d, want 0", n)
	}
	for _, tenantID := range []string{w.alpha.tenantID, w.beta.tenantID} {
		if n := rls.count(t, tenantID, `SELECT count(*) FROM core.obligation_current WHERE id = $1`, obligationID); n != 1 {
			t.Errorf("RLS party view count for %s = %d, want 1", tenantID, n)
		}
	}
	if n := rls.count(t, w.beta.tenantID, `SELECT count(*) FROM core.deliveries WHERE id = $1`, dID); n != 0 {
		t.Errorf("RLS beta sees terminal delivery count = %d, want 0", n)
	}

	// obligation_trigger_at is restricted to the obligation parties.
	var triggerAt *time.Time
	if err := rls.withTenant(w.beta.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT core.obligation_trigger_at($1)`, obligationID).Scan(&triggerAt)
	}); err != nil {
		t.Fatalf("payee obligation_trigger_at: %v", err)
	}
	if triggerAt == nil || !triggerAt.Equal(tPod) {
		t.Errorf("payee obligation_trigger_at = %v, want %v", triggerAt, tPod)
	}
	triggerAt = nil
	if err := rls.withTenant(w.gamma.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(context.Background(), `SELECT core.obligation_trigger_at($1)`, obligationID).Scan(&triggerAt)
	}); err != nil {
		t.Fatalf("stranger obligation_trigger_at: %v", err)
	}
	if triggerAt != nil {
		t.Errorf("stranger obligation_trigger_at = %v, want NULL", triggerAt)
	}

	// Database second walls for claims: the payee cannot insert, a wrong
	// amount is refused, and a third tenant sees no claim rows.
	claimBody := map[string]any{"amount_minor": 1250000, "currency": "NGN", "reference": "RLS-1"}
	created := mustStatus(t, call(t, rh, http.MethodPost, claimPath, w.alphaDispatcher, claimBody, nil),
		http.StatusCreated)
	claimID := created["claim"].(map[string]any)["id"].(string)
	for _, tenantID := range []string{w.alpha.tenantID, w.beta.tenantID} {
		if n := rls.count(t, tenantID, `SELECT count(*) FROM core.payment_claims WHERE obligation_id = $1`, obligationID); n != 1 {
			t.Errorf("RLS claims count for %s = %d, want 1", tenantID, n)
		}
	}
	if n := rls.count(t, w.gamma.tenantID, `SELECT count(*) FROM core.payment_claims`); n != 0 {
		t.Errorf("RLS gamma claims count = %d, want 0", n)
	}
	for _, tc := range []struct {
		name     string
		tenantID string
		userID   string
		amount   int64
		ref      string
	}{
		{"payee cannot insert claim", w.beta.tenantID, w.betaDispatcherID, 1250000, "PAYEE"},
		{"wrong amount refused", w.alpha.tenantID, w.alphaDispatcherID, 1249999, "SHORT"},
		{"stranger cannot insert claim", w.gamma.tenantID, w.gammaDispatcherID, 1250000, "STRANGER"},
	} {
		err := rls.withTenant(tc.tenantID, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), `
				INSERT INTO core.payment_claims (obligation_id, amount_minor, reference, claimed_by)
				VALUES ($1, $2, $3, $4)`, obligationID, tc.amount, tc.ref, tc.userID)
			return err
		})
		wantPgCode(t, err, tc.name, "42501")
	}

	// Claims and obligation events are append-only even for a superuser.
	_, err := w.pool.Exec(context.Background(), `UPDATE core.payment_claims SET reference = 'changed' WHERE id = $1`, claimID)
	wantPgCode(t, err, "update payment claim", "23001")
	_, err = w.pool.Exec(context.Background(), `DELETE FROM core.payment_claims WHERE id = $1`, claimID)
	wantPgCode(t, err, "delete payment claim", "23001")
	_, err = w.pool.Exec(context.Background(), `UPDATE core.obligation_events SET payload = '{}'::jsonb WHERE obligation_id = $1`, obligationID)
	wantPgCode(t, err, "update obligation event", "23001")

	// A cancellation fee must have term 0 (born DUE); longer terms are
	// refused by the database.
	_, err = w.pool.Exec(context.Background(), `
		INSERT INTO core.obligations
		    (kind, delivery_id, payer_tenant_id, payee_tenant_id, amount_minor, currency, term_days)
		VALUES ('CANCELLATION_FEE', $1, $2, $3, 5000, 'NGN', 2)`,
		dID, w.alpha.tenantID, w.beta.tenantID)
	wantPgCode(t, err, "cancellation fee term > 0", "23514")

	// Confirm under RLS: only the payee, idempotent when repeated.
	wantErr(t, call(t, rh, http.MethodPost, confirmPath, w.alphaDispatcher, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	settled := mustStatus(t, call(t, rh, http.MethodPost, confirmPath, w.betaDispatcher, nil, nil),
		http.StatusOK)["obligation"].(map[string]any)
	if settled["status"] != "SETTLED" || !decodeTime(t, settled["due_at"]).Equal(dueAt) || settled["overdue"] != false {
		t.Errorf("RLS settled obligation = %v", settled)
	}
	repeat := mustStatus(t, call(t, rh, http.MethodPost, confirmPath, w.betaDispatcher, nil, nil),
		http.StatusOK)["obligation"].(map[string]any)
	if repeat["status"] != "SETTLED" || !sameJSON(mustMarshal(t, map[string]any{"obligation": settled}),
		mustMarshal(t, map[string]any{"obligation": repeat})) {
		t.Errorf("RLS repeat settlement = %v, want %v", repeat, settled)
	}

	// Both parties read the full detail with events and claims; a stranger
	// sees nothing.
	for _, token := range []string{w.alphaDispatcher, w.betaDispatcher} {
		detail := mustStatus(t, call(t, rh, http.MethodGet, "/v1/obligations/"+obligationID, token, nil, nil),
			http.StatusOK)
		ob := detail["obligation"].(map[string]any)
		if ob["status"] != "SETTLED" || len(detail["events"].([]any)) != 4 || len(detail["claims"].([]any)) != 1 {
			t.Errorf("RLS final detail = %v", detail)
		}
		claim := detail["claims"].([]any)[0].(map[string]any)
		if claim["id"] != claimID || claim["reference"] != "RLS-1" || claim["currency"] != "NGN" {
			t.Errorf("RLS final claim = %v", claim)
		}
	}
	wantErr(t, call(t, rh, http.MethodGet, "/v1/obligations/"+obligationID, w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "OBLIGATION_NOT_FOUND")
	if list := mustStatus(t, call(t, rh, http.MethodGet, "/v1/obligations?role=payer", w.alphaDispatcher, nil, nil),
		http.StatusOK)["obligations"].([]any); len(list) != 1 {
		t.Errorf("RLS alpha payer list = %v", list)
	}
	if list := mustStatus(t, call(t, rh, http.MethodGet, "/v1/obligations?role=payee", w.betaDispatcher, nil, nil),
		http.StatusOK)["obligations"].([]any); len(list) != 1 {
		t.Errorf("RLS beta payee list = %v", list)
	}
}

func TestConcurrentClaimsSerializeUnderRls(t *testing.T) {
	w := newWorld(t)
	dID, _, _, obligationID, _ := w.setupGrantedDelivery(t,
		w.clock.Now().Add(24*time.Hour), 600000, 1, "BETA-CONC-1")
	rh := w.newRLSWorld(t).handler

	tPod := w.clock.Advance(time.Minute)
	mustStatus(t, podAt(t, rh, w.betaDispatcher, dID, tPod, nil), http.StatusOK)

	type result struct {
		status int
		body   []byte
	}
	results := make(chan result, 2)
	var wg sync.WaitGroup
	for _, reference := range []string{"RACE-1", "RACE-2"} {
		payload := mustMarshal(t, map[string]any{"amount_minor": 600000, "reference": reference})
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/obligations/"+obligationID+"/claims",
				bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+w.alphaDispatcher)
			rec := httptest.NewRecorder()
			rh.ServeHTTP(rec, req)
			results <- result{status: rec.Code, body: append([]byte(nil), rec.Body.Bytes()...)}
		}(payload)
	}
	wg.Wait()
	close(results)

	counts := map[int]int{}
	var conflictBody []byte
	for res := range results {
		counts[res.status]++
		if res.status == http.StatusConflict {
			conflictBody = res.body
		} else if res.status != http.StatusCreated {
			t.Errorf("unexpected claim response %d: %s", res.status, res.body)
		}
	}
	if counts[http.StatusCreated] != 1 || counts[http.StatusConflict] != 1 {
		t.Fatalf("concurrent claim statuses = %v, want one 201 and one 409", counts)
	}
	var errResp struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(conflictBody, &errResp); err != nil || errResp.Error.Code != "OBLIGATION_NOT_CLAIMABLE" {
		t.Errorf("concurrent conflict body = %s (err %v)", conflictBody, err)
	}
	if n := w.count(t, `SELECT count(*) FROM core.payment_claims WHERE obligation_id = $1`, obligationID); n != 1 {
		t.Errorf("claim rows after race = %d, want 1", n)
	}
	if events := w.events(t, obligationID); len(events) != 3 ||
		events[0].EventType != "BORN" || events[1].EventType != "DUE" || events[2].EventType != "CLAIMED" {
		t.Errorf("events after race = %+v, want BORN, DUE, CLAIMED", events)
	}
	if n := w.auditCount(t, w.alpha.tenantID, dID, "obligation.claimed"); n != 1 {
		t.Errorf("obligation.claimed audits after race = %d, want 1", n)
	}
}
