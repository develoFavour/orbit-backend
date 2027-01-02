package collab_test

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
	"sort"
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
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/migrations"
)

const (
	platformEmail    = "platform@orbit.test"
	platformPassword = "platform-password-1234"
	userPassword     = "a-long-user-password"
	collabTestDB     = "orbit_collab_test"
)

var defaultGrantFields = []string{
	"pickup_address",
	"dropoff_address",
	"window_start",
	"window_end",
	"consignee_name",
	"consignee_phone",
	"currency",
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
func integrationServer(t *testing.T) (http.Handler, *pgxpool.Pool, string) {
	t.Helper()
	dsn := os.Getenv("ORBIT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORBIT_TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	adminDSN := swapDatabase(t, dsn, "postgres")
	testDSN := swapDatabase(t, dsn, collabTestDB)

	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+collabTestDB+` WITH (FORCE)`); err != nil {
		admin.Close()
		t.Fatalf("drop old test database: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+collabTestDB); err != nil {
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
			_, _ = cleanupAdmin.Exec(dropCtx, `DROP DATABASE IF EXISTS `+collabTestDB+` WITH (FORCE)`)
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

	authSvc := &auth.Service{Pool: pool}
	identitySvc := identity.NewService(pool, authSvc)
	fleetSvc := fleet.NewService(pool, authSvc)
	deliverySvc := delivery.NewService(pool, authSvc)
	collabSvc := collab.NewService(pool, authSvc)
	handler := core.NewServer(testLogger(), pool, core.BuildInfo{Version: "test"},
		core.WithIdentity(identitySvc),
		core.WithFleet(fleetSvc),
		core.WithDeliveries(deliverySvc),
		core.WithCollab(collabSvc)).Handler()
	return handler, pool, testDSN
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

type testWorld struct {
	h               http.Handler
	pool            *pgxpool.Pool
	dsn             string
	platformToken   string
	alpha           onboarded
	beta            onboarded
	gamma           onboarded
	dispatcherID    string
	dispatcherToken string
	readOnlyToken   string
	betaDispatcher  string
	betaAdminToken  string
	gammaDispatcher string
}

func newWorld(t *testing.T) *testWorld {
	t.Helper()
	h, pool, dsn := integrationServer(t)
	pt := platformLogin(t, h)
	alpha := onboardTenant(t, h, pt, "alpha")
	beta := onboardTenant(t, h, pt, "beta")
	gamma := onboardTenant(t, h, pt, "gamma")
	dispatcherID := createUser(t, h, alpha.adminToken, "dispatcher@alpha.test", "dispatcher")
	createUser(t, h, alpha.adminToken, "read_only@alpha.test", "read_only")
	createUser(t, h, beta.adminToken, "dispatcher@beta.test", "dispatcher")
	createUser(t, h, gamma.adminToken, "dispatcher@gamma.test", "dispatcher")
	return &testWorld{
		h:               h,
		pool:            pool,
		dsn:             dsn,
		platformToken:   pt,
		alpha:           alpha,
		beta:            beta,
		gamma:           gamma,
		dispatcherID:    dispatcherID,
		dispatcherToken: loginUser(t, h, "alpha", "dispatcher@alpha.test"),
		readOnlyToken:   loginUser(t, h, "alpha", "read_only@alpha.test"),
		betaDispatcher:  loginUser(t, h, "beta", "dispatcher@beta.test"),
		betaAdminToken:  loginUser(t, h, "beta", beta.email),
		gammaDispatcher: loginUser(t, h, "gamma", "dispatcher@gamma.test"),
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

func (w *testWorld) release(t *testing.T, token, deliveryID, assignmentID string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, w.h, http.MethodDelete,
		"/v1/deliveries/"+deliveryID+"/assignments/"+assignmentID, token, nil, nil)
}

func (w *testWorld) auditActions(t *testing.T, tenantID, subjectID string) map[string]int {
	t.Helper()
	rows, err := w.pool.Query(context.Background(), `
		SELECT action, count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND subject_type = 'delivery' AND subject_id = $2
		 GROUP BY action`, tenantID, subjectID)
	if err != nil {
		t.Fatalf("audit actions: %v", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var action string
		var n int
		if err := rows.Scan(&action, &n); err != nil {
			t.Fatalf("scan audit actions: %v", err)
		}
		out[action] = n
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("audit actions rows: %v", err)
	}
	return out
}

func strList(t *testing.T, raw any) []string {
	t.Helper()
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("expected array, got %T (%v)", raw, raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, fmt.Sprint(item))
	}
	sort.Strings(out)
	return out
}

func TestOfferLifecycleIdempotencyAndAudit(t *testing.T) {
	w := newWorld(t)
	h := w.h
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	d := createDelivery(t, h, w.dispatcherToken, base)
	dID := d["id"].(string)
	offerPath := "/v1/deliveries/" + dID + "/offers"
	expiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	// Auth, role, method and platform boundaries.
	wantErr(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", "", nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	wantErr(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.platformToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.platformToken, offerPayload(w.beta.tenantID, 1000, 3, expiry), nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.readOnlyToken, offerPayload(w.beta.tenantID, 1000, 3, expiry), nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.readOnlyToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodGet, "/v1/grants/00000000-0000-0000-0000-000000000000", w.readOnlyToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.readOnlyToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")

	// Validation happens before any offer row or idempotency key is written.
	bad := offerPayload(w.beta.tenantID, 1500000, 7, expiry)
	delete(bad, "to_tenant_id")
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "VALIDATION")
	bad = offerPayload("not-a-uuid", 1500000, 7, expiry)
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusNotFound, "TENANT_NOT_FOUND")
	bad = offerPayload("00000000-0000-0000-0000-000000000000", 1500000, 7, expiry)
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusNotFound, "TENANT_NOT_FOUND")
	bad = offerPayload(w.alpha.tenantID, 1500000, 7, expiry)
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_RECIPIENT")
	bad = offerPayload(w.beta.tenantID, 0, 7, expiry)
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_PRICE")
	delete(bad, "price_minor")
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_PRICE")
	for _, term := range []int{-1, 3651} {
		bad = offerPayload(w.beta.tenantID, 1500000, term, expiry)
		wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
			http.StatusBadRequest, "INVALID_TERM_DAYS")
	}
	bad = offerPayload(w.beta.tenantID, 1500000, 7, expiry)
	bad["expires_at"] = "tomorrow"
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_EXPIRES_AT")
	bad = offerPayload(w.beta.tenantID, 1500000, 7, time.Now().UTC().Add(-time.Hour))
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_EXPIRES_AT")
	bad = offerPayload(w.beta.tenantID, 1500000, 7, expiry)
	bad["currency"] = "U$D"
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_CURRENCY")
	bad = offerPayload(w.beta.tenantID, 1500000, 7, expiry)
	bad["currency"] = "USD"
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "CURRENCY_MISMATCH")
	wantErr(t, call(t, h, http.MethodPost,
		"/v1/deliveries/not-a-uuid/offers", w.dispatcherToken, offerPayload(w.beta.tenantID, 1500000, 7, expiry), nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost,
		"/v1/deliveries/00000000-0000-0000-0000-000000000000/offers", w.dispatcherToken,
		offerPayload(w.beta.tenantID, 1500000, 7, expiry), nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	// Another tenant cannot offer A's delivery, even to itself.
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.betaDispatcher,
		offerPayload(w.gamma.tenantID, 1500000, 7, expiry), nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	if n := w.count(t, `SELECT count(*) FROM core.offers`); n != 0 {
		t.Fatalf("offers after validation failures = %d, want 0", n)
	}

	// Create with idempotency key; replay returns identical body, one row and
	// one audit event.
	createBody := offerPayload(w.beta.tenantID, 1500000, 7, expiry)
	createRec := call(t, h, http.MethodPost, offerPath, w.dispatcherToken, createBody,
		map[string]string{"Idempotency-Key": "offer-create-1"})
	created := mustStatus(t, createRec, http.StatusCreated)["offer"].(map[string]any)
	if created["status"] != "OPEN" || created["effective_status"] != "OPEN" {
		t.Errorf("created offer = %v", created)
	}
	if created["price_minor"].(float64) != 1500000 || created["currency"] != "NGN" ||
		created["term_days"].(float64) != 7 || created["created_by"] != w.dispatcherID ||
		created["from_tenant_id"] != w.alpha.tenantID || created["to_tenant_id"] != w.beta.tenantID {
		t.Errorf("created offer fields = %v", created)
	}
	if _, has := created["decided_at"]; has {
		t.Errorf("new OPEN offer decided_at = %v", created["decided_at"])
	}
	replay := call(t, h, http.MethodPost, offerPath, w.dispatcherToken, createBody,
		map[string]string{"Idempotency-Key": "offer-create-1"})
	if replay.Code != http.StatusCreated || !sameJSON(createRec.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatalf("create replay status=%d body=%s, want identical 201", replay.Code, replay.Body.String())
	}
	if n := w.count(t, `SELECT count(*) FROM core.offers`); n != 1 {
		t.Fatalf("offers after create+replay = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'offer.created'`); n != 1 {
		t.Fatalf("offer.created audits = %d, want 1", n)
	}
	// Same key, different body is refused before any second offer is made.
	changed := offerPayload(w.beta.tenantID, 1600000, 7, expiry)
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken, changed,
		map[string]string{"Idempotency-Key": "offer-create-1"}),
		http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	// One open offer per delivery + invitee.
	wantErr(t, call(t, h, http.MethodPost, offerPath, w.dispatcherToken,
		offerPayload(w.beta.tenantID, 1600000, 7, expiry), nil),
		http.StatusConflict, "OFFER_ALREADY_OPEN")

	offerID := created["id"].(string)

	// Inbox/outbox and role boundaries.
	for _, box := range []string{"", "sideways"} {
		wantErr(t, call(t, h, http.MethodGet, "/v1/offers?box="+box, w.dispatcherToken, nil, nil),
			http.StatusBadRequest, "INVALID_BOX")
	}
	inbox := mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.betaDispatcher, nil, nil),
		http.StatusOK)["offers"].([]any)
	if len(inbox) != 1 || inbox[0].(map[string]any)["id"] != offerID {
		t.Errorf("beta inbox = %v", inbox)
	}
	outbox := mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=outbox", w.dispatcherToken, nil, nil),
		http.StatusOK)["offers"].([]any)
	if len(outbox) != 1 || outbox[0].(map[string]any)["id"] != offerID {
		t.Errorf("alpha outbox = %v", outbox)
	}
	if n := len(mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=outbox", w.betaDispatcher, nil, nil),
		http.StatusOK)["offers"].([]any)); n != 0 {
		t.Errorf("beta outbox count = %d, want 0", n)
	}
	if n := len(mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.dispatcherToken, nil, nil),
		http.StatusOK)["offers"].([]any)); n != 0 {
		t.Errorf("alpha inbox count = %d, want 0", n)
	}
	// Gamma sees neither A's nor B's offers.
	if n := len(mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.gammaDispatcher, nil, nil),
		http.StatusOK)["offers"].([]any)); n != 0 {
		t.Errorf("gamma inbox count = %d, want 0", n)
	}

	// Wrong-party actions and unknown ids do not reveal anything.
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/decline", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/withdraw", w.betaDispatcher, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/withdraw", w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/not-a-uuid/accept", w.betaDispatcher, nil, nil),
		http.StatusNotFound, "OFFER_NOT_FOUND")

	// Accept: one transaction creates grant + obligation + BORN event and
	// writes the cross-tenant audit rows into A's timeline with B's actor id.
	// The response reports the derived obligation status EXPECTED (raw BORN).
	acceptRec := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "accept-1"})
	accepted := mustStatus(t, acceptRec, http.StatusCreated)
	accOffer := accepted["offer"].(map[string]any)
	grant := accepted["grant"].(map[string]any)
	obligation := accepted["obligation"].(map[string]any)
	if accOffer["id"] != offerID || accOffer["status"] != "ACCEPTED" || accOffer["effective_status"] != "ACCEPTED" ||
		accOffer["decided_at"] == nil {
		t.Errorf("accepted offer = %v", accOffer)
	}
	if grant["status"] != "ACTIVE" || grant["delivery_id"] != dID || grant["offer_id"] != offerID ||
		grant["grantor_tenant_id"] != w.alpha.tenantID || grant["grantee_tenant_id"] != w.beta.tenantID ||
		grant["price_minor"].(float64) != 1500000 || grant["currency"] != "NGN" ||
		grant["term_days"].(float64) != 7 {
		t.Errorf("accepted grant = %v", grant)
	}
	allowed := strList(t, grant["allowed_fields"])
	wantFields := append([]string(nil), defaultGrantFields...)
	sort.Strings(wantFields)
	if !reflect.DeepEqual(allowed, wantFields) {
		t.Errorf("default allow-list = %v, want %v", allowed, wantFields)
	}
	for _, f := range allowed {
		if f == "declared_value_minor" {
			t.Errorf("default allow-list must not expose declared_value_minor: %v", allowed)
		}
	}
	// Backstop expiry is max(window_end, acceptance) + 7 days. Acceptance is
	// before window_end here, because the delivery window is in the future.
	wantGrantExpiry, _ := time.Parse(time.RFC3339Nano, d["window_end"].(string))
	wantGrantExpiry = wantGrantExpiry.Add(7 * 24 * time.Hour)
	gotGrantExpiry, _ := time.Parse(time.RFC3339Nano, grant["expires_at"].(string))
	if !gotGrantExpiry.Equal(wantGrantExpiry) {
		t.Errorf("grant expires_at = %s, want %s", gotGrantExpiry, wantGrantExpiry)
	}
	if obligation["status"] != "EXPECTED" || obligation["kind"] != "SUBCONTRACT" ||
		obligation["delivery_id"] != dID || obligation["grant_id"] != grant["id"] ||
		obligation["payer_tenant_id"] != w.alpha.tenantID || obligation["payee_tenant_id"] != w.beta.tenantID ||
		obligation["amount_minor"].(float64) != 1500000 || obligation["currency"] != "NGN" ||
		obligation["term_days"].(float64) != 7 {
		t.Errorf("accepted obligation = %v", obligation)
	}
	// D-24: accepting does not assign a vehicle or change delivery status.
	gotD := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if gotD["status"] != "OPEN" || gotD["current_assignment"] != nil {
		t.Errorf("delivery after accept = %v", gotD)
	}
	if n := w.count(t, `SELECT count(*) FROM core.grants`); n != 1 {
		t.Errorf("grants = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.obligations`); n != 1 {
		t.Errorf("obligations = %d, want 1", n)
	}
	var eventType, payload string
	var seq int
	var actorTenant, actorUser string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT event_type, seq, actor_tenant_id::text, actor_user_id::text, payload::text
		  FROM core.obligation_events`).Scan(&eventType, &seq, &actorTenant, &actorUser, &payload); err != nil {
		t.Fatalf("load obligation event: %v", err)
	}
	if eventType != "BORN" || seq != 1 || actorTenant != w.beta.tenantID ||
		!strings.Contains(payload, grant["id"].(string)) || !strings.Contains(payload, offerID) {
		t.Errorf("obligation event = %s seq=%d tenant=%s user=%s payload=%s",
			eventType, seq, actorTenant, actorUser, payload)
	}
	actions := w.auditActions(t, w.alpha.tenantID, dID)
	for _, action := range []string{"delivery.created", "offer.created", "offer.accepted", "grant.issued", "obligation.created"} {
		if actions[action] != 1 {
			t.Errorf("alpha timeline %s = %d, want 1 (all %v)", action, actions[action], actions)
		}
	}
	var auditActor, auditActorType string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT actor_id::text, actor_type FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'offer.accepted' AND subject_id = $2`,
		w.alpha.tenantID, dID).Scan(&auditActor, &auditActorType); err != nil {
		t.Fatalf("load offer.accepted audit: %v", err)
	}
	if auditActorType != "user" || auditActor == w.dispatcherID || auditActor == "" {
		t.Errorf("offer.accepted actor = %s/%s, want B's dispatcher", auditActorType, auditActor)
	}
	// B's own user id is the actor, even though the row lives in A's timeline.
	var betaDispID string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT id::text FROM core.users WHERE tenant_id = $1 AND lower(email) = 'dispatcher@beta.test'`,
		w.beta.tenantID).Scan(&betaDispID); err != nil {
		t.Fatalf("load beta dispatcher id: %v", err)
	}
	if auditActor != betaDispID {
		t.Errorf("offer.accepted actor = %s, want beta dispatcher %s", auditActor, betaDispID)
	}

	// Idempotency replay with same key returns identical 201; accepting an
	// already accepted offer without a key is 200 and creates nothing new.
	acceptReplay := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "accept-1"})
	if acceptReplay.Code != http.StatusCreated || !sameJSON(acceptRec.Body.Bytes(), acceptReplay.Body.Bytes()) {
		t.Errorf("accept replay = %d %s, want identical 201", acceptReplay.Code, acceptReplay.Body.String())
	}
	repeat := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil, nil)
	repeated := mustStatus(t, repeat, http.StatusOK)
	if repeated["grant"].(map[string]any)["id"] != grant["id"] ||
		repeated["obligation"].(map[string]any)["id"] != obligation["id"] ||
		repeated["offer"].(map[string]any)["status"] != "ACCEPTED" {
		t.Errorf("repeated accept = %v", repeated)
	}
	if n := w.count(t, `SELECT count(*) FROM core.grants`); n != 1 {
		t.Errorf("grants after repeat = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.obligations`); n != 1 {
		t.Errorf("obligations after repeat = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'grant.issued'`); n != 1 {
		t.Errorf("grant.issued after repeat = %d, want 1", n)
	}
	// A repeated accept through a fresh key stores 200 for that key.
	repeatKey := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "accept-already"})
	mustStatus(t, repeatKey, http.StatusOK)
	repeatKeyReplay := call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/accept", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "accept-already"})
	if repeatKeyReplay.Code != http.StatusOK || !sameJSON(repeatKey.Body.Bytes(), repeatKeyReplay.Body.Bytes()) {
		t.Errorf("repeat-key replay = %d %s, want identical 200", repeatKeyReplay.Code, repeatKeyReplay.Body.String())
	}

	// Terminal offer cannot be declined or withdrawn.
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/decline", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+offerID+"/withdraw", w.dispatcherToken, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")

	// Grant metadata is visible to both parties, not to a third tenant.
	grantID := grant["id"].(string)
	for _, tc := range []struct {
		token string
		want  int
	}{
		{w.dispatcherToken, http.StatusOK},
		{w.betaDispatcher, http.StatusOK},
		{w.gammaDispatcher, http.StatusNotFound},
	} {
		rec := call(t, h, http.MethodGet, "/v1/grants/"+grantID, tc.token, nil, nil)
		body := mustStatus(t, rec, tc.want)
		if tc.want == http.StatusOK {
			gg := body["grant"].(map[string]any)
			if gg["status"] != "ACTIVE" || gg["price_minor"].(float64) != 1500000 {
				t.Errorf("grant metadata = %v", gg)
			}
		}
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/grants/not-a-uuid", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/grants/00000000-0000-0000-0000-000000000000", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")

	// Shared projection: only id + allow-listed fields, never declared value
	// or internal status/tenant columns.
	shared := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusOK)
	projection := shared["delivery"].(map[string]any)
	wantKeys := append([]string{"id"}, defaultGrantFields...)
	sort.Strings(wantKeys)
	gotKeys := make([]string, 0, len(projection))
	for k := range projection {
		gotKeys = append(gotKeys, k)
	}
	sort.Strings(gotKeys)
	if !reflect.DeepEqual(gotKeys, wantKeys) {
		t.Errorf("shared projection keys = %v, want exactly %v", gotKeys, wantKeys)
	}
	if _, leaked := projection["declared_value_minor"]; leaked {
		t.Errorf("shared projection leaked declared_value_minor: %v", projection)
	}
	if projection["id"] != dID || projection["pickup_address"] != d["pickup_address"] ||
		projection["consignee_phone"] != d["consignee_phone"] || projection["currency"] != "NGN" {
		t.Errorf("shared projection values = %v", projection)
	}
	if shared["grant"].(map[string]any)["id"] != grantID ||
		shared["grant"].(map[string]any)["status"] != "ACTIVE" {
		t.Errorf("shared grant metadata = %v", shared["grant"])
	}
	// A (grantor) does not use the grantee projection; C sees nothing.
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.dispatcherToken, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/not-a-uuid", w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Decline flow on a second delivery, including idempotent key replay.
	d2 := createDelivery(t, h, w.dispatcherToken, base.Add(24*time.Hour))
	d2ID := d2["id"].(string)
	o2 := createOffer(t, h, w.dispatcherToken, d2ID, offerPayload(w.beta.tenantID, 900000, 3, expiry), nil)
	o2ID := o2["id"].(string)
	declineRec := call(t, h, http.MethodPost, "/v1/offers/"+o2ID+"/decline", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "decline-1"})
	decreased := mustStatus(t, declineRec, http.StatusOK)["offer"].(map[string]any)
	if decreased["status"] != "DECLINED" || decreased["effective_status"] != "DECLINED" || decreased["decided_at"] == nil {
		t.Errorf("declined offer = %v", decreased)
	}
	declineReplay := call(t, h, http.MethodPost, "/v1/offers/"+o2ID+"/decline", w.betaDispatcher, nil,
		map[string]string{"Idempotency-Key": "decline-1"})
	if declineReplay.Code != http.StatusOK || !sameJSON(declineRec.Body.Bytes(), declineReplay.Body.Bytes()) {
		t.Errorf("decline replay = %d %s, want identical 200", declineReplay.Code, declineReplay.Body.String())
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'offer.declined' AND subject_id = $1`, d2ID); n != 1 {
		t.Errorf("offer.declined audits = %d, want 1", n)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o2ID+"/decline", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o2ID+"/accept", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o2ID+"/withdraw", w.dispatcherToken, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	if n := w.count(t, `SELECT count(*) FROM core.grants WHERE delivery_id = $1`, d2ID); n != 0 {
		t.Errorf("grants created by decline = %d, want 0", n)
	}

	// Withdraw flow on the same delivery after a decline (a new offer is
	// allowed because the previous one is terminal).
	o3 := createOffer(t, h, w.dispatcherToken, d2ID, offerPayload(w.beta.tenantID, 950000, 3, expiry), nil)
	o3ID := o3["id"].(string)
	withdrawRec := call(t, h, http.MethodPost, "/v1/offers/"+o3ID+"/withdraw", w.dispatcherToken, nil,
		map[string]string{"Idempotency-Key": "withdraw-1"})
	withdrawn := mustStatus(t, withdrawRec, http.StatusOK)["offer"].(map[string]any)
	if withdrawn["status"] != "WITHDRAWN" || withdrawn["effective_status"] != "WITHDRAWN" {
		t.Errorf("withdrawn offer = %v", withdrawn)
	}
	withdrawReplay := call(t, h, http.MethodPost, "/v1/offers/"+o3ID+"/withdraw", w.dispatcherToken, nil,
		map[string]string{"Idempotency-Key": "withdraw-1"})
	if withdrawReplay.Code != http.StatusOK || !sameJSON(withdrawRec.Body.Bytes(), withdrawReplay.Body.Bytes()) {
		t.Errorf("withdraw replay = %d %s, want identical 200", withdrawReplay.Code, withdrawReplay.Body.String())
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'offer.withdrawn' AND subject_id = $1`, d2ID); n != 1 {
		t.Errorf("offer.withdrawn audits = %d, want 1", n)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o3ID+"/withdraw", w.dispatcherToken, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o3ID+"/accept", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o3ID+"/decline", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_NOT_OPEN")

	// Expiry is derived on read and lazily recorded when a new offer replaces
	// an expired OPEN one for the same delivery + invitee.
	d3 := createDelivery(t, h, w.dispatcherToken, base.Add(48*time.Hour))
	d3ID := d3["id"].(string)
	shortExpiry := time.Now().UTC().Add(1200 * time.Millisecond)
	o4 := createOffer(t, h, w.dispatcherToken, d3ID,
		offerPayload(w.beta.tenantID, 700000, 3, shortExpiry), nil)
	o4ID := o4["id"].(string)
	time.Sleep(1400 * time.Millisecond)
	listed := mustStatus(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.betaDispatcher, nil, nil),
		http.StatusOK)["offers"].([]any)
	foundExpired := false
	for _, item := range listed {
		o := item.(map[string]any)
		if o["id"] == o4ID {
			foundExpired = o["effective_status"] == "EXPIRED" && o["status"] == "OPEN"
		}
	}
	if !foundExpired {
		t.Errorf("expired OPEN offer not reported as effective EXPIRED: %v", listed)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o4ID+"/accept", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_EXPIRED")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o4ID+"/decline", w.betaDispatcher, nil, nil),
		http.StatusConflict, "OFFER_EXPIRED")
	wantErr(t, call(t, h, http.MethodPost, "/v1/offers/"+o4ID+"/withdraw", w.dispatcherToken, nil, nil),
		http.StatusConflict, "OFFER_EXPIRED")
	o5 := createOffer(t, h, w.dispatcherToken, d3ID,
		offerPayload(w.beta.tenantID, 750000, 3, expiry), nil)
	if o5["status"] != "OPEN" {
		t.Errorf("replacement offer = %v", o5)
	}
	var oldStatus string
	if err := w.pool.QueryRow(context.Background(),
		`SELECT status FROM core.offers WHERE id = $1`, o4ID).Scan(&oldStatus); err != nil {
		t.Fatalf("load lazy-expired offer: %v", err)
	}
	if oldStatus != "EXPIRED" {
		t.Errorf("lazy-expired offer status = %s, want EXPIRED", oldStatus)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'offer.expired' AND subject_id = $1`, d3ID); n != 1 {
		t.Errorf("offer.expired audits = %d, want 1", n)
	}

	// Offers are refused on deliveries that can no longer be offered.
	d4 := createDelivery(t, h, w.dispatcherToken, base.Add(72*time.Hour))
	d4ID := d4["id"].(string)
	if _, err := w.pool.Exec(context.Background(),
		`UPDATE core.deliveries SET status = 'CANCELLED', cancelled_at = now() WHERE id = $1`, d4ID); err != nil {
		t.Fatalf("mark delivery cancelled: %v", err)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+d4ID+"/offers", w.dispatcherToken,
		offerPayload(w.beta.tenantID, 500000, 1, expiry), nil),
		http.StatusConflict, "DELIVERY_CANCELLED")
	d5 := createDelivery(t, h, w.dispatcherToken, base.Add(96*time.Hour))
	d5ID := d5["id"].(string)
	if _, err := w.pool.Exec(context.Background(),
		`UPDATE core.deliveries SET status = 'DELIVERED', pod_at = now() WHERE id = $1`, d5ID); err != nil {
		t.Fatalf("mark delivery delivered: %v", err)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+d5ID+"/offers", w.dispatcherToken,
		offerPayload(w.beta.tenantID, 500000, 1, expiry), nil),
		http.StatusConflict, "DELIVERY_NOT_OFFERABLE")
}

func TestAcceptConcurrencyAndAcceptVsWithdrawRace(t *testing.T) {
	w := newWorld(t)
	h := w.h
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	expiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	// 20 concurrent accepts of the same open offer: exactly one 201 (creates
	// grant + obligation), all others 200 with the same grant and obligation.
	d := createDelivery(t, h, w.dispatcherToken, base)
	dID := d["id"].(string)
	o := createOffer(t, h, w.dispatcherToken, dID, offerPayload(w.beta.tenantID, 1200000, 5, expiry), nil)
	oID := o["id"].(string)

	const racers = 20
	start := make(chan struct{})
	results := make([]*httptest.ResponseRecorder, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i] = call(t, h, http.MethodPost, "/v1/offers/"+oID+"/accept", w.betaDispatcher, nil, nil)
		}(i)
	}
	close(start)
	wg.Wait()

	created, repeats := 0, 0
	var grantID, obligationID string
	for i, rec := range results {
		if rec.Code == http.StatusCreated {
			created++
		} else if rec.Code == http.StatusOK {
			repeats++
		} else {
			t.Fatalf("racer %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
		if rec.Code == http.StatusCreated || rec.Code == http.StatusOK {
			body := mustStatus(t, rec, rec.Code)
			gid := body["grant"].(map[string]any)["id"].(string)
			oid := body["obligation"].(map[string]any)["id"].(string)
			if grantID == "" {
				grantID, obligationID = gid, oid
			} else if gid != grantID || oid != obligationID {
				t.Errorf("racer %d returned grant=%s obligation=%s, want %s/%s", i, gid, oid, grantID, obligationID)
			}
		}
	}
	if created != 1 || repeats != racers-1 {
		t.Errorf("concurrent accepts: 201=%d 200=%d, want 1 and %d", created, repeats, racers-1)
	}
	if n := w.count(t, `SELECT count(*) FROM core.grants WHERE offer_id = $1`, oID); n != 1 {
		t.Errorf("grants for offer = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.obligations WHERE grant_id = $1`, grantID); n != 1 {
		t.Errorf("obligations for grant = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.obligation_events`); n != 1 {
		t.Errorf("obligation events = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'offer.accepted'`); n != 1 {
		t.Errorf("offer.accepted audits = %d, want 1", n)
	}

	// Accept vs withdraw on the same offer races through the delivery lock:
	// exactly one side wins and the database agrees with the response.
	for i := 0; i < 12; i++ {
		di := createDelivery(t, h, w.dispatcherToken, base.Add(time.Duration(i+1)*time.Hour))
		diID := di["id"].(string)
		oi := createOffer(t, h, w.dispatcherToken, diID,
			offerPayload(w.beta.tenantID, int64(800000+i), 2, expiry), nil)
		oiID := oi["id"].(string)
		var acceptRec, withdrawRec *httptest.ResponseRecorder
		gate := make(chan struct{})
		var race sync.WaitGroup
		race.Add(2)
		go func() {
			defer race.Done()
			<-gate
			acceptRec = call(t, h, http.MethodPost, "/v1/offers/"+oiID+"/accept", w.betaDispatcher, nil, nil)
		}()
		go func() {
			defer race.Done()
			<-gate
			withdrawRec = call(t, h, http.MethodPost, "/v1/offers/"+oiID+"/withdraw", w.dispatcherToken, nil, nil)
		}()
		close(gate)
		race.Wait()

		acceptWon := acceptRec.Code == http.StatusCreated
		withdrawWon := withdrawRec.Code == http.StatusOK
		if acceptWon == withdrawWon {
			t.Fatalf("race %d: accept=%d withdraw=%d; want exactly one winner (bodies %s | %s)",
				i, acceptRec.Code, withdrawRec.Code, acceptRec.Body.String(), withdrawRec.Body.String())
		}
		var status string
		if err := w.pool.QueryRow(context.Background(),
			`SELECT status FROM core.offers WHERE id = $1`, oiID).Scan(&status); err != nil {
			t.Fatalf("race %d load offer: %v", i, err)
		}
		if acceptWon {
			if withdrawRec.Code != http.StatusConflict {
				t.Errorf("race %d withdraw loser = %d, want 409", i, withdrawRec.Code)
			}
			if status != "ACCEPTED" {
				t.Errorf("race %d accepted offer status = %s", i, status)
			}
			if n := w.count(t, `SELECT count(*) FROM core.grants WHERE delivery_id = $1`, diID); n != 1 {
				t.Errorf("race %d grants = %d, want 1", i, n)
			}
			if n := w.count(t, `SELECT count(*) FROM core.obligations WHERE delivery_id = $1`, diID); n != 1 {
				t.Errorf("race %d obligations = %d, want 1", i, n)
			}
		} else {
			if acceptRec.Code != http.StatusConflict {
				t.Errorf("race %d accept loser = %d, want 409", i, acceptRec.Code)
			}
			if status != "WITHDRAWN" {
				t.Errorf("race %d withdrawn offer status = %s", i, status)
			}
			if n := w.count(t, `SELECT count(*) FROM core.grants WHERE delivery_id = $1`, diID); n != 0 {
				t.Errorf("race %d grants after withdraw = %d, want 0", i, n)
			}
			if n := w.count(t, `SELECT count(*) FROM core.obligations WHERE delivery_id = $1`, diID); n != 0 {
				t.Errorf("race %d obligations after withdraw = %d, want 0", i, n)
			}
		}
	}
}

func TestGrantRevocationSharedProjectionAndImmutability(t *testing.T) {
	w := newWorld(t)
	h := w.h
	ctx := context.Background()
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	expiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	// Set up an accepted grant.
	d := createDelivery(t, h, w.dispatcherToken, base)
	dID := d["id"].(string)
	o := createOffer(t, h, w.dispatcherToken, dID, offerPayload(w.beta.tenantID, 1100000, 4, expiry), nil)
	accepted := acceptOffer(t, h, w.betaDispatcher, o["id"].(string), nil)
	grantID := accepted["grant"].(map[string]any)["id"].(string)
	obligationID := accepted["obligation"].(map[string]any)["id"].(string)

	// Default projection is exactly id + default allow-list.
	shared := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusOK)
	projection := shared["delivery"].(map[string]any)
	if _, leaked := projection["declared_value_minor"]; leaked {
		t.Fatalf("shared projection leaked declared_value_minor")
	}
	if len(projection) != len(defaultGrantFields)+1 {
		t.Errorf("default projection has %d keys, want %d: %v", len(projection), len(defaultGrantFields)+1, projection)
	}

	// A narrower grant projects only its listed fields; a grant that explicitly
	// includes declared_value_minor exposes it. Direct inserts are used because
	// the immutable-column trigger forbids updating allowed_fields afterwards.
	dNarrow := createDelivery(t, h, w.dispatcherToken, base.Add(time.Hour))
	dNarrowID := dNarrow["id"].(string)
	makeDirectAccepted := func(deliveryID string, fields []string, createdAt, expiresAt time.Time) (string, string) {
		t.Helper()
		var oid, gid string
		if err := w.pool.QueryRow(ctx, `
			INSERT INTO core.offers
			    (delivery_id, from_tenant_id, to_tenant_id, price_minor, currency, term_days,
			     status, expires_at, created_by, created_at, decided_at)
			VALUES ($1, $2, $3, 500000, 'NGN', 2, 'ACCEPTED', $4, $5, $6, $6)
			RETURNING id::text`,
			deliveryID, w.alpha.tenantID, w.beta.tenantID, expiresAt, w.dispatcherID, createdAt,
		).Scan(&oid); err != nil {
			t.Fatalf("insert direct offer: %v", err)
		}
		if err := w.pool.QueryRow(ctx, `
			INSERT INTO core.grants
			    (delivery_id, offer_id, grantor_tenant_id, grantee_tenant_id,
			     allowed_fields, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING id::text`,
			deliveryID, oid, w.alpha.tenantID, w.beta.tenantID, fields, expiresAt, createdAt,
		).Scan(&gid); err != nil {
			t.Fatalf("insert direct grant: %v", err)
		}
		return oid, gid
	}
	now := time.Now().UTC()
	_, _ = makeDirectAccepted(dNarrowID, []string{"pickup_address", "window_end"}, now, now.Add(time.Hour))
	narrow := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dNarrowID, w.betaDispatcher, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	narrowKeys := make([]string, 0, len(narrow))
	for k := range narrow {
		narrowKeys = append(narrowKeys, k)
	}
	sort.Strings(narrowKeys)
	if !reflect.DeepEqual(narrowKeys, []string{"id", "pickup_address", "window_end"}) {
		t.Errorf("narrow projection keys = %v, want [id pickup_address window_end]", narrowKeys)
	}

	dWide := createDelivery(t, h, w.dispatcherToken, base.Add(2*time.Hour))
	dWideID := dWide["id"].(string)
	_, _ = makeDirectAccepted(dWideID, []string{"declared_value_minor", "currency"}, now, now.Add(time.Hour))
	wide := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dWideID, w.betaDispatcher, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if wide["declared_value_minor"].(float64) != 2500000 || wide["currency"] != "NGN" {
		t.Errorf("explicitly-allow-listed projection = %v", wide)
	}
	if len(wide) != 3 {
		t.Errorf("wide projection keys = %v, want id, declared_value_minor, currency", wide)
	}

	// Revoke: soft-drain. Shared read stays while draining; new work is blocked.
	revokeRec := call(t, h, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.dispatcherToken, nil,
		map[string]string{"Idempotency-Key": "revoke-1"})
	revoked := mustStatus(t, revokeRec, http.StatusOK)["grant"].(map[string]any)
	if revoked["status"] != "REVOKED" || revoked["revoked_at"] == nil {
		t.Errorf("revoked grant = %v", revoked)
	}
	var revokedAt string
	if err := w.pool.QueryRow(ctx, `SELECT revoked_at::text FROM core.grants WHERE id = $1`, grantID).Scan(&revokedAt); err != nil {
		t.Fatalf("load revoked_at: %v", err)
	}
	replay := call(t, h, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.dispatcherToken, nil,
		map[string]string{"Idempotency-Key": "revoke-1"})
	if replay.Code != http.StatusOK || !sameJSON(revokeRec.Body.Bytes(), replay.Body.Bytes()) {
		t.Errorf("revoke replay = %d %s", replay.Code, replay.Body.String())
	}
	again := mustStatus(t, call(t, h, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.dispatcherToken, nil, nil),
		http.StatusOK)["grant"].(map[string]any)
	if again["status"] != "REVOKED" || again["revoked_at"] != revoked["revoked_at"] {
		t.Errorf("repeat revoke = %v, want same revoked_at", again)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'grant.revoked' AND subject_id = $1`, dID); n != 1 {
		t.Errorf("grant.revoked audits = %d, want 1", n)
	}
	if n := w.count(t, `SELECT count(*) FROM core.audit_events WHERE action = 'grant.revoked' AND actor_id = $1`, w.dispatcherID); n != 1 {
		t.Errorf("grant.revoked by A audits = %d, want 1", n)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.betaDispatcher, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/"+grantID+"/revoke", w.gammaDispatcher, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/not-a-uuid/revoke", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/00000000-0000-0000-0000-000000000000/revoke", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "GRANT_NOT_FOUND")

	for _, token := range []string{w.dispatcherToken, w.betaDispatcher} {
		g := mustStatus(t, call(t, h, http.MethodGet, "/v1/grants/"+grantID, token, nil, nil),
			http.StatusOK)["grant"].(map[string]any)
		if g["status"] != "REVOKED" {
			t.Errorf("grant after revoke = %v", g)
		}
	}
	draining := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusOK)
	if draining["grant"].(map[string]any)["status"] != "REVOKED" {
		t.Errorf("draining grant status = %v", draining["grant"])
	}
	// Revoked grant blocks new assignment, even though B can still read.
	vB := createVehicle(t, h, w.betaAdminToken, "BETA-REVOKE-1")
	vBID := vB["id"].(string)
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vBID), http.StatusConflict, "GRANT_REVOKED")

	// Active grant on a terminal delivery is ended immediately and hidden.
	dTerm := createDelivery(t, h, w.dispatcherToken, base.Add(3*time.Hour))
	dTermID := dTerm["id"].(string)
	oT := createOffer(t, h, w.dispatcherToken, dTermID, offerPayload(w.beta.tenantID, 600000, 1, expiry), nil)
	gTermID := acceptOffer(t, h, w.betaDispatcher, oT["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
	if _, err := w.pool.Exec(ctx,
		`UPDATE core.deliveries SET status = 'DELIVERED', pod_at = now() WHERE id = $1`, dTermID); err != nil {
		t.Fatalf("mark delivery delivered: %v", err)
	}
	gTerm := mustStatus(t, call(t, h, http.MethodGet, "/v1/grants/"+gTermID, w.betaDispatcher, nil, nil),
		http.StatusOK)["grant"].(map[string]any)
	if gTerm["status"] != "ENDED" {
		t.Errorf("grant on terminal delivery status = %v", gTerm)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dTermID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/"+gTermID+"/revoke", w.dispatcherToken, nil, nil),
		http.StatusConflict, "GRANT_ENDED")
	wantErr(t, w.assign(t, w.betaDispatcher, dTermID, vBID), http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Revoked grant also ends when the delivery reaches a terminal state.
	// Use a fresh grant on a fresh delivery, revoke, then complete the delivery.
	dEnd := createDelivery(t, h, w.dispatcherToken, base.Add(4*time.Hour))
	dEndID := dEnd["id"].(string)
	oEnd := createOffer(t, h, w.dispatcherToken, dEndID, offerPayload(w.beta.tenantID, 610000, 1, expiry), nil)
	gEndID := acceptOffer(t, h, w.betaDispatcher, oEnd["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
	mustStatus(t, call(t, h, http.MethodPost, "/v1/grants/"+gEndID+"/revoke", w.dispatcherToken, nil, nil),
		http.StatusOK)
	if _, err := w.pool.Exec(ctx,
		`UPDATE core.deliveries SET status = 'CANCELLED', cancelled_at = now() WHERE id = $1`, dEndID); err != nil {
		t.Fatalf("mark delivery cancelled: %v", err)
	}
	gEnd := mustStatus(t, call(t, h, http.MethodGet, "/v1/grants/"+gEndID, w.dispatcherToken, nil, nil),
		http.StatusOK)["grant"].(map[string]any)
	if gEnd["status"] != "ENDED" {
		t.Errorf("revoked grant after terminal delivery = %v", gEnd)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dEndID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Expired grant is ended and hidden from both /grants status and /shared.
	dExp := createDelivery(t, h, w.dispatcherToken, base.Add(5*time.Hour))
	dExpID := dExp["id"].(string)
	past := now.Add(-48 * time.Hour)
	_, gExpID := makeDirectAccepted(dExpID, defaultGrantFields, past, past.Add(24*time.Hour))
	gExp := mustStatus(t, call(t, h, http.MethodGet, "/v1/grants/"+gExpID, w.dispatcherToken, nil, nil),
		http.StatusOK)["grant"].(map[string]any)
	if gExp["status"] != "ENDED" {
		t.Errorf("expired grant status = %v", gExp)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dExpID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/grants/"+gExpID+"/revoke", w.dispatcherToken, nil, nil),
		http.StatusConflict, "GRANT_ENDED")
	wantErr(t, w.assign(t, w.betaDispatcher, dExpID, vBID), http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Database backstops: immutable columns, append-only events, matching FKs.
	dbErrCode := func(desc string, fn func() error) {
		t.Helper()
		err := fn()
		if err == nil {
			t.Fatalf("%s: expected database error, got nil", desc)
		}
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) {
			t.Fatalf("%s: expected PgError, got %T %v", desc, err, err)
		}
		wantCode := ""
		switch {
		case strings.Contains(desc, "immutable"), strings.Contains(desc, "append-only"):
			wantCode = "23001"
		default:
			wantCode = pgErr.Code
			if pgErr.Code != "23503" && pgErr.Code != "23514" && pgErr.Code != "23001" {
				t.Fatalf("%s: unexpected SQLSTATE %s (%v)", desc, pgErr.Code, pgErr)
			}
			return
		}
		if pgErr.Code != wantCode {
			t.Fatalf("%s: SQLSTATE = %s, want %s (%v)", desc, pgErr.Code, wantCode, pgErr)
		}
	}
	dbErrCode("offer price immutable", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.offers SET price_minor = price_minor + 1 WHERE id = $1`, o["id"])
		return err
	})
	dbErrCode("offer recipient immutable", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.offers SET to_tenant_id = $2 WHERE id = $1`,
			o["id"], w.gamma.tenantID)
		return err
	})
	dbErrCode("offer expiry immutable", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.offers SET expires_at = expires_at + interval '1 hour' WHERE id = $1`, o["id"])
		return err
	})
	dbErrCode("grant allow-list immutable", func() error {
		_, err := w.pool.Exec(ctx,
			`UPDATE core.grants SET allowed_fields = allowed_fields || ARRAY['declared_value_minor'] WHERE id = $1`, grantID)
		return err
	})
	dbErrCode("grant expiry immutable", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.grants SET expires_at = expires_at + interval '1 hour' WHERE id = $1`, grantID)
		return err
	})
	dbErrCode("grant revoke cannot be moved", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.grants SET revoked_at = revoked_at + interval '1 minute' WHERE id = $1`, grantID)
		return err
	})
	dbErrCode("obligation event update append-only", func() error {
		_, err := w.pool.Exec(ctx, `UPDATE core.obligation_events SET event_type = 'DUE' WHERE obligation_id = $1`, obligationID)
		return err
	})
	dbErrCode("obligation event delete append-only", func() error {
		_, err := w.pool.Exec(ctx, `DELETE FROM core.obligation_events WHERE obligation_id = $1`, obligationID)
		return err
	})
	dMismatch := createDelivery(t, h, w.dispatcherToken, base.Add(6*time.Hour))
	dMismatchID := dMismatch["id"].(string)
	var mismatchOfferID string
	if err := w.pool.QueryRow(ctx, `
		INSERT INTO core.offers
		    (delivery_id, from_tenant_id, to_tenant_id, price_minor, currency, term_days,
		     status, expires_at, created_by, created_at, decided_at)
		VALUES ($1, $2, $3, 500000, 'NGN', 2, 'ACCEPTED', $4, $5, $6, $6)
		RETURNING id::text`,
		dMismatchID, w.alpha.tenantID, w.beta.tenantID, now.Add(time.Hour), w.dispatcherID, now,
	).Scan(&mismatchOfferID); err != nil {
		t.Fatalf("insert mismatch offer: %v", err)
	}
	dbErrCode("grant parties must match offer", func() error {
		_, err := w.pool.Exec(ctx, `
			INSERT INTO core.grants
			    (delivery_id, offer_id, grantor_tenant_id, grantee_tenant_id,
			     allowed_fields, expires_at, created_at)
			VALUES ($1, $2, $3, $4, ARRAY['pickup_address'], $5, $6)`,
			dMismatchID, mismatchOfferID, w.alpha.tenantID, w.gamma.tenantID, now.Add(time.Hour), now)
		return err
	})
	dbErrCode("subcontract obligation needs grant", func() error {
		_, err := w.pool.Exec(ctx, `
			INSERT INTO core.obligations
			    (kind, delivery_id, payer_tenant_id, payee_tenant_id, amount_minor, currency, term_days)
			VALUES ('SUBCONTRACT', $1, $2, $3, 1000, 'NGN', 2)`,
			dID, w.alpha.tenantID, w.beta.tenantID)
		return err
	})
}

