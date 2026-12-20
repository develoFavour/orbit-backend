package fleet_test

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
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/fleet"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/migrations"
)

const (
	platformEmail    = "platform@orbit.test"
	platformPassword = "platform-password-1234"
	userPassword     = "a-long-user-password"
	fleetTestDB      = "orbit_fleet_test"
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
	testDSN := swapDatabase(t, dsn, fleetTestDB)

	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+fleetTestDB+` WITH (FORCE)`); err != nil {
		admin.Close()
		t.Fatalf("drop old test database: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+fleetTestDB); err != nil {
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
			_, _ = cleanupAdmin.Exec(dropCtx, `DROP DATABASE IF EXISTS `+fleetTestDB+` WITH (FORCE)`)
			cleanupAdmin.Close()
		}
	})

	pool, err = postgres.Connect(ctx, testDSN, 8, testLogger())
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
	handler := core.NewServer(testLogger(), pool, core.BuildInfo{Version: "test"},
		core.WithIdentity(identitySvc),
		core.WithFleet(fleetSvc)).Handler()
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

func createVehicle(t *testing.T, h http.Handler, token, plate string) map[string]any {
	t.Helper()
	rec := call(t, h, http.MethodPost, "/v1/vehicles", token, map[string]any{
		"plate": plate, "kind": "truck", "capacity_kg": 1200,
	}, nil)
	body := mustStatus(t, rec, http.StatusCreated)
	return body["vehicle"].(map[string]any)
}

