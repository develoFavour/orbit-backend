package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/postgres"
	"github.com/develoFavour/orbit-backend/migrations"
)

const (
	platformEmail    = "platform@orbit.test"
	platformPassword = "platform-password-1234"
	userPassword     = "a-long-user-password"
	secondPassword   = "another-long-password"
	identityTestDB   = "orbit_identity_test"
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

type testEnv struct {
	handler http.Handler
	pool    *pgxpool.Pool
	auth    *auth.Service
	svc     *identity.Service
}

func integrationServer(t *testing.T) (http.Handler, *pgxpool.Pool) {
	t.Helper()
	env := newTestEnv(t)
	return env.handler, env.pool
}

// newTestEnv creates a brand-new database, applies the real migrations and
// returns an HTTP handler wired exactly like cmd/core. The database is dropped
// on cleanup. A dedicated database (not orbit_test) keeps this package
// independent from the postgres package's migration tests, because `go test
// ./...` runs packages in parallel.
func newTestEnv(t *testing.T, opts ...identity.ServiceOption) *testEnv {
	t.Helper()
	dsn := os.Getenv("ORBIT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("ORBIT_TEST_DATABASE_URL not set; skipping PostgreSQL integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)

	adminDSN := swapDatabase(t, dsn, "postgres")
	testDSN := swapDatabase(t, dsn, identityTestDB)

	admin, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatalf("connect admin database: %v", err)
	}
	if _, err := admin.Exec(ctx, `DROP DATABASE IF EXISTS `+identityTestDB+` WITH (FORCE)`); err != nil {
		admin.Close()
		t.Fatalf("drop old test database: %v", err)
	}
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+identityTestDB); err != nil {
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
			_, _ = cleanupAdmin.Exec(dropCtx, `DROP DATABASE IF EXISTS `+identityTestDB+` WITH (FORCE)`)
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
	created, err := identity.BootstrapPlatformAdmin(ctx, pool, platformEmail, platformPassword)
	if err != nil || !created {
		t.Fatalf("bootstrap platform admin: created=%v err=%v", created, err)
	}
	again, err := identity.BootstrapPlatformAdmin(ctx, pool, platformEmail, platformPassword)
	if err != nil || again {
		t.Fatalf("second bootstrap should be a no-op: created=%v err=%v", again, err)
	}

	authSvc := &auth.Service{Pool: pool}
	identitySvc := identity.NewService(pool, authSvc, opts...)
	handler := core.NewServer(testLogger(), pool, core.BuildInfo{Version: "test"},
		core.WithIdentity(identitySvc)).Handler()
	return &testEnv{handler: handler, pool: pool, auth: authSvc, svc: identitySvc}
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
	body := mustStatus(t, rec, http.StatusOK)
	return body["token"].(string)
}

type onboarded struct {
	tenantID   string
	adminID    string
	slug       string
	email      string
	secret     string
	adminToken string
}

// onboardTenant runs the full UC-01 flow: platform onboard, activation, login.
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
	admin := body["admin"].(map[string]any)
	secret := body["activation_secret"].(string)
	if secret == "" {
		t.Fatal("onboarding returned an empty activation_secret")
	}
	if admin["status"] != "invited" {
		t.Fatalf("admin status = %v, want invited", admin["status"])
	}
	if _, leaked := admin["password_hash"]; leaked {
		t.Fatal("onboard response leaked password_hash")
	}

	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": slug,
		"email":       email,
		"secret":      secret,
		"password":    userPassword,
	}, nil)
	activated := mustStatus(t, rec, http.StatusOK)
	return onboarded{
		tenantID:   tenant["id"].(string),
		adminID:    admin["id"].(string),
		slug:       slug,
		email:      email,
		secret:     secret,
		adminToken: activated["token"].(string),
	}
}

