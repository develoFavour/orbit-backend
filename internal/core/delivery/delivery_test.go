package delivery_test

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
	deliveryTestDB   = "orbit_delivery_test"
)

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
func integrationServer(t *testing.T) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("ORBIT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORBIT_TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	adminDSN := swapDatabase(t, dsn, "postgres")
	testDSN := swapDatabase(t, dsn, deliveryTestDB)

	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+deliveryTestDB+` WITH (FORCE)`); err != nil {
		admin.Close()
		t.Fatalf("drop old test database: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+deliveryTestDB); err != nil {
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
			_, _ = cleanupAdmin.Exec(dropCtx, `DROP DATABASE IF EXISTS `+deliveryTestDB+` WITH (FORCE)`)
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
	handler := core.NewServer(testLogger(), pool, core.BuildInfo{Version: "test"},
		core.WithIdentity(identitySvc),
		core.WithFleet(fleetSvc),
		core.WithDeliveries(deliverySvc)).Handler()
	return handler, pool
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

type testWorld struct {
	h               http.Handler
	pool            *pgxpool.Pool
	platformToken   string
	alpha           onboarded
	beta            onboarded
	dispatcherID    string
	dispatcherToken string
	readOnlyToken   string
	betaDispatcher  string
}

func newWorld(t *testing.T) *testWorld {
	t.Helper()
	h, pool := integrationServer(t)
	pt := platformLogin(t, h)
	alpha := onboardTenant(t, h, pt, "alpha")
	beta := onboardTenant(t, h, pt, "beta")
	dispatcherID := createUser(t, h, alpha.adminToken, "dispatcher@alpha.test", "dispatcher")
	createUser(t, h, alpha.adminToken, "read_only@alpha.test", "read_only")
	createUser(t, h, beta.adminToken, "dispatcher@beta.test", "dispatcher")
	return &testWorld{
		h:               h,
		pool:            pool,
		platformToken:   pt,
		alpha:           alpha,
		beta:            beta,
		dispatcherID:    dispatcherID,
		dispatcherToken: loginUser(t, h, "alpha", "dispatcher@alpha.test"),
		readOnlyToken:   loginUser(t, h, "alpha", "read_only@alpha.test"),
		betaDispatcher:  loginUser(t, h, "beta", "dispatcher@beta.test"),
	}
}

func TestDeliveryLifecycleAssignmentsAndIsolation(t *testing.T) {
	w := newWorld(t)
	h, pool := w.h, w.pool
	ctx := context.Background()
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)

	// Unauthenticated and wrong-kind callers are refused before any body logic.
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries", "", nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries", w.platformToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")

	// Role boundaries for creation, checked before body/header validation.
	for _, token := range []string{w.alpha.adminToken, w.readOnlyToken} {
		wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", token, map[string]any{
			"pickup_address": "",
		}, map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}),
			http.StatusForbidden, "FORBIDDEN")
	}

	// Validation errors happen before any row or idempotency key is written.
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, map[string]any{
		"pickup_address": "  ",
	}, nil), http.StatusBadRequest, "INVALID_PICKUP_ADDRESS")
	bad := deliveryPayload(base)
	bad["dropoff_address"] = ""
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_DROPOFF_ADDRESS")
	bad = deliveryPayload(base)
	bad["window_start"] = "tomorrow"
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_WINDOW_START")
	bad = deliveryPayload(base)
	bad["window_end"] = "not-a-time"
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_WINDOW_END")
	bad = deliveryPayload(base)
	bad["window_end"] = base.Format(time.RFC3339)
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_WINDOW_RANGE")
	bad = deliveryPayload(base)
	bad["consignee_name"] = " "
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_CONSIGNEE_NAME")
	bad = deliveryPayload(base)
	bad["consignee_phone"] = " "
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_CONSIGNEE_PHONE")
	bad = deliveryPayload(base)
	delete(bad, "declared_value_minor")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_DECLARED_VALUE")
	bad = deliveryPayload(base)
	bad["declared_value_minor"] = -1
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_DECLARED_VALUE")
	bad = deliveryPayload(base)
	bad["currency"] = "usd"
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "CURRENCY_MISMATCH")
	bad = deliveryPayload(base)
	bad["currency"] = "U$D"
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, nil),
		http.StatusBadRequest, "INVALID_CURRENCY")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, map[string]any{
		"pickup_address": "x", "unknown": true,
	}, nil), http.StatusBadRequest, "INVALID_JSON")

	// Create returns an OPEN delivery in the tenant's currency.
	d1 := createDelivery(t, h, w.dispatcherToken, base)
	d1ID := d1["id"].(string)
	if d1["status"] != "OPEN" || d1["effective_status"] != "OPEN" || d1["currency"] != "NGN" {
		t.Errorf("created delivery = %v", d1)
	}
	if d1["declared_value_minor"].(float64) != 2500000 || d1["current_assignment"] != nil {
		t.Errorf("created delivery fields = %v", d1)
	}
	if _, present := d1["assignments"]; present {
		t.Errorf("created delivery unexpectedly carries assignments: %v", d1)
	}
	d2 := createDelivery(t, h, w.dispatcherToken, base.Add(24*time.Hour))
	d3 := createDelivery(t, h, w.dispatcherToken, base.Add(48*time.Hour))
	d2ID, d3ID := d2["id"].(string), d3["id"].(string)

	// List, filters, cursor and role access.
	all := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries", w.readOnlyToken, nil, nil),
		http.StatusOK)
	if len(all["deliveries"].([]any)) != 3 {
		t.Fatalf("alpha delivery count = %d, want 3", len(all["deliveries"].([]any)))
	}
	openOnly := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries?status=OPEN", w.alpha.adminToken, nil, nil),
		http.StatusOK)["deliveries"].([]any)
	if len(openOnly) != 3 {
		t.Errorf("OPEN filter count = %d, want 3", len(openOnly))
	}
	noneAssigned := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries?status=ASSIGNED", w.dispatcherToken, nil, nil),
		http.StatusOK)["deliveries"].([]any)
	if len(noneAssigned) != 0 {
		t.Errorf("ASSIGNED filter count = %d, want 0", len(noneAssigned))
	}
	windowQ := "/v1/deliveries?window_from=" + url.QueryEscape(base.Add(23*time.Hour).Format(time.RFC3339)) +
		"&window_to=" + url.QueryEscape(base.Add(27*time.Hour).Format(time.RFC3339))
	windowed := mustStatus(t, call(t, h, http.MethodGet, windowQ, w.dispatcherToken, nil, nil),
		http.StatusOK)["deliveries"].([]any)
	if len(windowed) != 1 || windowed[0].(map[string]any)["id"] != d2ID {
		t.Errorf("window filter = %v, want only d2", windowed)
	}
	var paged []string
	next := ""
	for page := 0; page < 4; page++ {
		path := "/v1/deliveries?limit=2"
		if next != "" {
			path += "&cursor=" + url.QueryEscape(next)
		}
		body := mustStatus(t, call(t, h, http.MethodGet, path, w.dispatcherToken, nil, nil), http.StatusOK)
		for _, item := range body["deliveries"].([]any) {
			paged = append(paged, item.(map[string]any)["id"].(string))
		}
		if body["next_cursor"] == nil {
			next = ""
			break
		}
		next = body["next_cursor"].(string)
	}
	if len(paged) != 3 || paged[0] == paged[1] || paged[1] == paged[2] || paged[0] == paged[2] {
		t.Errorf("cursor pagination ids = %v, want 3 distinct deliveries", paged)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?status=BOGUS", w.dispatcherToken, nil, nil),
		http.StatusBadRequest, "INVALID_STATUS")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?window_from=nope", w.dispatcherToken, nil, nil),
		http.StatusBadRequest, "INVALID_WINDOW_FROM")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?window_to=nope", w.dispatcherToken, nil, nil),
		http.StatusBadRequest, "INVALID_WINDOW_TO")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?window_from="+
		url.QueryEscape(base.Format(time.RFC3339))+"&window_to="+url.QueryEscape(base.Format(time.RFC3339)),
		w.dispatcherToken, nil, nil), http.StatusBadRequest, "INVALID_WINDOW_RANGE")
	for _, lim := range []string{"0", "101", "abc"} {
		wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?limit="+lim, w.dispatcherToken, nil, nil),
			http.StatusBadRequest, "INVALID_LIMIT")
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries?cursor=garbage", w.dispatcherToken, nil, nil),
		http.StatusBadRequest, "INVALID_CURSOR")

	// Get and timeline: created event with actor and correlation id.
	got := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.readOnlyToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if got["id"] != d1ID || got["status"] != "OPEN" || got["current_assignment"] != nil {
		t.Errorf("get delivery = %v", got)
	}
	timeline := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID+"/timeline", w.readOnlyToken, nil, nil),
		http.StatusOK)["events"].([]any)
	if len(timeline) != 1 {
		t.Fatalf("timeline after create has %d events, want 1", len(timeline))
	}
	ev := timeline[0].(map[string]any)
	if ev["action"] != "delivery.created" || ev["subject_type"] != "delivery" ||
		ev["subject_id"] != d1ID || ev["actor_type"] != "user" || ev["actor_id"] != w.dispatcherID ||
		ev["before"] != nil || ev["correlation_id"] == "" {
		t.Errorf("created timeline event = %v", ev)
	}
	if after, ok := ev["after"].(map[string]any); !ok || after["status"] != "OPEN" {
		t.Errorf("created timeline after = %v", ev["after"])
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/not-a-uuid", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/00000000-0000-0000-0000-000000000000",
		w.dispatcherToken, nil, nil), http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/not-a-uuid/timeline", w.dispatcherToken, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/00000000-0000-0000-0000-000000000000/timeline",
		w.dispatcherToken, nil, nil), http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Another tenant sees none of alpha's deliveries or timeline.
	betaList := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries", w.beta.adminToken, nil, nil),
		http.StatusOK)["deliveries"].([]any)
	if len(betaList) != 0 {
		t.Errorf("beta sees alpha deliveries: %v", betaList)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.beta.adminToken, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID+"/timeline", w.beta.adminToken, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// Vehicles; v3 is kept out of service to test the availability guard.
	v1 := createVehicle(t, h, w.alpha.adminToken, "ALPHA-V1")
	v2 := createVehicle(t, h, w.alpha.adminToken, "ALPHA-V2")
	v3 := createVehicle(t, h, w.alpha.adminToken, "ALPHA-V3")
	v1ID, v2ID, v3ID := v1["id"].(string), v2["id"].(string), v3["id"].(string)
	rec := call(t, h, http.MethodPatch, "/v1/vehicles/"+v3ID, w.alpha.adminToken,
		map[string]any{"op_status": "maintenance"}, nil)
	updatedV3 := mustStatus(t, rec, http.StatusOK)["vehicle"].(map[string]any)
	if updatedV3["op_status"] != "maintenance" || updatedV3["assigned"] != false ||
		updatedV3["effective_status"] != "maintenance" {
		t.Errorf("updated v3 = %v", updatedV3)
	}
	betaVehicle := createVehicle(t, h, w.beta.adminToken, "BETA-V1")
	betaVehicleID := betaVehicle["id"].(string)

	assignPath := "/v1/deliveries/" + d1ID + "/assignments"

	// Role boundaries for assignment are checked before body parsing.
	for _, token := range []string{w.alpha.adminToken, w.readOnlyToken} {
		wantErr(t, call(t, h, http.MethodPost, assignPath, token, map[string]any{
			"vehicle_id": "not-a-uuid",
		}, map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}),
			http.StatusForbidden, "FORBIDDEN")
	}
	// Assignment validation and not-found cases.
	wantErr(t, call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": "  "}, nil), http.StatusBadRequest, "VALIDATION")
	wantErr(t, call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": "not-a-uuid"}, nil), http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": "00000000-0000-0000-0000-000000000000"}, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/00000000-0000-0000-0000-000000000000/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": v1ID}, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/not-a-uuid/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": v1ID}, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": v3ID}, nil), http.StatusConflict, "VEHICLE_NOT_AVAILABLE")

	// Assign v1 to d1: the vehicle's assigned state becomes derived true.
	rec = call(t, h, http.MethodPost, assignPath, w.dispatcherToken, map[string]any{"vehicle_id": v1ID}, nil)
	a1 := mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)
	a1ID := a1["id"].(string)
	if a1["delivery_id"] != d1ID || a1["vehicle_id"] != v1ID || a1["assigned_by"] != w.dispatcherID {
		t.Errorf("a1 = %v", a1)
	}
	if _, present := a1["released_at"]; present {
		t.Errorf("open assignment carries released_at: %v", a1)
	}
	got = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if got["status"] != "ASSIGNED" || got["effective_status"] != "ASSIGNED" {
		t.Errorf("assigned delivery = %v", got)
	}
	cur, _ := got["current_assignment"].(map[string]any)
	if cur == nil || cur["id"] != a1ID || cur["vehicle_id"] != v1ID {
		t.Errorf("current assignment = %v", got["current_assignment"])
	}
	history := got["assignments"].([]any)
	if len(history) != 1 || history[0].(map[string]any)["id"] != a1ID {
		t.Errorf("delivery assignment history = %v", history)
	}
	listed := mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries?status=ASSIGNED", w.dispatcherToken, nil, nil),
		http.StatusOK)["deliveries"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["id"] != d1ID {
		t.Errorf("ASSIGNED filter after assign = %v", listed)
	}
	listedDelivery := listed[0].(map[string]any)
	if listedDelivery["current_assignment"].(map[string]any)["id"] != a1ID {
		t.Errorf("list current assignment = %v", listedDelivery["current_assignment"])
	}
	gotV1 := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+v1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if gotV1["op_status"] != "available" || gotV1["assigned"] != true || gotV1["effective_status"] != "assigned" {
		t.Errorf("assigned vehicle = %v", gotV1)
	}
	vehicles := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles", w.readOnlyToken, nil, nil),
		http.StatusOK)["vehicles"].([]any)
	for _, item := range vehicles {
		v := item.(map[string]any)
		wantAssigned := v["id"] == v1ID
		if v["assigned"] != wantAssigned {
			t.Errorf("vehicle %v assigned=%v, want %v", v["id"], v["assigned"], wantAssigned)
		}
	}

	// An assigned vehicle keeps its derived "assigned" state even while the
	// admin sets another operator state, and returns to it on release.
	rec = call(t, h, http.MethodPatch, "/v1/vehicles/"+v1ID, w.alpha.adminToken,
		map[string]any{"op_status": "maintenance"}, nil)
	patched := mustStatus(t, rec, http.StatusOK)["vehicle"].(map[string]any)
	if patched["op_status"] != "maintenance" || patched["assigned"] != true ||
		patched["effective_status"] != "assigned" {
		t.Errorf("patched assigned vehicle = %v", patched)
	}
	mustStatus(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+v1ID, w.alpha.adminToken,
		map[string]any{"op_status": "available"}, nil), http.StatusOK)

	// Exclusivity: v1 cannot be assigned to d2 or assigned twice to d1.
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+d2ID+"/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": v1ID}, nil),
		http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED")
	wantErr(t, call(t, h, http.MethodPost, assignPath,
		w.dispatcherToken, map[string]any{"vehicle_id": v1ID}, nil),
		http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED")

	// Cross-tenant assignment and release attempts do not reveal anything.
	betaDelivery := createDelivery(t, h, w.betaDispatcher, base.Add(96*time.Hour))
	betaDeliveryID := betaDelivery["id"].(string)
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+betaDeliveryID+"/assignments",
		w.betaDispatcher, map[string]any{"vehicle_id": v1ID}, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, assignPath,
		w.betaDispatcher, map[string]any{"vehicle_id": betaVehicleID}, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+betaDeliveryID+"/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": betaVehicleID}, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	// A failed reassignment rolls back the release of the existing assignment.
	rec = call(t, h, http.MethodPost, "/v1/deliveries/"+d2ID+"/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil)
	blocking := mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)
	blockingID := blocking["id"].(string)
	wantErr(t, call(t, h, http.MethodPost, assignPath,
		w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil),
		http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED")
	got = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	cur = got["current_assignment"].(map[string]any)
	if cur["id"] != a1ID || cur["vehicle_id"] != v1ID {
		t.Errorf("failed reassignment changed d1's assignment: %v", got["current_assignment"])
	}
	if len(got["assignments"].([]any)) != 1 {
		t.Errorf("failed reassignment wrote history: %v", got["assignments"])
	}
	mustStatus(t, call(t, h, http.MethodDelete, "/v1/deliveries/"+d2ID+"/assignments/"+blockingID,
		w.dispatcherToken, nil, nil), http.StatusOK)

	// Reassignment: v1 is released and v2 becomes current in one transaction,
	// with both rows preserved in history.
	rec = call(t, h, http.MethodPost, assignPath, w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil)
	a2 := mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)
	a2ID := a2["id"].(string)
	if a2ID == a1ID || a2["vehicle_id"] != v2ID {
		t.Errorf("reassignment a2 = %v", a2)
	}
	got = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	cur = got["current_assignment"].(map[string]any)
	if cur["id"] != a2ID || cur["vehicle_id"] != v2ID || got["status"] != "ASSIGNED" {
		t.Errorf("reassigned delivery = %v", got)
	}
	history = got["assignments"].([]any)
	if len(history) != 2 {
		t.Fatalf("assignment history length = %d, want 2", len(history))
	}
	if history[0].(map[string]any)["id"] != a1ID || history[0].(map[string]any)["vehicle_id"] != v1ID ||
		history[0].(map[string]any)["released_at"] == nil {
		t.Errorf("released history row = %v", history[0])
	}
	if history[1].(map[string]any)["id"] != a2ID || history[1].(map[string]any)["released_at"] != nil {
		t.Errorf("open history row = %v", history[1])
	}
	gotV1 = mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+v1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if gotV1["assigned"] != false || gotV1["effective_status"] != "available" {
		t.Errorf("released vehicle v1 = %v", gotV1)
	}
	gotV2 := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+v2ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if gotV2["assigned"] != true || gotV2["effective_status"] != "assigned" {
		t.Errorf("reassigned vehicle v2 = %v", gotV2)
	}

	// Releasing an assignment: guards, role boundaries and the OPEN transition.
	for _, token := range []string{w.alpha.adminToken, w.readOnlyToken} {
		wantErr(t, call(t, h, http.MethodDelete, assignPath+"/"+a2ID, token, nil, nil),
			http.StatusForbidden, "FORBIDDEN")
	}
	wantErr(t, call(t, h, http.MethodDelete, assignPath+"/"+a1ID, w.dispatcherToken, nil, nil),
		http.StatusConflict, "ASSIGNMENT_NOT_OPEN")
	wantErr(t, call(t, h, http.MethodDelete, assignPath+"/00000000-0000-0000-0000-000000000000",
		w.dispatcherToken, nil, nil), http.StatusNotFound, "ASSIGNMENT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodDelete, assignPath+"/not-a-uuid",
		w.dispatcherToken, nil, nil), http.StatusNotFound, "ASSIGNMENT_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodDelete, "/v1/deliveries/00000000-0000-0000-0000-000000000000/assignments/"+a2ID,
		w.dispatcherToken, nil, nil), http.StatusNotFound, "DELIVERY_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodDelete, assignPath+"/"+a2ID, w.betaDispatcher, nil, nil),
		http.StatusNotFound, "DELIVERY_NOT_FOUND")

	rec = call(t, h, http.MethodDelete, assignPath+"/"+a2ID, w.dispatcherToken, nil, nil)
	released := mustStatus(t, rec, http.StatusOK)["assignment"].(map[string]any)
	if released["id"] != a2ID || released["released_at"] == nil {
		t.Errorf("released assignment = %v", released)
	}
	got = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["delivery"].(map[string]any)
	if got["status"] != "OPEN" || got["effective_status"] != "OPEN" || got["current_assignment"] != nil {
		t.Errorf("released delivery = %v", got)
	}
	if len(got["assignments"].([]any)) != 2 {
		t.Errorf("release removed history: %v", got["assignments"])
	}
	gotV2 = mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+v2ID, w.dispatcherToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if gotV2["assigned"] != false || gotV2["effective_status"] != "available" {
		t.Errorf("vehicle v2 after release = %v", gotV2)
	}
	wantErr(t, call(t, h, http.MethodDelete, assignPath+"/"+a2ID, w.dispatcherToken, nil, nil),
		http.StatusConflict, "ASSIGNMENT_NOT_OPEN")

	// Timeline carries every transition in order with before/after facts.
	timeline = mustStatus(t, call(t, h, http.MethodGet, "/v1/deliveries/"+d1ID+"/timeline", w.dispatcherToken, nil, nil),
		http.StatusOK)["events"].([]any)
	wantActions := []string{"delivery.created", "delivery.assigned", "delivery.reassigned", "delivery.released"}
	if len(timeline) != len(wantActions) {
		t.Fatalf("timeline length = %d, want %d: %v", len(timeline), len(wantActions), timeline)
	}
	for i, wantAction := range wantActions {
		event := timeline[i].(map[string]any)
		if event["action"] != wantAction {
			t.Errorf("timeline[%d] action = %v, want %s", i, event["action"], wantAction)
		}
	}
	reassigned := timeline[2].(map[string]any)
	before := reassigned["before"].(map[string]any)
	after := reassigned["after"].(map[string]any)
	if before["vehicle_id"] != v1ID || before["assignment_id"] != a1ID || after["vehicle_id"] != v2ID {
		t.Errorf("reassigned event before=%v after=%v", before, after)
	}
	releasedEvent := timeline[3].(map[string]any)
	if releasedEvent["before"].(map[string]any)["status"] != "ASSIGNED" ||
		releasedEvent["after"].(map[string]any)["status"] != "OPEN" {
		t.Errorf("released event = %v", releasedEvent)
	}

	// A released vehicle can be assigned again; history keeps growing.
	rec = call(t, h, http.MethodPost, assignPath, w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil)
	a3 := mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)
	if a3["id"] == a2ID {
		t.Error("new assignment reused a released assignment id")
	}

	// A delivery that is no longer OPEN/ASSIGNED cannot receive an assignment.
	if _, err := pool.Exec(ctx, `UPDATE core.deliveries SET status = 'CANCELLED', cancelled_at = now() WHERE id = $1`, d2ID); err != nil {
		t.Fatalf("seed cancelled delivery: %v", err)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+d2ID+"/assignments",
		w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil),
		http.StatusConflict, "DELIVERY_CANCELLED")
	for _, status := range []string{"DELIVERED", "COMPLETED"} {
		if _, err := pool.Exec(ctx, `UPDATE core.deliveries SET status = $2 WHERE id = $1`, d2ID, status); err != nil {
			t.Fatalf("seed %s delivery: %v", status, err)
		}
		wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries/"+d2ID+"/assignments",
			w.dispatcherToken, map[string]any{"vehicle_id": v2ID}, nil),
			http.StatusConflict, "DELIVERY_NOT_ASSIGNABLE")
	}
	_ = d3ID
}