func TestCrossTenantAssignmentUnderGrantAndSuspension(t *testing.T) {
	w := newWorld(t)
	h := w.h
	ctx := context.Background()
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	expiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	vA := createVehicle(t, h, w.alpha.adminToken, "ALPHA-GRANT-1")
	vAID := vA["id"].(string)
	vA2 := createVehicle(t, h, w.alpha.adminToken, "ALPHA-GRANT-2")
	vA2ID := vA2["id"].(string)
	vB := createVehicle(t, h, w.betaAdminToken, "BETA-GRANT-1")
	vBID := vB["id"].(string)
	vB2 := createVehicle(t, h, w.betaAdminToken, "BETA-GRANT-2")
	vB2ID := vB2["id"].(string)
	vC := createVehicle(t, h, w.gamma.adminToken, "GAMMA-GRANT-1")
	vCID := vC["id"].(string)

	d := createDelivery(t, h, w.dispatcherToken, base)
	dID := d["id"].(string)

	// Before an offer or grant, B cannot see or act on A's delivery; C cannot
	// either. B cannot assign A's vehicle.
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vBID), http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, w.assign(t, w.gammaDispatcher, dID, vCID), http.StatusNotFound, "DELIVERY_NOT_FOUND")
	o := createOffer(t, h, w.dispatcherToken, dID, offerPayload(w.beta.tenantID, 1400000, 7, expiry), nil)
	oID := o["id"].(string)
	// An open offer lets B see the delivery for acceptance, but grants no work.
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vBID), http.StatusConflict, "GRANT_NOT_ACTIVE")
	wantErr(t, w.assign(t, w.gammaDispatcher, dID, vCID), http.StatusNotFound, "DELIVERY_NOT_FOUND")

	accepted := acceptOffer(t, h, w.betaDispatcher, oID, nil)
	grantID := accepted["grant"].(map[string]any)["id"].(string)

	// B cannot use A's vehicle; its own vehicle must exist in its tenant.
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vAID), http.StatusNotFound, "VEHICLE_NOT_FOUND")

	// B assigns its own vehicle under the active grant.
	rec := w.assign(t, w.betaDispatcher, dID, vBID)
	assigned := mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)
	if assigned["tenant_id"] != w.beta.tenantID || assigned["grant_id"] != grantID ||
		assigned["vehicle_id"] != vBID || assigned["delivery_id"] != dID {
		t.Errorf("cross-tenant assignment = %v", assigned)
	}
	assignID := assigned["id"].(string)
	// Audit lands in A's timeline, actor is B's dispatcher, and status moves.
	actions := w.auditActions(t, w.alpha.tenantID, dID)
	if actions["delivery.assigned"] != 1 {
		t.Errorf("delivery.assigned audits = %v", actions)
	}
	var auditActor string
	var after []byte
	if err := w.pool.QueryRow(ctx, `
		SELECT actor_id::text, after FROM core.audit_events
		 WHERE tenant_id = $1 AND subject_id = $2 AND action = 'delivery.assigned'`,
		w.alpha.tenantID, dID).Scan(&auditActor, &after); err != nil {
		t.Fatalf("load assignment audit: %v", err)
	}
	var afterMap map[string]any
	if err := json.Unmarshal(after, &afterMap); err != nil {
		t.Fatalf("decode assignment audit after: %v", err)
	}
	if auditActor != acceptedActorID(t, w, w.beta.tenantID, "dispatcher@beta.test") ||
		afterMap["assignment_tenant_id"] != w.beta.tenantID || afterMap["grant_id"] != grantID {
		t.Errorf("assignment audit actor=%s after=%v", auditActor, afterMap)
	}
	got := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if got["status"] != "ASSIGNED" || got["current_assignment"].(map[string]any)["tenant_id"] != w.beta.tenantID ||
		got["current_assignment"].(map[string]any)["grant_id"] != grantID {
		t.Errorf("owner view after grantee assignment = %v", got)
	}
	if hist := got["assignments"].([]any); len(hist) != 1 {
		t.Errorf("owner assignment history = %v", hist)
	}
	// B's normal delivery endpoint and timeline stay owner-only.
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID+"/timeline", w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// B cannot add a second open assignment or take over another assignment.
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vBID), http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED")
	wantErr(t, w.assign(t, w.betaDispatcher, dID, vB2ID), http.StatusConflict, "DELIVERY_ALREADY_ASSIGNED")
	// B cannot release even its own assignment; C cannot see the delivery.
	wantErr(t, w.release(t, w.betaDispatcher, dID, assignID), http.StatusForbidden, "FORBIDDEN")
	wantErr(t, w.release(t, w.gammaDispatcher, dID, assignID), http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// A sees and releases B's assignment; delivery returns to OPEN; history is
	// preserved and B's vehicle is free again.
	released := mustStatus(t, w.release(t, w.dispatcherToken, dID, assignID), http.StatusOK)["assignment"].(map[string]any)
	if released["released_at"] == nil || released["tenant_id"] != w.beta.tenantID {
		t.Errorf("released grantee assignment = %v", released)
	}
	// B can assign again while the grant is active; A can then replace it with
	// A's own vehicle in one reassignment transaction.
	reassigned := mustStatus(t, w.assign(t, w.betaDispatcher, dID, vBID), http.StatusCreated)["assignment"].(map[string]any)
	secondAssignID := reassigned["id"].(string)
	if secondAssignID == assignID {
		t.Errorf("second B assignment reused id")
	}
	own := mustStatus(t, w.assign(t, w.dispatcherToken, dID, vAID), http.StatusCreated)["assignment"].(map[string]any)
	if own["tenant_id"] != w.alpha.tenantID {
		t.Errorf("owner reassignment = %v", own)
	}
	if _, has := own["grant_id"]; has {
		t.Errorf("owner assignment unexpectedly has grant_id: %v", own)
	}
	got = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+dID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	hist := got["assignments"].([]any)
	if len(hist) != 3 {
		t.Errorf("history length after reassignment = %d, want 3: %v", len(hist), hist)
	}
	byID := map[string]map[string]any{}
	for _, item := range hist {
		m := item.(map[string]any)
		byID[m["id"].(string)] = m
	}
	if byID[assignID]["released_at"] == nil || byID[secondAssignID]["released_at"] == nil {
		t.Errorf("old assignments not released: %v", hist)
	}
	if byID[secondAssignID]["tenant_id"] != w.beta.tenantID {
		t.Errorf("second B assignment lost its tenant: %v", byID[secondAssignID])
	}
	if actions := w.auditActions(t, w.alpha.tenantID, dID); actions["delivery.reassigned"] != 1 ||
		actions["delivery.released"] != 1 || actions["delivery.assigned"] != 2 {
		t.Errorf("assignment audit actions = %v", actions)
	}

	// Revocation does not abort an active assignment, but blocks new work
	// after the delivery returns to OPEN. A can still assign its own vehicle.
	d2 := createDelivery(t, h, w.dispatcherToken, base.Add(time.Hour))
	d2ID := d2["id"].(string)
	o2 := createOffer(t, h, w.dispatcherToken, d2ID, offerPayload(w.beta.tenantID, 1300000, 3, expiry), nil)
	g2ID := acceptOffer(t, h, w.betaDispatcher, o2["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
	bAssign := mustStatus(t, w.assign(t, w.betaDispatcher, d2ID, vBID), http.StatusCreated)["assignment"].(map[string]any)
	bAssignID := bAssign["id"].(string)
	mustStatus(t, call(t, h, http.MethodPost, "/v1/grants/"+g2ID+"/revoke", w.dispatcherToken, nil, nil), http.StatusOK)
	got2 := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d2ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if got2["status"] != "ASSIGNED" || got2["current_assignment"].(map[string]any)["id"] != bAssignID {
		t.Errorf("revocation aborted active assignment: %v", got2)
	}
	mustStatus(t, w.release(t, w.dispatcherToken, d2ID, bAssignID), http.StatusOK)
	wantErr(t, w.assign(t, w.betaDispatcher, d2ID, vB2ID), http.StatusConflict, "GRANT_REVOKED")
	// A's own vehicle is still allowed under a revoked grant.
	own2 := mustStatus(t, w.assign(t, w.dispatcherToken, d2ID, vA2ID), http.StatusCreated)["assignment"].(map[string]any)
	if own2["tenant_id"] != w.alpha.tenantID {
		t.Errorf("owner assignment under revoked grant = %v", own2)
	}

	// Race: revoke vs B's assignment serialize on the delivery row. Either B
	// assigns first (then revoke succeeds) or revoke wins (then B is refused).
	for i := 0; i < 8; i++ {
		di := createDelivery(t, h, w.dispatcherToken, base.Add(time.Duration(i+2)*time.Hour))
		diID := di["id"].(string)
		oi := createOffer(t, h, w.dispatcherToken, diID,
			offerPayload(w.beta.tenantID, int64(500000+i), 2, expiry), nil)
		giID := acceptOffer(t, h, w.betaDispatcher, oi["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
		var assignRec, revokeRec *httptest.ResponseRecorder
		gate := make(chan struct{})
		var race sync.WaitGroup
		race.Add(2)
		go func() {
			defer race.Done()
			<-gate
			assignRec = w.assign(t, w.betaDispatcher, diID, vB2ID)
		}()
		go func() {
			defer race.Done()
			<-gate
			revokeRec = call(t, h, http.MethodPost, "/v1/grants/"+giID+"/revoke", w.dispatcherToken, nil, nil)
		}()
		close(gate)
		race.Wait()
		if revokeRec.Code != http.StatusOK {
			t.Fatalf("race %d revoke status = %d body=%s", i, revokeRec.Code, revokeRec.Body.String())
		}
		if assignRec.Code == http.StatusCreated {
			// Assignment won the lock first; its grant is now revoked but the
			// assignment row remains (soft drain).
			var n int
			if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM core.assignments
				WHERE delivery_id = $1 AND released_at IS NULL`, diID).Scan(&n); err != nil {
				t.Fatalf("race %d count assignment: %v", i, err)
			}
			if n != 1 {
				t.Errorf("race %d: assign succeeded but open assignment count = %d", i, n)
			}
			// Release before reusing vB2 in the next iteration.
			body := mustStatus(t, assignRec, http.StatusCreated)["assignment"].(map[string]any)
			mustStatus(t, w.release(t, w.dispatcherToken, diID, body["id"].(string)), http.StatusOK)
		} else if assignRec.Code == http.StatusConflict {
			// Revoke won; B's assignment was refused and no row exists.
			body := mustStatus(t, assignRec, http.StatusConflict)
			code := body["error"].(map[string]any)["code"]
			if code != "GRANT_REVOKED" && code != "GRANT_NOT_ACTIVE" {
				t.Fatalf("race %d unexpected code %v", i, code)
			}
			var n int
			if err := w.pool.QueryRow(ctx, `SELECT count(*) FROM core.assignments
				WHERE delivery_id = $1`, diID).Scan(&n); err != nil {
				t.Fatalf("race %d count assignment: %v", i, err)
			}
			if n != 0 {
				t.Errorf("race %d: assign refused but assignment rows = %d", i, n)
			}
		} else {
			t.Fatalf("race %d unexpected assign status = %d body=%s", i, assignRec.Code, assignRec.Body.String())
		}
	}

	// Suspension revokes grants where the tenant is grantor or grantee, and
	// the tenant.suspended audit reports the count. A and B continue to keep
	// draining read access where the other side's grant is still within expiry.
	d3 := createDelivery(t, h, w.dispatcherToken, base.Add(10*time.Hour))
	d3ID := d3["id"].(string)
	o3 := createOffer(t, h, w.dispatcherToken, d3ID, offerPayload(w.beta.tenantID, 650000, 2, expiry), nil)
	gAB := acceptOffer(t, h, w.betaDispatcher, o3["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
	// B is grantor on its own delivery offered to A; A accepts.
	dB := createDelivery(t, h, w.betaDispatcher, base.Add(11*time.Hour))
	dBID := dB["id"].(string)
	oB := createOffer(t, h, w.betaDispatcher, dBID, offerPayload(w.alpha.tenantID, 700000, 2, expiry), nil)
	gBA := acceptOffer(t, h, w.dispatcherToken, oB["id"].(string), nil)["grant"].(map[string]any)["id"].(string)
	// Three grants involving B are still unrevoked here: the first delivery's
	// active grant, the A-owned delivery offered to B (gAB), and the B-owned
	// delivery offered to A (gBA). Suspension revokes all three.
	mustStatus(t, call(t, h, http.MethodPost, "/v1/platform/tenants/"+w.beta.tenantID+"/suspend",
		w.platformToken, nil, nil), http.StatusOK)
	if n := w.count(t, `SELECT count(*) FROM core.grants
		WHERE (grantor_tenant_id = $1 OR grantee_tenant_id = $1) AND revoked_at IS NULL`, w.beta.tenantID); n != 0 {
		t.Errorf("unrevoked grants after beta suspension = %d, want 0", n)
	}
	for _, gid := range []string{gAB, gBA} {
		var revoked *time.Time
		if err := w.pool.QueryRow(ctx, `SELECT revoked_at FROM core.grants WHERE id = $1`, gid).Scan(&revoked); err != nil {
			t.Fatalf("load grant %s: %v", gid, err)
		}
		if revoked == nil {
			t.Errorf("grant %s was not revoked by suspension", gid)
		}
	}
	var afterRaw []byte
	if err := w.pool.QueryRow(ctx, `
		SELECT after FROM core.audit_events
		 WHERE action = 'tenant.suspended' AND subject_id = $1`, w.beta.tenantID).Scan(&afterRaw); err != nil {
		t.Fatalf("load tenant.suspended audit: %v", err)
	}
	var suspendedAfter map[string]any
	if err := json.Unmarshal(afterRaw, &suspendedAfter); err != nil {
		t.Fatalf("decode suspended audit: %v", err)
	}
	if suspendedAfter["grants_revoked"].(float64) != 3 {
		t.Errorf("tenant.suspended grants_revoked = %v, want 3", suspendedAfter["grants_revoked"])
	}
	// B's sessions are revoked immediately.
	wantErr(t, call(t, h, http.MethodGet, "/v1/offers?box=inbox", w.betaDispatcher, nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	// A can still read B's shared delivery while draining, but cannot assign
	// a vehicle under the revoked grant.
	shared := mustStatus(t, call(t, h, http.MethodGet, "/v1/shared/deliveries/"+dBID, w.dispatcherToken, nil, nil),
		http.StatusOK)
	if shared["grant"].(map[string]any)["status"] != "REVOKED" {
		t.Errorf("draining grant after grantor suspension = %v", shared["grant"])
	}
	wantErr(t, w.assign(t, w.dispatcherToken, dBID, vA2ID), http.StatusConflict, "GRANT_REVOKED")
}

func acceptedActorID(t *testing.T, w *testWorld, tenantID, email string) string {
	t.Helper()
	var id string
	if err := w.pool.QueryRow(context.Background(), `
		SELECT id::text FROM core.users WHERE tenant_id = $1 AND lower(email) = $2`,
		tenantID, strings.ToLower(email)).Scan(&id); err != nil {
		t.Fatalf("load user %s/%s: %v", tenantID, email, err)
	}
	return id
}

func TestCollaborationRowLevelSecurityAsNonSuperuser(t *testing.T) {
	w := newWorld(t)
	h := w.h
	ctx := context.Background()
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	expiry := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)

	// A private delivery, one with an open offer only, and one with an active
	// grant + B assignment + obligation.
	dPrivate := createDelivery(t, h, w.dispatcherToken, base)
	dPrivateID := dPrivate["id"].(string)
	dOpen := createDelivery(t, h, w.dispatcherToken, base.Add(time.Hour))
	dOpenID := dOpen["id"].(string)
	oOpen := createOffer(t, h, w.dispatcherToken, dOpenID, offerPayload(w.beta.tenantID, 400000, 2, expiry), nil)
	oOpenID := oOpen["id"].(string)

	dGrant := createDelivery(t, h, w.dispatcherToken, base.Add(2*time.Hour))
	dGrantID := dGrant["id"].(string)
	oGrant := createOffer(t, h, w.dispatcherToken, dGrantID, offerPayload(w.beta.tenantID, 500000, 2, expiry), nil)
	accepted := acceptOffer(t, h, w.betaDispatcher, oGrant["id"].(string), nil)
	grantID := accepted["grant"].(map[string]any)["id"].(string)
	obligationID := accepted["obligation"].(map[string]any)["id"].(string)

	vA := createVehicle(t, h, w.alpha.adminToken, "ALPHA-RLS-1")
	mustStatus(t, w.assign(t, w.dispatcherToken, dPrivateID, vA["id"].(string)), http.StatusCreated)
	vB := createVehicle(t, h, w.betaAdminToken, "BETA-RLS-1")
	bAssign := mustStatus(t, w.assign(t, w.betaDispatcher, dGrantID, vB["id"].(string)),
		http.StatusCreated)["assignment"].(map[string]any)
	bAssignID := bAssign["id"].(string)

	// Create a throwaway non-superuser role with table privileges. RLS is
	// ENABLEd and FORCEd on every tenant table, so the role sees only what the
	// policies allow.
	role := fmt.Sprintf("orbit_collab_rls_%d", time.Now().UnixNano())
	quotedRole := pgx.Identifier{role}.Sanitize()
	if _, err := w.pool.Exec(ctx, `CREATE ROLE `+role+` NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE`); err != nil {
		t.Fatalf("create rls role: %v", err)
	}
	defer func() {
		_, _ = w.pool.Exec(context.Background(), `DROP OWNED BY `+quotedRole)
		_, _ = w.pool.Exec(context.Background(), `DROP ROLE `+quotedRole)
	}()
	for _, stmt := range []string{
		`GRANT USAGE ON SCHEMA core TO ` + quotedRole,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA core TO ` + quotedRole,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA core TO ` + quotedRole,
		`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA core TO ` + quotedRole,
	} {
		if _, err := w.pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("grant rls privileges: %v", err)
		}
	}

	type rlsQuery func(pgx.Tx) error
	asTenant := func(tenantID string, fn rlsQuery) error {
		tx, err := w.pool.Begin(ctx)
		if err != nil {
			return err
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+quotedRole); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.platform_admin', 'false', true)`); err != nil {
			return err
		}
		return fn(tx)
	}
	countAs := func(tenantID, query string, args ...any) int {
		t.Helper()
		var n int
		if err := asTenant(tenantID, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, query, args...).Scan(&n)
		}); err != nil {
			t.Fatalf("rls count %q as %s: %v", query, tenantID, err)
		}
		return n
	}
	mustDeny := func(tenantID, desc, query string, args ...any) {
		t.Helper()
		err := asTenant(tenantID, func(tx pgx.Tx) error {
			tag, err := tx.Exec(ctx, query, args...)
			if err == nil && tag.RowsAffected() > 0 {
				return fmt.Errorf("statement affected %d rows", tag.RowsAffected())
			}
			return err
		})
		if err != nil {
			// An error is a denial unless it is our own "affected rows" message.
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				if pgErr.Code != "42501" && pgErr.Code != "23001" && pgErr.Code != "23503" &&
					pgErr.Code != "23514" && pgErr.Code != "23505" {
					t.Fatalf("%s: unexpected SQLSTATE %s (%v)", desc, pgErr.Code, pgErr)
				}
				return
			}
			t.Fatalf("%s: %v", desc, err)
		}
		// No error and zero rows affected is a denial for UPDATE/DELETE:
		// RLS made no row visible, so there was nothing to change.
	}

	// Delivery visibility: A sees its 3; B sees the open-offer delivery and
	// the granted delivery (2), not the private one; C sees none.
	if n := countAs(w.alpha.tenantID, `SELECT count(*) FROM core.deliveries`); n != 3 {
		t.Errorf("RLS A deliveries = %d, want 3", n)
	}
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.deliveries`); n != 2 {
		t.Errorf("RLS B deliveries = %d, want 2", n)
	}
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.deliveries`); n != 0 {
		t.Errorf("RLS C deliveries = %d, want 0", n)
	}
	// The RLS policy itself allows B to see the two A-owned rows linked by an
	// offer or grant; the application still adds tenant_id = B to its normal
	// reads (checked through the API in the lifecycle test).
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.deliveries WHERE tenant_id = $1`, w.alpha.tenantID); n != 2 {
		t.Errorf("RLS B sees alpha-owned rows = %d, want 2", n)
	}
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.deliveries WHERE id = $1`, dPrivateID); n != 0 {
		t.Errorf("RLS B sees private delivery = %d, want 0", n)
	}
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.deliveries WHERE tenant_id = $1`, w.alpha.tenantID); n != 0 {
		t.Errorf("RLS C sees alpha-owned rows = %d, want 0", n)
	}

	// Offers, grants, obligations, events and assignments respect the policies.
	if n := countAs(w.alpha.tenantID, `SELECT count(*) FROM core.offers`); n != 2 {
		t.Errorf("RLS A offers = %d, want 2", n)
	}
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.offers`); n != 2 {
		t.Errorf("RLS B offers = %d, want 2", n)
	}
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.offers`); n != 0 {
		t.Errorf("RLS C offers = %d, want 0", n)
	}
	for _, tc := range []struct {
		tenant string
		want   int
	}{
		{w.alpha.tenantID, 1}, {w.beta.tenantID, 1}, {w.gamma.tenantID, 0},
	} {
		if n := countAs(tc.tenant, `SELECT count(*) FROM core.grants`); n != tc.want {
			t.Errorf("RLS grants for %s = %d, want %d", tc.tenant, n, tc.want)
		}
		if n := countAs(tc.tenant, `SELECT count(*) FROM core.obligations`); n != tc.want {
			t.Errorf("RLS obligations for %s = %d, want %d", tc.tenant, n, tc.want)
		}
		if n := countAs(tc.tenant, `SELECT count(*) FROM core.obligation_events`); n != tc.want {
			t.Errorf("RLS obligation_events for %s = %d, want %d", tc.tenant, n, tc.want)
		}
	}
	// A sees all assignments on its deliveries (its own + B's); B sees only
	// its own row, not A's private assignment; C sees none.
	if n := countAs(w.alpha.tenantID, `SELECT count(*) FROM core.assignments`); n != 2 {
		t.Errorf("RLS A assignments = %d, want 2", n)
	}
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.assignments`); n != 1 {
		t.Errorf("RLS B assignments = %d, want 1", n)
	}
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.assignments WHERE id = $1`, bAssignID); n != 1 {
		t.Errorf("RLS B cannot see own assignment row = %d", n)
	}
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.assignments`); n != 0 {
		t.Errorf("RLS C assignments = %d, want 0", n)
	}
	// Cross-tenant audit rows live in A's timeline; B's context does not see
	// them even though B's user was the actor.
	if n := countAs(w.beta.tenantID, `SELECT count(*) FROM core.audit_events WHERE tenant_id = $1`, w.alpha.tenantID); n != 0 {
		t.Errorf("RLS B sees alpha audit rows = %d, want 0", n)
	}
	var alphaAcceptAudits int
	if err := asTenant(w.alpha.tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM core.audit_events
			 WHERE tenant_id = $1 AND subject_id = $2 AND action = 'offer.accepted'`,
			w.alpha.tenantID, dGrantID).Scan(&alphaAcceptAudits)
	}); err != nil {
		t.Fatalf("RLS A audit query: %v", err)
	}
	if alphaAcceptAudits != 1 {
		t.Errorf("RLS A offer.accepted audit count = %d, want 1", alphaAcceptAudits)
	}

	// D-27 lock path under RLS as a non-superuser: B may lock the delivery
	// row for accept while only an open offer exists, and may lock the offer
	// row. Both locks are rolled back with the transaction.
	if err := asTenant(w.beta.tenantID, func(tx pgx.Tx) error {
		var lockedID, lockedOffer string
		if err := tx.QueryRow(ctx, `SELECT id::text FROM core.deliveries WHERE id = $1 FOR UPDATE`, dOpenID).Scan(&lockedID); err != nil {
			t.Errorf("RLS B FOR UPDATE on open-offer delivery: %v", err)
		}
		if err := tx.QueryRow(ctx, `SELECT id::text FROM core.offers WHERE id = $1 FOR UPDATE`, oOpenID).Scan(&lockedOffer); err != nil {
			t.Errorf("RLS B FOR UPDATE on open offer: %v", err)
		}
		if lockedID != dOpenID || lockedOffer != oOpenID {
			t.Errorf("RLS lock returned %q / %q", lockedID, lockedOffer)
		}
		return nil
	}); err != nil {
		t.Fatalf("RLS lock tx: %v", err)
	}
	// Cross-tenant audit insert is allowed for B when an offer links the two
	// tenants (the timeline row lives in A's tenant), and refused for C.
	if err := asTenant(w.beta.tenantID, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO core.audit_events
			    (tenant_id, actor_type, actor_id, action, subject_type, subject_id)
			VALUES ($1, 'user', $2, 'offer.accepted', 'delivery', $3)`,
			w.alpha.tenantID, acceptedActorID(t, w, w.beta.tenantID, "dispatcher@beta.test"), dOpenID)
		return err
	}); err != nil {
		t.Fatalf("RLS B cross-tenant audit insert should be allowed: %v", err)
	}
	mustDeny(w.gamma.tenantID, "C cannot insert cross-tenant audit row",
		`INSERT INTO core.audit_events
		    (tenant_id, actor_type, action, subject_type, subject_id)
		 VALUES ($1, 'system', 'offer.accepted', 'delivery', $2)`,
		w.alpha.tenantID, dOpenID)

	// Negative write checks: C cannot touch rows; B cannot widen grants,
	// cancel a delivery, or insert a grant without an accepted offer.
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.audit_events WHERE tenant_id = $1`, w.alpha.tenantID); n != 0 {
		t.Errorf("RLS C sees alpha audit rows = %d", n)
	}
	mustDeny(w.gamma.tenantID, "C cannot update A delivery",
		`UPDATE core.deliveries SET pickup_address = 'hacked' WHERE id = $1`, dPrivateID)
	mustDeny(w.gamma.tenantID, "C cannot update grant",
		`UPDATE core.grants SET revoked_at = now() WHERE id = $1`, grantID)
	// B updating the granted delivery to CANCELLED violates the WITH CHECK
	// branch (active grant + non-terminal statuses only).
	mustDeny(w.beta.tenantID, "B cannot cancel delivery via grant",
		`UPDATE core.deliveries SET status = 'CANCELLED', cancelled_at = now() WHERE id = $1`, dGrantID)
	// B cannot self-issue a grant from an offer that is still OPEN.
	mustDeny(w.beta.tenantID, "B cannot insert grant before offer accepted",
		`INSERT INTO core.grants
		    (delivery_id, offer_id, grantor_tenant_id, grantee_tenant_id,
		     allowed_fields, expires_at)
		 VALUES ($1, $2, $3, $4, ARRAY['pickup_address'], now() + interval '1 hour')`,
		dOpenID, oOpenID, w.alpha.tenantID, w.beta.tenantID)
	// B cannot widen the allow-list even though it can see and update the
	// grant row; the immutable-column trigger is the backstop.
	mustDeny(w.beta.tenantID, "B cannot widen grant allow-list",
		`UPDATE core.grants SET allowed_fields = allowed_fields || ARRAY['declared_value_minor'] WHERE id = $1`, grantID)
	// B cannot mutate an obligation (no update policy).
	mustDeny(w.beta.tenantID, "B cannot update obligation",
		`UPDATE core.obligations SET amount_minor = amount_minor + 1 WHERE id = $1`, obligationID)
	// B cannot delete A's obligation event (no delete privilege policy and the
	// append-only trigger refuses it).
	mustDeny(w.beta.tenantID, "B cannot delete obligation event",
		`DELETE FROM core.obligation_events WHERE obligation_id = $1`, obligationID)
	// B cannot insert an assignment for A's private delivery without a grant.
	mustDeny(w.beta.tenantID, "B cannot insert assignment without grant",
		`INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by)
		 VALUES ($1, $2, $3, $4)`,
		w.beta.tenantID, dPrivateID, vB["id"].(string), acceptedActorID(t, w, w.beta.tenantID, "dispatcher@beta.test"))
	// A cannot forge an offer from B's tenant.
	mustDeny(w.alpha.tenantID, "A cannot insert offer as B",
		`INSERT INTO core.offers
		    (delivery_id, from_tenant_id, to_tenant_id, price_minor, currency,
		     term_days, expires_at, created_by)
		 VALUES ($1, $2, $3, 1000, 'NGN', 1, now() + interval '1 hour', $4)`,
		dPrivateID, w.beta.tenantID, w.alpha.tenantID, w.dispatcherID)

	// Confirm the accepted-offer count survived all the denied statements.
	if n := countAs(w.gamma.tenantID, `SELECT count(*) FROM core.obligations`); n != 0 {
		t.Errorf("RLS C obligations after negatives = %d", n)
	}
}