func TestFleetLifecycle(t *testing.T) {
	h, pool := integrationServer(t)
	ctx := context.Background()

	wantErr(t, call(t, h, http.MethodGet, "/v1/vehicles", "", nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")

	platformToken := platformLogin(t, h)
	alpha := onboardTenant(t, h, platformToken, "alpha")
	beta := onboardTenant(t, h, platformToken, "beta")
	adminToken := alpha.adminToken

	// Validation.
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", adminToken, map[string]any{
		"plate": "  ", "kind": "truck", "capacity_kg": 100,
	}, nil), http.StatusBadRequest, "INVALID_PLATE")
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", adminToken, map[string]any{
		"plate": "ABC-1", "kind": "truck", "capacity_kg": 0,
	}, nil), http.StatusBadRequest, "INVALID_CAPACITY")
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", adminToken, map[string]any{
		"plate": "ABC-1", "kind": " ", "capacity_kg": 100,
	}, nil), http.StatusBadRequest, "INVALID_KIND")

	// Create returns stored operator state plus derived fields.
	rec := call(t, h, http.MethodPost, "/v1/vehicles", adminToken, map[string]any{
		"plate": "  LAG-001 ", "kind": "truck", "capacity_kg": 1200,
	}, nil)
	body := mustStatus(t, rec, http.StatusCreated)
	vehicle := body["vehicle"].(map[string]any)
	vehicleID := vehicle["id"].(string)
	if vehicle["plate"] != "LAG-001" || vehicle["kind"] != "truck" ||
		vehicle["capacity_kg"].(float64) != 1200 {
		t.Errorf("created vehicle = %v", vehicle)
	}
	if vehicle["op_status"] != "available" || vehicle["assigned"] != false ||
		vehicle["effective_status"] != "available" {
		t.Errorf("created vehicle state = %v", vehicle)
	}
	if _, stored := vehicle["assigned_at"]; stored {
		t.Error("vehicle response carries an unknown assigned_at field")
	}

	// Plate is unique per tenant, case-insensitively.
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", adminToken, map[string]any{
		"plate": "lag-001", "kind": "van", "capacity_kg": 500,
	}, nil), http.StatusConflict, "PLATE_TAKEN")

	// List and get.
	vehicles := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles", adminToken, nil, nil),
		http.StatusOK)["vehicles"].([]any)
	if len(vehicles) != 1 || vehicles[0].(map[string]any)["id"] != vehicleID {
		t.Fatalf("alpha vehicles = %v", vehicles)
	}
	got := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+vehicleID, adminToken, nil, nil),
		http.StatusOK)["vehicle"].(map[string]any)
	if got["id"] != vehicleID || got["assigned"] != false {
		t.Errorf("get vehicle = %v", got)
	}

	// Operator-set state changes; invalid values and unknown ids are refused.
	rec = call(t, h, http.MethodPatch, "/v1/vehicles/"+vehicleID, adminToken, map[string]any{
		"op_status": "maintenance",
	}, nil)
	updated := mustStatus(t, rec, http.StatusOK)["vehicle"].(map[string]any)
	if updated["op_status"] != "maintenance" || updated["effective_status"] != "maintenance" {
		t.Errorf("updated vehicle = %v", updated)
	}
	wantErr(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+vehicleID, adminToken, map[string]any{
		"op_status": "assigned",
	}, nil), http.StatusBadRequest, "INVALID_OP_STATUS")
	wantErr(t, call(t, h, http.MethodPatch, "/v1/vehicles/00000000-0000-0000-0000-000000000000",
		adminToken, map[string]any{"op_status": "offline"}, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodGet, "/v1/vehicles/not-a-uuid", adminToken, nil, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")

	// Drivers: attach, leave unattached, validation, unknown vehicle.
	rec = call(t, h, http.MethodPost, "/v1/drivers", adminToken, map[string]any{
		"name": "Ada Driver", "phone": "+2348000000000", "vehicle_id": vehicleID,
	}, nil)
	driver := mustStatus(t, rec, http.StatusCreated)["driver"].(map[string]any)
	if driver["vehicle_id"] != vehicleID || driver["name"] != "Ada Driver" {
		t.Errorf("created driver = %v", driver)
	}
	rec = call(t, h, http.MethodPost, "/v1/drivers", adminToken, map[string]any{
		"name": "Unattached", "phone": "08011111111",
	}, nil)
	unattached := mustStatus(t, rec, http.StatusCreated)["driver"].(map[string]any)
	if _, present := unattached["vehicle_id"]; present {
		t.Errorf("unattached driver has vehicle_id: %v", unattached)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/drivers", adminToken, map[string]any{
		"name": " ", "phone": "08011111111",
	}, nil), http.StatusBadRequest, "INVALID_NAME")
	wantErr(t, call(t, h, http.MethodPost, "/v1/drivers", adminToken, map[string]any{
		"name": "Bad Vehicle", "phone": "08011111111",
		"vehicle_id": "00000000-0000-0000-0000-000000000000",
	}, nil), http.StatusNotFound, "VEHICLE_NOT_FOUND")
	drivers := mustStatus(t, call(t, h, http.MethodGet, "/v1/drivers", adminToken, nil, nil),
		http.StatusOK)["drivers"].([]any)
	if len(drivers) != 2 {
		t.Errorf("alpha driver count = %d, want 2", len(drivers))
	}

	// Role boundaries: list/get are open to every tenant user; mutations are
	// tenant-admin only.
	for _, role := range []string{"dispatcher", "read_only"} {
		rec = call(t, h, http.MethodPost, "/v1/users", adminToken, map[string]string{
			"email": role + "@alpha.test", "password": userPassword, "role": role,
		}, nil)
		mustStatus(t, rec, http.StatusCreated)
	}
	dispatcherToken := loginUser(t, h, "alpha", "dispatcher@alpha.test")
	readOnlyToken := loginUser(t, h, "alpha", "read_only@alpha.test")
	for _, token := range []string{dispatcherToken, readOnlyToken} {
		mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles", token, nil, nil), http.StatusOK)
		mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles/"+vehicleID, token, nil, nil), http.StatusOK)
		mustStatus(t, call(t, h, http.MethodGet, "/v1/drivers", token, nil, nil), http.StatusOK)
		wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", token, map[string]any{
			"plate": "NOPE-1", "kind": "van", "capacity_kg": 100,
		}, nil), http.StatusForbidden, "FORBIDDEN")
		// Authz runs before body/header validation: an invalid request from the
		// wrong role is still a 403, not a 400.
		wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", token, map[string]any{
			"plate": "", "kind": "", "capacity_kg": 0,
		}, map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}),
			http.StatusForbidden, "FORBIDDEN")
		wantErr(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+vehicleID, token, map[string]any{
			"op_status": "offline",
		}, nil), http.StatusForbidden, "FORBIDDEN")
		wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles/"+vehicleID+"/device-credential",
			token, nil, nil), http.StatusForbidden, "FORBIDDEN")
		wantErr(t, call(t, h, http.MethodDelete, "/v1/vehicles/"+vehicleID+"/device-credential",
			token, nil, nil), http.StatusForbidden, "FORBIDDEN")
		wantErr(t, call(t, h, http.MethodPost, "/v1/drivers", token, map[string]any{
			"name": "Nope", "phone": "08000000000",
		}, nil), http.StatusForbidden, "FORBIDDEN")
	}

	// Device credential: shown once, only its hash stored, one active per vehicle.
	credPath := "/v1/vehicles/" + vehicleID + "/device-credential"
	rec = call(t, h, http.MethodPost, credPath, adminToken, nil, nil)
	cred := mustStatus(t, rec, http.StatusCreated)["credential"].(map[string]any)
	secret := cred["secret"].(string)
	if len(secret) < 40 || cred["id"] == "" || cred["vehicle_id"] != vehicleID {
		t.Fatalf("issued credential = %v", cred)
	}
	var storedHash []byte
	if err := pool.QueryRow(ctx, `
		SELECT secret_hash FROM core.device_credentials WHERE id = $1`, cred["id"],
	).Scan(&storedHash); err != nil {
		t.Fatalf("read stored credential hash: %v", err)
	}
	if !bytes.Equal(storedHash, auth.HashToken(secret)) {
		t.Error("stored secret_hash is not SHA-256 of the returned secret")
	}
	if len(storedHash) != 32 {
		t.Errorf("stored secret_hash length = %d, want 32", len(storedHash))
	}
	wantErr(t, call(t, h, http.MethodPost, credPath, adminToken, nil, nil),
		http.StatusConflict, "DEVICE_CREDENTIAL_EXISTS")
	wantErr(t, call(t, h, http.MethodPost, credPath, adminToken, nil,
		map[string]string{"Idempotency-Key": "cred-1"}),
		http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED")

	mustStatus(t, call(t, h, http.MethodDelete, credPath, adminToken, nil, nil), http.StatusNoContent)
	mustStatus(t, call(t, h, http.MethodDelete, credPath, adminToken, nil, nil), http.StatusNoContent)
	rec = call(t, h, http.MethodPost, credPath, adminToken, nil, nil)
	reissued := mustStatus(t, rec, http.StatusCreated)["credential"].(map[string]any)
	if reissued["id"] == cred["id"] || reissued["secret"] == secret {
		t.Error("reissued credential reused the revoked id or secret")
	}
	var total, active int
	if err := pool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE revoked_at IS NULL)
		  FROM core.device_credentials WHERE vehicle_id = $1`, vehicleID,
	).Scan(&total, &active); err != nil {
		t.Fatalf("count credentials: %v", err)
	}
	if total != 2 || active != 1 {
		t.Errorf("credential history: total=%d active=%d, want 2 and 1", total, active)
	}

	// Same plate is fine in another tenant; ids and vehicle references never cross.
	betaVehicle := createVehicle(t, h, beta.adminToken, "LAG-001")
	betaVehicleID := betaVehicle["id"].(string)
	wantErr(t, call(t, h, http.MethodGet, "/v1/vehicles/"+vehicleID, beta.adminToken, nil, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPatch, "/v1/vehicles/"+vehicleID, beta.adminToken, map[string]any{
		"op_status": "offline",
	}, nil), http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, credPath, beta.adminToken, nil, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodDelete, credPath, beta.adminToken, nil, nil),
		http.StatusNotFound, "VEHICLE_NOT_FOUND")
	wantErr(t, call(t, h, http.MethodPost, "/v1/drivers", beta.adminToken, map[string]any{
		"name": "Cross Tenant", "phone": "08022222222", "vehicle_id": vehicleID,
	}, nil), http.StatusNotFound, "VEHICLE_NOT_FOUND")
	betaVehicles := mustStatus(t, call(t, h, http.MethodGet, "/v1/vehicles", beta.adminToken, nil, nil),
		http.StatusOK)["vehicles"].([]any)
	if len(betaVehicles) != 1 || betaVehicles[0].(map[string]any)["id"] != betaVehicleID {
		t.Errorf("beta vehicles = %v", betaVehicles)
	}
	betaDrivers := mustStatus(t, call(t, h, http.MethodGet, "/v1/drivers", beta.adminToken, nil, nil),
		http.StatusOK)["drivers"].([]any)
	if len(betaDrivers) != 0 {
		t.Errorf("beta drivers = %v, want none", betaDrivers)
	}

	// Give beta an active credential, then suspend alpha: only alpha's active
	// credential is revoked and the audit row counts it.
	rec = call(t, h, http.MethodPost, "/v1/vehicles/"+betaVehicleID+"/device-credential",
		beta.adminToken, nil, nil)
	mustStatus(t, rec, http.StatusCreated)
	mustStatus(t, call(t, h, http.MethodPost, "/v1/platform/tenants/"+alpha.tenantID+"/suspend",
		platformToken, nil, nil), http.StatusOK)

	var alphaActive, betaActive int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE revoked_at IS NULL) FROM core.device_credentials
		 WHERE tenant_id = $1`, alpha.tenantID).Scan(&alphaActive); err != nil {
		t.Fatalf("count alpha credentials: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE revoked_at IS NULL) FROM core.device_credentials
		 WHERE tenant_id = $1`, beta.tenantID).Scan(&betaActive); err != nil {
		t.Fatalf("count beta credentials: %v", err)
	}
	if alphaActive != 0 || betaActive != 1 {
		t.Errorf("active credentials after suspend: alpha=%d beta=%d, want 0 and 1", alphaActive, betaActive)
	}
	var revokedCount string
	if err := pool.QueryRow(ctx, `
		SELECT after->>'credentials_revoked' FROM core.audit_events
		 WHERE action = 'tenant.suspended' AND subject_id = $1`, alpha.tenantID,
	).Scan(&revokedCount); err != nil {
		t.Fatalf("read suspend audit: %v", err)
	}
	if revokedCount != "1" {
		t.Errorf("audit credentials_revoked = %q, want 1", revokedCount)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/me", adminToken, nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
}

func TestIdempotencyReplayAndConflict(t *testing.T) {
	h, pool := integrationServer(t)
	ctx := context.Background()
	platformToken := platformLogin(t, h)
	alpha := onboardTenant(t, h, platformToken, "alpha")
	beta := onboardTenant(t, h, platformToken, "beta")

	key := map[string]string{"Idempotency-Key": "create-vehicle-1"}
	payload := map[string]any{"plate": "IDEM-1", "kind": "truck", "capacity_kg": 500}

	first := call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, payload, key)
	mustStatus(t, first, http.StatusCreated)
	second := call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, payload, key)
	mustStatus(t, second, http.StatusCreated)
	if !sameJSON(first.Body.Bytes(), second.Body.Bytes()) {
		t.Errorf("replayed body differs:\nfirst:  %s\nsecond: %s", first.Body.Bytes(), second.Body.Bytes())
	}
	var vehicleCount, createdAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.vehicles WHERE tenant_id = $1`,
		alpha.tenantID).Scan(&vehicleCount); err != nil {
		t.Fatalf("count vehicles: %v", err)
	}
	if vehicleCount != 1 {
		t.Errorf("vehicle count after replay = %d, want 1", vehicleCount)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'vehicle.created'`, alpha.tenantID,
	).Scan(&createdAudit); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if createdAudit != 1 {
		t.Errorf("vehicle.created audit count after replay = %d, want 1", createdAudit)
	}

	// Same key, different request body or different route: conflict, no effect.
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, map[string]any{
		"plate": "IDEM-2", "kind": "truck", "capacity_kg": 500,
	}, key), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	wantErr(t, call(t, h, http.MethodPost, "/v1/drivers", alpha.adminToken, map[string]any{
		"name": "Same Key", "phone": "08000000000",
	}, key), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.vehicles WHERE tenant_id = $1`,
		alpha.tenantID).Scan(&vehicleCount); err != nil {
		t.Fatalf("count vehicles: %v", err)
	}
	if vehicleCount != 1 {
		t.Errorf("vehicle count after conflict = %d, want 1", vehicleCount)
	}

	// Validation failure happens before a key is claimed, so the same key can
	// be retried with a corrected request.
	retryKey := map[string]string{"Idempotency-Key": "retry-after-validation"}
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, map[string]any{
		"plate": " ", "kind": "truck", "capacity_kg": 500,
	}, retryKey), http.StatusBadRequest, "INVALID_PLATE")
	fixed := call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, map[string]any{
		"plate": "IDEM-2", "kind": "truck", "capacity_kg": 500,
	}, retryKey)
	mustStatus(t, fixed, http.StatusCreated)
	fixedReplay := call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, map[string]any{
		"plate": "IDEM-2", "kind": "truck", "capacity_kg": 500,
	}, retryKey)
	mustStatus(t, fixedReplay, http.StatusCreated)
	if !sameJSON(fixed.Body.Bytes(), fixedReplay.Body.Bytes()) {
		t.Error("retry-after-validation did not replay identically")
	}

	// Driver creation replays too, and writes one row and one audit event.
	var firstVehicleID string
	if err := pool.QueryRow(ctx, `
		SELECT id::text FROM core.vehicles WHERE tenant_id = $1 AND upper(plate) = 'IDEM-1'`,
		alpha.tenantID).Scan(&firstVehicleID); err != nil {
		t.Fatalf("read first vehicle id: %v", err)
	}
	driverKey := map[string]string{"Idempotency-Key": "create-driver-1"}
	driverPayload := map[string]any{
		"name": "Idem Driver", "phone": "08010101010", "vehicle_id": firstVehicleID,
	}
	d1 := call(t, h, http.MethodPost, "/v1/drivers", alpha.adminToken, driverPayload, driverKey)
	mustStatus(t, d1, http.StatusCreated)
	d2 := call(t, h, http.MethodPost, "/v1/drivers", alpha.adminToken, driverPayload, driverKey)
	mustStatus(t, d2, http.StatusCreated)
	if !sameJSON(d1.Body.Bytes(), d2.Body.Bytes()) {
		t.Error("driver replay body differs")
	}
	var driverCount, driverAudit int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM core.drivers WHERE tenant_id = $1`,
		alpha.tenantID).Scan(&driverCount); err != nil {
		t.Fatalf("count drivers: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'driver.created'`, alpha.tenantID,
	).Scan(&driverAudit); err != nil {
		t.Fatalf("count driver audit: %v", err)
	}
	if driverCount != 1 || driverAudit != 1 {
		t.Errorf("after driver replay: rows=%d audit=%d, want 1 and 1", driverCount, driverAudit)
	}

	// A replayed mutation returns the stored response without reapplying it.
	updateKey := map[string]string{"Idempotency-Key": "update-1"}
	upd1 := call(t, h, http.MethodPatch, "/v1/vehicles/"+firstVehicleID, alpha.adminToken,
		map[string]any{"op_status": "maintenance"}, updateKey)
	mustStatus(t, upd1, http.StatusOK)
	updLive := call(t, h, http.MethodPatch, "/v1/vehicles/"+firstVehicleID, alpha.adminToken,
		map[string]any{"op_status": "available"}, nil)
	mustStatus(t, updLive, http.StatusOK)
	updReplay := call(t, h, http.MethodPatch, "/v1/vehicles/"+firstVehicleID, alpha.adminToken,
		map[string]any{"op_status": "maintenance"}, updateKey)
	mustStatus(t, updReplay, http.StatusOK)
	if !sameJSON(upd1.Body.Bytes(), updReplay.Body.Bytes()) {
		t.Errorf("update replay differs:\nfirst:  %s\nreplay: %s", upd1.Body.Bytes(), updReplay.Body.Bytes())
	}
	var liveStatus string
	var updateAudit int
	if err := pool.QueryRow(ctx, `SELECT op_status FROM core.vehicles WHERE id = $1`,
		firstVehicleID).Scan(&liveStatus); err != nil {
		t.Fatalf("read vehicle status: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'vehicle.updated'`, alpha.tenantID,
	).Scan(&updateAudit); err != nil {
		t.Fatalf("count update audit: %v", err)
	}
	if liveStatus != "available" || updateAudit != 2 {
		t.Errorf("replay changed state: status=%q updateAudit=%d, want available and 2", liveStatus, updateAudit)
	}

	// Keys are scoped by tenant: beta can use the same key independently.
	betaRec := call(t, h, http.MethodPost, "/v1/vehicles", beta.adminToken,
		map[string]any{"plate": "BETA-1", "kind": "van", "capacity_kg": 300}, key)
	betaVehicle := mustStatus(t, betaRec, http.StatusCreated)["vehicle"].(map[string]any)
	if betaVehicle["plate"] != "BETA-1" {
		t.Errorf("beta response replayed alpha's response: %v", betaVehicle)
	}

	// Invalid key length is rejected before any effect.
	longKey := map[string]string{"Idempotency-Key": strings.Repeat("k", 256)}
	wantErr(t, call(t, h, http.MethodPost, "/v1/vehicles", alpha.adminToken, map[string]any{
		"plate": "TOO-LONG", "kind": "van", "capacity_kg": 300,
	}, longKey), http.StatusBadRequest, "INVALID_IDEMPOTENCY_KEY")
}