func TestDeliveryAndAssignmentIdempotency(t *testing.T) {
	w := newWorld(t)
	h, pool := w.h, w.pool
	ctx := context.Background()
	base := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Second)
	v1 := createVehicle(t, h, w.alpha.adminToken, "IDEM-V1")
	v1ID := v1["id"].(string)
	v2 := createVehicle(t, h, w.alpha.adminToken, "IDEM-V2")
	v2ID := v2["id"].(string)
	v3 := createVehicle(t, h, w.alpha.adminToken, "IDEM-V3")
	v3ID := v3["id"].(string)
	mustStatus(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+v3ID, w.alpha.adminToken,
		map[string]any{"op_status": "offline"}, nil), http.StatusOK)

	// Delivery creation replays and conflicts on the same key.
	deliveryKey := map[string]string{"Idempotency-Key": "create-delivery-1"}
	payload := deliveryPayload(base)
	first := call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, payload, deliveryKey)
	d1 := mustStatus(t, first, http.StatusCreated)["delivery"].(map[string]any)
	second := call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, payload, deliveryKey)
	mustStatus(t, second, http.StatusCreated)
	if !sameJSON(first.Body.Bytes(), second.Body.Bytes()) {
		t.Errorf("delivery replay body differs:\nfirst:  %s\nsecond: %s", first.Body.Bytes(), second.Body.Bytes())
	}
	var deliveryCount, deliveryAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.deliveries WHERE tenant_id = $1`, w.alpha.tenantID).Scan(&deliveryCount); err != nil {
		t.Fatalf("count deliveries: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.audit_events WHERE tenant_id = $1 AND action = 'delivery.created'`, w.alpha.tenantID).Scan(&deliveryAudit); err != nil {
		t.Fatalf("count delivery audit: %v", err)
	}
	if deliveryCount != 1 || deliveryAudit != 1 {
		t.Errorf("after delivery replay: rows=%d audit=%d, want 1 and 1", deliveryCount, deliveryAudit)
	}
	different := deliveryPayload(base.Add(24 * time.Hour))
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, different, deliveryKey),
		http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.deliveries WHERE tenant_id = $1`, w.alpha.tenantID).Scan(&deliveryCount); err != nil {
		t.Fatalf("count deliveries after conflict: %v", err)
	}
	if deliveryCount != 1 {
		t.Errorf("key conflict created a delivery: count=%d", deliveryCount)
	}

	// Validation failure does not claim the key, so a corrected retry works.
	retryKey := map[string]string{"Idempotency-Key": "retry-delivery"}
	bad := deliveryPayload(base)
	bad["pickup_address"] = " "
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, bad, retryKey),
		http.StatusBadRequest, "INVALID_PICKUP_ADDRESS")
	d2Rec := call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, different, retryKey)
	d2 := mustStatus(t, d2Rec, http.StatusCreated)["delivery"].(map[string]any)
	replay := call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, different, retryKey)
	mustStatus(t, replay, http.StatusCreated)
	if !sameJSON(d2Rec.Body.Bytes(), replay.Body.Bytes()) {
		t.Error("retry-after-validation did not replay identically")
	}

	// Keys are per tenant: beta can use the same key for its own delivery.
	betaDelivery := call(t, h, http.MethodPost, "/v1/deliveries", w.betaDispatcher, deliveryPayload(base), deliveryKey)
	mustStatus(t, betaDelivery, http.StatusCreated)

	// Assignment replays, conflicts, and a failed attempt leaves the key free.
	assignPath := "/v1/deliveries/" + d1["id"].(string) + "/assignments"
	assignKey := map[string]string{"Idempotency-Key": "assign-1"}
	a1Rec := call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": v1ID}, assignKey)
	a1 := mustStatus(t, a1Rec, http.StatusCreated)["assignment"].(map[string]any)
	a1Replay := call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": v1ID}, assignKey)
	mustStatus(t, a1Replay, http.StatusCreated)
	if !sameJSON(a1Rec.Body.Bytes(), a1Replay.Body.Bytes()) {
		t.Errorf("assignment replay body differs:\nfirst:  %s\nreplay: %s", a1Rec.Body.Bytes(), a1Replay.Body.Bytes())
	}
	var assignCount, assignAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.assignments WHERE tenant_id = $1`, w.alpha.tenantID).Scan(&assignCount); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.audit_events WHERE tenant_id = $1 AND action = 'delivery.assigned'`, w.alpha.tenantID).Scan(&assignAudit); err != nil {
		t.Fatalf("count assigned audit: %v", err)
	}
	if assignCount != 1 || assignAudit != 1 {
		t.Errorf("after assignment replay: rows=%d audit=%d, want 1 and 1", assignCount, assignAudit)
	}
	// Same key on a different request (different vehicle) is a conflict.
	wantErr(t, call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": v2ID}, assignKey), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	// Release it without a key, then replay the original assignment request:
	// the stored response is returned and no new assignment row is written.
	mustStatus(t, call(t, h, http.MethodDelete, assignPath+"/"+a1["id"].(string), w.dispatcherToken, nil, nil),
		http.StatusOK)
	oldReplay := call(t, h, http.MethodPost, assignPath, w.dispatcherToken,
		map[string]any{"vehicle_id": v1ID}, assignKey)
	mustStatus(t, oldReplay, http.StatusCreated)
	if !sameJSON(a1Rec.Body.Bytes(), oldReplay.Body.Bytes()) {
		t.Error("replaying a keyed assignment after release did not return the stored response")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.assignments WHERE tenant_id = $1`, w.alpha.tenantID).Scan(&assignCount); err != nil {
		t.Fatalf("count assignments after replay: %v", err)
	}
	if assignCount != 1 {
		t.Errorf("replaying a keyed assignment reapplied the effect: rows=%d, want 1", assignCount)
	}

	// A failed assignment (conflict after Begin) rolls back the key claim, so
	// the same key can be retried once the cause is fixed.
	retryAssignKey := map[string]string{"Idempotency-Key": "assign-retry"}
	assignPath2 := "/v1/deliveries/" + d2["id"].(string) + "/assignments"
	wantErr(t, call(t, h, http.MethodPost, assignPath2, w.dispatcherToken,
		map[string]any{"vehicle_id": v3ID}, retryAssignKey),
		http.StatusConflict, "VEHICLE_NOT_AVAILABLE")
	mustStatus(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+v3ID, w.alpha.adminToken,
		map[string]any{"op_status": "available"}, nil), http.StatusOK)
	aRetry := call(t, h, http.MethodPost, assignPath2, w.dispatcherToken,
		map[string]any{"vehicle_id": v3ID}, retryAssignKey)
	mustStatus(t, aRetry, http.StatusCreated)

	// Release replays its stored 200 instead of turning the retry into a 409.
	releasePath := assignPath2 + "/" + assignmentIDFrom(t, aRetry)
	releaseKey := map[string]string{"Idempotency-Key": "release-1"}
	r1 := call(t, h, http.MethodDelete, releasePath, w.dispatcherToken, nil, releaseKey)
	mustStatus(t, r1, http.StatusOK)
	r2 := call(t, h, http.MethodDelete, releasePath, w.dispatcherToken, nil, releaseKey)
	mustStatus(t, r2, http.StatusOK)
	if !sameJSON(r1.Body.Bytes(), r2.Body.Bytes()) {
		t.Errorf("release replay differs:\nfirst:  %s\nreplay: %s", r1.Body.Bytes(), r2.Body.Bytes())
	}
	var releaseAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.audit_events WHERE tenant_id = $1 AND action = 'delivery.released'`, w.alpha.tenantID).Scan(&releaseAudit); err != nil {
		t.Fatalf("count released audit: %v", err)
	}
	// One release audit row comes from the unkeyed release above and one from
	// the keyed release; the keyed replay added none.
	if releaseAudit != 2 {
		t.Errorf("release audit count = %d, want 2", releaseAudit)
	}
	// Without the key, releasing again is a real conflict.
	wantErr(t, call(t, h, http.MethodDelete, releasePath, w.dispatcherToken, nil, nil),
		http.StatusConflict, "ASSIGNMENT_NOT_OPEN")

	longKey := map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}
	wantErr(t, call(t, h, http.MethodPost, "/v1/deliveries", w.dispatcherToken, deliveryPayload(base), longKey),
		http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY")
}

func assignmentIDFrom(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	return mustStatus(t, rec, http.StatusCreated)["assignment"].(map[string]any)["id"].(string)
}

func TestConcurrentAssignmentHasExactlyOneWinner(t *testing.T) {
	w := newWorld(t)
	h, pool := w.h, w.pool
	ctx := context.Background()
	vehicle := createVehicle(t, h, w.alpha.adminToken, "RACE-V1")
	vehicleID := vehicle["id"].(string)

	// Seed 100 OPEN deliveries directly so the test measures the race itself.
	start := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	rows, err := pool.Query(ctx, `
		INSERT INTO core.deliveries
		    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
		     consignee_name, consignee_phone, declared_value_minor, currency)
		SELECT $1, 'Pickup ' || g, 'Dropoff ' || g, $2, $3,
		       'Consignee ' || g, '08000000000', 1000, 'NGN'
		  FROM generate_series(1, 100) AS g
		RETURNING id::text`, w.alpha.tenantID, start, start.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("seed deliveries: %v", err)
	}
	var deliveryIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			t.Fatalf("scan seeded delivery: %v", err)
		}
		deliveryIDs = append(deliveryIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("seeded deliveries: %v", err)
	}
	if len(deliveryIDs) != 100 {
		t.Fatalf("seeded %d deliveries, want 100", len(deliveryIDs))
	}

	type result struct {
		status int
		code   string
	}
	results := make(chan result, len(deliveryIDs))
	startGate := make(chan struct{})
	var wg sync.WaitGroup
	body, _ := json.Marshal(map[string]any{"vehicle_id": vehicleID})
	payload := append(body, '\n')
	for _, id := range deliveryIDs {
		wg.Add(1)
		go func(deliveryID string) {
			defer wg.Done()
			<-startGate
			req := httptest.NewRequest(http.MethodPost, "/v1/deliveries/"+deliveryID+"/assignments", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+w.dispatcherToken)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			code := ""
			if rec.Code != http.StatusCreated {
				var envelope struct {
					Error struct {
						Code string `json:"code"`
					} `json:"error"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &envelope)
				code = envelope.Error.Code
			}
			results <- result{status: rec.Code, code: code}
		}(id)
	}
	close(startGate)
	wg.Wait()
	close(results)

	created, conflicts, other := 0, 0, 0
	for r := range results {
		switch {
		case r.status == http.StatusCreated:
			created++
		case r.status == http.StatusConflict && r.code == "VEHICLE_ALREADY_ASSIGNED":
			conflicts++
		default:
			other++
			t.Errorf("unexpected concurrent result: status=%d code=%q", r.status, r.code)
		}
	}
	if created != 1 || conflicts != 99 || other != 0 {
		t.Fatalf("concurrent assignment results: created=%d conflicts=%d other=%d, want 1/99/0",
			created, conflicts, other)
	}

	var openAssignments, totalAssignments, assignedDeliveries, openDeliveries, assignedAudit int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE released_at IS NULL), count(*)
		  FROM core.assignments WHERE tenant_id = $1`, w.alpha.tenantID,
	).Scan(&openAssignments, &totalAssignments); err != nil {
		t.Fatalf("count assignments: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE status = 'ASSIGNED'), count(*) FILTER (WHERE status = 'OPEN')
		  FROM core.deliveries WHERE tenant_id = $1`, w.alpha.tenantID,
	).Scan(&assignedDeliveries, &openDeliveries); err != nil {
		t.Fatalf("count delivery statuses: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'delivery.assigned'`, w.alpha.tenantID,
	).Scan(&assignedAudit); err != nil {
		t.Fatalf("count assigned audit: %v", err)
	}
	if openAssignments != 1 || totalAssignments != 1 || assignedDeliveries != 1 ||
		openDeliveries != 99 || assignedAudit != 1 {
		t.Errorf("post-race state: open=%d total=%d assignedDeliveries=%d openDeliveries=%d audit=%d",
			openAssignments, totalAssignments, assignedDeliveries, openDeliveries, assignedAudit)
	}
	gotVehicle := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+vehicleID, w.readOnlyToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if gotVehicle["assigned"] != true || gotVehicle["effective_status"] != "assigned" {
		t.Errorf("vehicle after race = %v", gotVehicle)
	}
}