func TestIdentityLifecycle(t *testing.T) {
	h, pool := integrationServer(t)
	ctx := context.Background()

	// Unauthenticated requests are rejected with a 401 and a bearer challenge.
	rec := call(t, h, http.MethodGet, "/v1/me", "", nil, nil)
	wantErr(t, rec, http.StatusUnauthorized, "UNAUTHENTICATED")
	if rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Errorf("WWW-Authenticate = %q, want Bearer", rec.Header().Get("WWW-Authenticate"))
	}

	// Platform login: wrong password fails, right password returns a token.
	rec = call(t, h, http.MethodPost, "/v1/platform/auth/login", "", map[string]string{
		"email": platformEmail, "password": "wrong-password-123",
	}, nil)
	wantErr(t, rec, http.StatusUnauthorized, "INVALID_CREDENTIALS")
	platformToken := platformLogin(t, h)

	// Validation errors on onboarding.
	rec = call(t, h, http.MethodPost, "/v1/platform/tenants", platformToken, map[string]string{
		"slug": "x", "name": "Bad", "country": "NG", "currency": "NGN", "admin_email": "a@b.test",
	}, nil)
	wantErr(t, rec, http.StatusBadRequest, "INVALID_SLUG")

	// Onboarding writes tenant + invited admin + two audit rows in one transaction.
	rec = call(t, h, http.MethodPost, "/v1/platform/tenants", platformToken, map[string]string{
		"slug": "alpha", "name": "Alpha Logistics", "country": "NG", "currency": "NGN",
		"admin_email": "admin@alpha.test",
	}, map[string]string{"X-Request-Id": "test-corr-0001"})
	body := mustStatus(t, rec, http.StatusCreated)
	tenant := body["tenant"].(map[string]any)
	admin := body["admin"].(map[string]any)
	alphaTenantID := tenant["id"].(string)
	alphaAdminID := admin["id"].(string)
	secret := body["activation_secret"].(string)
	if secret == "" {
		t.Fatal("activation_secret is empty")
	}

	var storedHash []byte
	var storedStatus, storedPasswordHash string
	if err := pool.QueryRow(ctx,
		`SELECT activation_token_hash, status, password_hash FROM core.users WHERE id = $1`, alphaAdminID,
	).Scan(&storedHash, &storedStatus, &storedPasswordHash); err != nil {
		t.Fatalf("read invited admin: %v", err)
	}
	if storedStatus != "invited" || storedPasswordHash != "" {
		t.Errorf("invited admin: status=%q password_hash=%q", storedStatus, storedPasswordHash)
	}
	if !bytes.Equal(storedHash, auth.HashToken(secret)) {
		t.Error("stored activation hash is not SHA-256 of the returned secret")
	}
	if strings.Contains(string(storedHash), secret) {
		t.Error("plaintext activation secret was stored")
	}
	if strings.Contains(secret, "$2") || len(secret) < 40 {
		t.Errorf("activation secret looks weak: %q", secret)
	}

	var auditCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND correlation_id = 'test-corr-0001'
		   AND action IN ('tenant.onboarded', 'user.invited')`, alphaTenantID,
	).Scan(&auditCount); err != nil {
		t.Fatalf("count audit rows: %v", err)
	}
	if auditCount != 2 {
		t.Errorf("audit rows for onboarding = %d, want 2", auditCount)
	}

	// Duplicate slug is a conflict, not a second tenant.
	rec = call(t, h, http.MethodPost, "/v1/platform/tenants", platformToken, map[string]string{
		"slug": "alpha", "name": "Alpha Again", "country": "NG", "currency": "NGN",
		"admin_email": "other@alpha.test",
	}, nil)
	wantErr(t, rec, http.StatusConflict, "TENANT_SLUG_TAKEN")

	// Invited admin cannot log in before activating.
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "password": userPassword,
	}, nil)
	wantErr(t, rec, http.StatusForbidden, "USER_NOT_ACTIVATED")

	// Activation: wrong secret, weak password, then success; secret is one-time.
	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "secret": "wrong-secret", "password": userPassword,
	}, nil)
	wantErr(t, rec, http.StatusBadRequest, "INVALID_ACTIVATION")
	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "secret": secret, "password": "short",
	}, nil)
	wantErr(t, rec, http.StatusBadRequest, "WEAK_PASSWORD")

	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "secret": secret, "password": userPassword,
	}, nil)
	body = mustStatus(t, rec, http.StatusOK)
	alphaToken := body["token"].(string)
	principal := body["principal"].(map[string]any)
	if principal["tenant_id"] != alphaTenantID || principal["role"] != "tenant_admin" {
		t.Errorf("activated principal = %v", principal)
	}
	rec = call(t, h, http.MethodPost, "/v1/auth/activate", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "secret": secret, "password": secondPassword,
	}, nil)
	wantErr(t, rec, http.StatusBadRequest, "INVALID_ACTIVATION")

	var activatedHash string
	var activationHashCleared bool
	if err := pool.QueryRow(ctx,
		`SELECT password_hash, activation_token_hash IS NULL FROM core.users WHERE id = $1`, alphaAdminID,
	).Scan(&activatedHash, &activationHashCleared); err != nil {
		t.Fatalf("read activated admin: %v", err)
	}
	if !strings.HasPrefix(activatedHash, "$argon2id$") || strings.Contains(activatedHash, userPassword) {
		t.Error("activated password is not stored as an argon2id hash")
	}
	if !activationHashCleared {
		t.Error("activation hash was not cleared after use")
	}

	// Login works now; /me reflects token-derived tenant and role.
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "password": userPassword,
	}, nil)
	body = mustStatus(t, rec, http.StatusOK)
	alphaToken = body["token"].(string)
	me := mustStatus(t, call(t, h, http.MethodGet, "/v1/me", alphaToken, nil, nil), http.StatusOK)
	p := me["principal"].(map[string]any)
	if p["tenant_id"] != alphaTenantID || p["role"] != "tenant_admin" || p["email"] != "admin@alpha.test" {
		t.Errorf("/me principal = %v", p)
	}

	// Tenant admin creates a dispatcher; dispatcher cannot administer users.
	rec = call(t, h, http.MethodPost, "/v1/users", alphaToken, map[string]string{
		"email": "dispatch@alpha.test", "password": secondPassword, "role": "dispatcher",
	}, nil)
	body = mustStatus(t, rec, http.StatusCreated)
	dispatcher := body["user"].(map[string]any)
	dispatcherID := dispatcher["id"].(string)
	if dispatcher["tenant_id"] != alphaTenantID {
		t.Errorf("created user tenant = %v, want %s", dispatcher["tenant_id"], alphaTenantID)
	}
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": "dispatch@alpha.test", "password": secondPassword,
	}, nil)
	dispatcherToken := mustStatus(t, rec, http.StatusOK)["token"].(string)

	wantErr(t, call(t, h, http.MethodGet, "/v1/users", dispatcherToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodPost, "/v1/users", dispatcherToken, map[string]string{
		"email": "x@alpha.test", "password": secondPassword, "role": "read_only",
	}, nil), http.StatusForbidden, "FORBIDDEN")
	wantErr(t, call(t, h, http.MethodGet, "/v1/platform/tenants", dispatcherToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")

	// Role changes are read live from the database, not baked into the token.
	rec = call(t, h, http.MethodPatch, "/v1/users/"+dispatcherID, alphaToken, map[string]any{
		"role": "read_only",
	}, nil)
	mustStatus(t, rec, http.StatusOK)
	me = mustStatus(t, call(t, h, http.MethodGet, "/v1/me", dispatcherToken, nil, nil), http.StatusOK)
	if got := me["principal"].(map[string]any)["role"]; got != "read_only" {
		t.Errorf("role after PATCH = %v, want read_only without re-login", got)
	}

	// A tenant admin cannot change their own role/status (avoids lock-out).
	rec = call(t, h, http.MethodPatch, "/v1/users/"+alphaAdminID, alphaToken, map[string]any{
		"status": "deactivated",
	}, nil)
	wantErr(t, rec, http.StatusConflict, "CANNOT_MODIFY_SELF")

	// Deactivation revokes the user's sessions immediately and blocks login.
	rec = call(t, h, http.MethodPatch, "/v1/users/"+dispatcherID, alphaToken, map[string]any{
		"status": "deactivated",
	}, nil)
	mustStatus(t, rec, http.StatusOK)
	wantErr(t, call(t, h, http.MethodGet, "/v1/me", dispatcherToken, nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": "dispatch@alpha.test", "password": secondPassword,
	}, nil)
	wantErr(t, rec, http.StatusForbidden, "USER_DEACTIVATED")

	// Logout revokes the presented session.
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": "admin@alpha.test", "password": userPassword,
	}, nil)
	tempToken := mustStatus(t, rec, http.StatusOK)["token"].(string)
	mustStatus(t, call(t, h, http.MethodPost, "/v1/auth/logout", tempToken, nil, nil), http.StatusNoContent)
	wantErr(t, call(t, h, http.MethodGet, "/v1/me", tempToken, nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")

	// Cross-tenant isolation on application queries: beta sees only its own users
	// and cannot address alpha's user ids.
	beta := onboardTenant(t, h, platformToken, "beta")
	users := mustStatus(t, call(t, h, http.MethodGet, "/v1/users", beta.adminToken, nil, nil), http.StatusOK)["users"].([]any)
	if len(users) != 1 {
		t.Fatalf("beta sees %d users, want only its own 1", len(users))
	}
	if users[0].(map[string]any)["tenant_id"] != beta.tenantID {
		t.Error("beta listed a user outside its tenant")
	}
	rec = call(t, h, http.MethodPatch, "/v1/users/"+alphaAdminID, beta.adminToken, map[string]any{
		"role": "read_only",
	}, nil)
	wantErr(t, rec, http.StatusNotFound, "USER_NOT_FOUND")

	// Platform listing exposes metadata only, and platform audit has no payloads.
	tenants := mustStatus(t, call(t, h, http.MethodGet, "/v1/platform/tenants", platformToken, nil, nil), http.StatusOK)["tenants"].([]any)
	if len(tenants) != 2 {
		t.Errorf("platform tenant count = %d, want 2", len(tenants))
	}
	audit := mustStatus(t, call(t, h, http.MethodGet, "/v1/platform/audit-events", platformToken, nil, nil), http.StatusOK)["audit_events"].([]any)
	if len(audit) == 0 {
		t.Fatal("platform audit returned no events")
	}
	first := audit[0].(map[string]any)
	if _, leaked := first["before"]; leaked {
		t.Error("platform audit leaked a before payload")
	}
	if _, leaked := first["after"]; leaked {
		t.Error("platform audit leaked an after payload")
	}
}

func TestSuspendTenantRevokesSessionsImmediately(t *testing.T) {
	h, _ := integrationServer(t)
	platformToken := platformLogin(t, h)
	alpha := onboardTenant(t, h, platformToken, "alpha")

	mustStatus(t, call(t, h, http.MethodPost, "/v1/platform/tenants/"+alpha.tenantID+"/suspend",
		platformToken, nil, nil), http.StatusOK)

	// Both the activation session and any later login are dead immediately.
	wantErr(t, call(t, h, http.MethodGet, "/v1/me", alpha.adminToken, nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	rec := call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": alpha.email, "password": userPassword,
	}, nil)
	wantErr(t, rec, http.StatusForbidden, "TENANT_SUSPENDED")

	// Suspending twice is a conflict; unknown tenant is 404.
	wantErr(t, call(t, h, http.MethodPost, "/v1/platform/tenants/"+alpha.tenantID+"/suspend",
		platformToken, nil, nil), http.StatusConflict, "TENANT_ALREADY_SUSPENDED")
	wantErr(t, call(t, h, http.MethodPost, "/v1/platform/tenants/00000000-0000-0000-0000-000000000000/suspend",
		platformToken, nil, nil), http.StatusNotFound, "TENANT_NOT_FOUND")

	// Tenant row and user row are retained, status is suspended.
	tenants := mustStatus(t, call(t, h, http.MethodGet, "/v1/platform/tenants", platformToken, nil, nil), http.StatusOK)["tenants"].([]any)
	if len(tenants) != 1 || tenants[0].(map[string]any)["status"] != "suspended" {
		t.Errorf("tenants after suspend = %v", tenants)
	}
}

func TestRowLevelSecurityIsolation(t *testing.T) {
	_, pool := integrationServer(t)
	ctx := context.Background()

	// Use the service layer directly to create two tenants.
	platform := auth.Principal{Kind: auth.KindPlatform, UserID: "00000000-0000-0000-0000-000000000001"}
	authSvc := &auth.Service{Pool: pool}
	svc := identity.NewService(pool, authSvc)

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

	roleName := fmt.Sprintf("orbit_rls_%d", os.Getpid())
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

	// As the unprivileged role: no tenant context sees zero users.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+quotedRole); err != nil {
		t.Fatalf("set role: %v", err)
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.users`).Scan(&count); err != nil {
		t.Fatalf("count without tenant: %v", err)
	}
	if count != 0 {
		t.Fatalf("unprivileged role without app.tenant_id saw %d users, want 0", count)
	}

	// With alpha's tenant context it sees only alpha's user...
	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, alpha.Tenant.ID); err != nil {
		t.Fatalf("set tenant: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.users`).Scan(&count); err != nil {
		t.Fatalf("count with tenant: %v", err)
	}
	if count != 1 {
		t.Fatalf("alpha context saw %d users, want 1", count)
	}
	var seenTenant string
	if err := tx.QueryRow(ctx, `SELECT tenant_id::text FROM core.users LIMIT 1`).Scan(&seenTenant); err != nil {
		t.Fatalf("select user tenant: %v", err)
	}
	if seenTenant != alpha.Tenant.ID {
		t.Errorf("alpha context saw user from tenant %s, want %s", seenTenant, alpha.Tenant.ID)
	}
	// ...and cannot write a row for beta even though the id is valid.
	_, err = tx.Exec(ctx, `
		INSERT INTO core.users (tenant_id, email, password_hash, role)
		VALUES ($1, 'intruder@beta.test', '', 'tenant_admin')`, beta.Tenant.ID)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant INSERT error = %v, want an RLS policy violation", err)
	}
}