func TestFleetRowLevelSecurityIsolation(t *testing.T) {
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

	var alphaVehicle, betaVehicle string
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
		VALUES ($1, 'ALPHA-1', 'truck', 1000) RETURNING id::text`, alpha.Tenant.ID,
	).Scan(&alphaVehicle); err != nil {
		t.Fatalf("insert alpha vehicle: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
		VALUES ($1, 'BETA-1', 'van', 500) RETURNING id::text`, beta.Tenant.ID,
	).Scan(&betaVehicle); err != nil {
		t.Fatalf("insert beta vehicle: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.drivers (tenant_id, name, phone) VALUES ($1, 'Alpha Driver', '0801')`,
		alpha.Tenant.ID); err != nil {
		t.Fatalf("insert alpha driver: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO core.device_credentials (tenant_id, vehicle_id, secret_hash)
		VALUES ($1, $2, $3)`, alpha.Tenant.ID, alphaVehicle, auth.HashToken("alpha-secret"),
	); err != nil {
		t.Fatalf("insert alpha credential: %v", err)
	}

	// A cross-tenant vehicle attachment is refused by the composite foreign key,
	// even for a role that can bypass RLS (such as the local superuser).
	_, err := pool.Exec(ctx, `
		INSERT INTO core.drivers (tenant_id, name, phone, vehicle_id)
		VALUES ($1, 'Mismatch', '0802', $2)`, alpha.Tenant.ID, betaVehicle)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23503" {
		t.Fatalf("cross-tenant driver attach error = %v, want foreign key violation 23503", err)
	}

	// RLS is enabled and forced on all three fleet tables.
	for _, table := range []string{"vehicles", "drivers", "device_credentials"} {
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

	roleName := fmt.Sprintf("orbit_fleet_rls_%d", os.Getpid())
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

	// countAs runs one read under the unprivileged role with the given RLS context.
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

	for _, table := range []string{"vehicles", "drivers", "device_credentials"} {
		if got := countAs("", "false", table); got != 0 {
			t.Errorf("%s without tenant context: saw %d rows, want 0", table, got)
		}
		// Platform administrators have no bypass policy on fleet tables (FR-04).
		if got := countAs("", "true", table); got != 0 {
			t.Errorf("%s under platform_admin flag: saw %d rows, want 0", table, got)
		}
		if got := countAs(alpha.Tenant.ID, "false", table); got != 1 {
			t.Errorf("%s under alpha context: saw %d rows, want 1", table, got)
		}
		if got := countAs(beta.Tenant.ID, "false", table); got != (map[string]int{
			"vehicles": 1, "drivers": 0, "device_credentials": 0,
		})[table] {
			t.Errorf("%s under beta context: saw wrong count %d", table, got)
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
		SELECT count(*) FROM core.vehicles WHERE tenant_id = $1 AND id = $2`,
		beta.Tenant.ID, betaVehicle).Scan(&visible); err != nil {
		t.Fatalf("select beta vehicle under alpha: %v", err)
	}
	if visible != 0 {
		t.Errorf("alpha context saw %d beta vehicles, want 0", visible)
	}
	tag, err := tx.Exec(ctx, `UPDATE core.vehicles SET op_status = 'offline' WHERE id = $1`, betaVehicle)
	if err != nil {
		t.Fatalf("update beta vehicle under alpha: %v", err)
	}
	if tag.RowsAffected() != 0 {
		t.Errorf("alpha context updated %d beta vehicles, want 0", tag.RowsAffected())
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
		VALUES ($1, 'INTRUDER-1', 'van', 100)`, beta.Tenant.ID)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant INSERT error = %v, want an RLS policy violation", err)
	}
}