func TestDeliveryRowLevelSecurityIsolation(t *testing.T) {
	_, pool := integrationServer(t)
	ctx := context.Background()
	platform := auth.Principal{Kind: auth.KindPlatform, UserID: "00000000-0000-0000-0000-000000000001"}
	svc := identity.NewService(pool, &auth.Service{Pool: pool})

	mkTenant := func(slug string) identity.OnboardResult {
		res, err := svc.OnboardTenant(ctx, platform, identity.OnboardInput{
			Slug: slug, Name: "RLS " + slug, Country: "NG", Currency: "NGN",
			AdminEmail: "admin@" + slug + ".test",
		})
		if err != nil {
			t.Fatalf("onboard %s: %v", slug, err)
		}
		return res
	}
	alpha := mkTenant("alpha")
	beta := mkTenant("beta")

	var alphaUser, betaUser string
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.users WHERE tenant_id = $1 LIMIT 1`,
		alpha.Tenant.ID).Scan(&alphaUser); err != nil {
		t.Fatalf("read alpha user: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT id::text FROM core.users WHERE tenant_id = $1 LIMIT 1`,
		beta.Tenant.ID).Scan(&betaUser); err != nil {
		t.Fatalf("read beta user: %v", err)
	}

	// Seed one delivery, vehicle and assignment per tenant. Alpha's assignment
	// stays open; beta's is released so it tests history visibility too.
	var alphaDelivery, alphaVehicle, alphaAssignment string
	var betaDelivery, betaVehicle, betaAssignment string
	seed := func(tenantID, userID, pickup, plate, status string) (deliveryID, vehicleID, assignmentID string) {
		if err := pool.QueryRow(ctx, `
			INSERT INTO core.deliveries
			    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
			     consignee_name, consignee_phone, declared_value_minor, currency, status)
			VALUES ($1, $2, 'Dropoff', now() + interval '1 day', now() + interval '1 day 2 hours',
			        'Consignee', '0800', 1000, 'NGN', $3) RETURNING id::text`,
			tenantID, pickup, status).Scan(&deliveryID); err != nil {
			t.Fatalf("insert delivery: %v", err)
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
			VALUES ($1, $2, 'truck', 1000) RETURNING id::text`,
			tenantID, plate).Scan(&vehicleID); err != nil {
			t.Fatalf("insert vehicle: %v", err)
		}
		var released any
		if status == "OPEN" {
			released = time.Now().UTC()
		}
		if err := pool.QueryRow(ctx, `
			INSERT INTO core.assignments
			    (tenant_id, delivery_id, vehicle_id, assigned_by, assigned_at, released_at)
			VALUES ($1, $2, $3, $4, now() - interval '1 hour', $5) RETURNING id::text`,
			tenantID, deliveryID, vehicleID, userID, released).Scan(&assignmentID); err != nil {
			t.Fatalf("insert assignment: %v", err)
		}
		return deliveryID, vehicleID, assignmentID
	}
	alphaDelivery, alphaVehicle, alphaAssignment = seed(alpha.Tenant.ID, alphaUser, "Alpha pickup", "ALPHA-1", "ASSIGNED")
	betaDelivery, betaVehicle, betaAssignment = seed(beta.Tenant.ID, betaUser, "Beta pickup", "BETA-1", "OPEN")

	// Composite FK + partial unique indexes enforce the invariants even for a
	// superuser that bypasses RLS.
	_, err := pool.Exec(ctx, `
		INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by)
		VALUES ($1, $2, $3, $4)`, alpha.Tenant.ID, betaDelivery, betaVehicle, alphaUser)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Errorf("cross-tenant vehicle assignment error = %v, want foreign key violation 23503", err)
	}
	var alphaOtherVehicle string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
		VALUES ($1, 'ALPHA-2', 'van', 500) RETURNING id::text`, alpha.Tenant.ID).Scan(&alphaOtherVehicle); err != nil {
		t.Fatalf("insert second alpha vehicle: %v", err)
	}
	var alphaOtherDelivery string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.deliveries
		    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
		     consignee_name, consignee_phone, declared_value_minor, currency)
		VALUES ($1, 'P2', 'D2', now() + interval '1 day', now() + interval '2 days',
		        'C2', '0801', 1000, 'NGN') RETURNING id::text`, alpha.Tenant.ID).Scan(&alphaOtherDelivery); err != nil {
		t.Fatalf("insert second alpha delivery: %v", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by)
		VALUES ($1, $2, $3, $4)`, alpha.Tenant.ID, alphaOtherDelivery, alphaVehicle, alphaUser)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "assignments_one_open_per_vehicle" {
		t.Errorf("second open assignment for vehicle error = %v, want 23505 assignments_one_open_per_vehicle", err)
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by)
		VALUES ($1, $2, $3, $4)`, alpha.Tenant.ID, alphaDelivery, alphaOtherVehicle, alphaUser)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" || pgErr.ConstraintName != "assignments_one_open_per_delivery" {
		t.Errorf("second open assignment for delivery error = %v, want 23505 assignments_one_open_per_delivery", err)
	}

	// RLS is enabled and forced on both new tables.
	for _, table := range []string{"deliveries", "assignments"} {
		var enabled, forced bool
		if err := pool.QueryRow(ctx, `
			SELECT relrowsecurity, relforcerowsecurity
			  FROM pg_class WHERE oid = $1::regclass`, "core."+table,
		).Scan(&enabled, &forced); err != nil {
			t.Fatalf("read RLS flags for %s: %v", table, err)
		}
		if !enabled || !forced {
			t.Errorf("%s: rowsecurity=%v force=%v, want both true", table, enabled, forced)
		}
	}

	roleName := fmt.Sprintf("orbit_delivery_rls_%d", os.Getpid())
	quotedRole := pgx.Identifier{roleName}.Sanitize()
	if _, err := pool.Exec(ctx, `CREATE ROLE `+quotedRole+` NOLOGIN`); err != nil {
		t.Fatalf("create non-superuser role: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = pool.Exec(cleanupCtx, `DROP OWNED BY `+quotedRole)
		_, _ = pool.Exec(cleanupCtx, `DROP ROLE IF EXISTS `+quotedRole)
	})
	for _, stmt := range []string{
		`GRANT USAGE ON SCHEMA core TO ` + quotedRole,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA core TO ` + quotedRole,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA core TO ` + quotedRole,
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("grant to role: %v", err)
		}
	}

	countAs := func(tenantID, platformAdmin, table string) int {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer tx.Rollback(ctx)
		if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+quotedRole); err != nil {
			t.Fatalf("set role: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, tenantID); err != nil {
			t.Fatalf("set tenant: %v", err)
		}
		if _, err := tx.Exec(ctx, `SELECT set_config('app.platform_admin', $1, true)`, platformAdmin); err != nil {
			t.Fatalf("set platform flag: %v", err)
		}
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.`+table).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return count
	}

	for _, table := range []string{"deliveries", "assignments"} {
		// Each tenant has 2 deliveries (alpha seeded a second above) and 1
		// assignment; beta has 1 delivery and 1 assignment.
		if got := countAs("", "false", table); got != 0 {
			t.Errorf("%s without tenant context: saw %d rows, want 0", table, got)
		}
		if got := countAs("", "true", table); got != 0 {
			t.Errorf("%s under platform_admin flag: saw %d rows, want 0", table, got)
		}
		wantAlpha := map[string]int{"deliveries": 2, "assignments": 1}[table]
		wantBeta := map[string]int{"deliveries": 1, "assignments": 1}[table]
		if got := countAs(alpha.Tenant.ID, "false", table); got != wantAlpha {
			t.Errorf("%s under alpha context: saw %d rows, want %d", table, got, wantAlpha)
		}
		if got := countAs(beta.Tenant.ID, "false", table); got != wantBeta {
			t.Errorf("%s under beta context: saw %d rows, want %d", table, got, wantBeta)
		}
	}

	// Under alpha's context, beta's rows are invisible and unwritable.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+quotedRole); err != nil {
		t.Fatalf("set role: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, alpha.Tenant.ID); err != nil {
		t.Fatalf("set tenant: %v", err)
	}
	var visible int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM core.deliveries WHERE tenant_id = $1 AND id = $2`,
		beta.Tenant.ID, betaDelivery).Scan(&visible); err != nil {
		t.Fatalf("select beta delivery under alpha: %v", err)
	}
	if visible != 0 {
		t.Errorf("alpha context saw %d beta deliveries, want 0", visible)
	}
	tag, err := tx.Exec(ctx, `UPDATE core.assignments SET released_at = now() WHERE id = $1`, betaAssignment)
	if err != nil {
		t.Fatalf("update beta assignment under alpha: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Errorf("alpha context updated %d beta assignments, want 0", tag.RowsAffected())
	}
	if _, err := tx.Exec(ctx, `SAVEPOINT rls_check`); err != nil {
		t.Fatalf("savepoint: %v", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core.deliveries
		    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
		     consignee_name, consignee_phone, declared_value_minor, currency)
		VALUES ($1, 'Intrude', 'Dropoff', now() + interval '1 day', now() + interval '2 days',
		        'C', '0800', 1000, 'NGN')`, beta.Tenant.ID)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant delivery INSERT error = %v, want an RLS policy violation", err)
	}
	_, _ = tx.Exec(ctx, `ROLLBACK TO SAVEPOINT rls_check`)
	_, err = tx.Exec(ctx, `
		INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by)
		VALUES ($1, $2, $3, $4)`, beta.Tenant.ID, betaDelivery, betaVehicle, betaUser)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant assignment INSERT error = %v, want an RLS policy violation", err)
	}
	_ = alphaAssignment
}
