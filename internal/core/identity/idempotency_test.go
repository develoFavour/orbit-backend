package identity_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"testing"
)

func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		t.Fatalf("unmarshal first response: %v", err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		t.Fatalf("unmarshal second response: %v", err)
	}
	return reflect.DeepEqual(av, bv)
}

func TestIdentityIdempotency(t *testing.T) {
	h, pool := integrationServer(t)
	ctx := context.Background()
	platformToken := platformLogin(t, h)
	alpha := onboardTenant(t, h, platformToken, "alpha")

	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("count query failed: %v", err)
		}
		return n
	}

	// One-time-secret and session-token routes refuse an idempotency key rather
	// than persisting the plaintext response.
	wantErr(t, call(t, h, http.MethodPost, "/v1/platform/tenants", platformToken, map[string]string{
		"slug": "bravo", "name": "Bravo", "country": "NG", "currency": "NGN",
		"admin_email": "admin@bravo.test",
	}, map[string]string{"Idempotency-Key": "onboard-1"}),
		http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED")
	if got := count(`SELECT count(*) FROM core.tenants`); got != 1 {
		t.Errorf("tenant count after refused onboarding = %d, want 1", got)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": "alpha", "email": alpha.email, "password": userPassword,
	}, map[string]string{"Idempotency-Key": "login-1"}),
		http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED")
	wantErr(t, call(t, h, http.MethodPost, "/v1/platform/auth/login", "", map[string]string{
		"email": platformEmail, "password": platformPassword,
	}, map[string]string{"Idempotency-Key": "platform-login-1"}),
		http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED")

	// User creation replays the stored response and writes once.
	createKey := map[string]string{"Idempotency-Key": "create-user-1"}
	payload := map[string]string{
		"email": "ops@alpha.test", "password": secondPassword, "role": "dispatcher",
	}
	first := call(t, h, http.MethodPost, "/v1/users", alpha.adminToken, payload, createKey)
	created := mustStatus(t, first, http.StatusCreated)
	userID := created["user"].(map[string]any)["id"].(string)
	replay := call(t, h, http.MethodPost, "/v1/users", alpha.adminToken, payload, createKey)
	mustStatus(t, replay, http.StatusCreated)
	if !jsonEqual(t, first.Body.Bytes(), replay.Body.Bytes()) {
		t.Errorf("user create replay differs:\nfirst:  %s\nreplay: %s", first.Body.Bytes(), replay.Body.Bytes())
	}
	if got := count(`SELECT count(*) FROM core.users WHERE tenant_id = $1`, alpha.tenantID); got != 2 {
		t.Errorf("user count after replay = %d, want 2 (admin + created)", got)
	}
	if got := count(`
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'user.created'`, alpha.tenantID); got != 1 {
		t.Errorf("user.created audit count after replay = %d, want 1", got)
	}

	// Same key with a different body or route is a conflict.
	wantErr(t, call(t, h, http.MethodPost, "/v1/users", alpha.adminToken, map[string]string{
		"email": "other@alpha.test", "password": secondPassword, "role": "read_only",
	}, createKey), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")
	if got := count(`SELECT count(*) FROM core.users WHERE tenant_id = $1`, alpha.tenantID); got != 2 {
		t.Errorf("user count after key conflict = %d, want 2", got)
	}

	// User updates replay the stored response without reapplying it.
	updateKey := map[string]string{"Idempotency-Key": "update-user-1"}
	upd1 := call(t, h, http.MethodPatch, "/v1/users/"+userID, alpha.adminToken,
		map[string]string{"role": "read_only"}, updateKey)
	mustStatus(t, upd1, http.StatusOK)
	mustStatus(t, call(t, h, http.MethodPatch, "/v1/users/"+userID, alpha.adminToken,
		map[string]string{"role": "dispatcher"}, nil), http.StatusOK)
	updReplay := call(t, h, http.MethodPatch, "/v1/users/"+userID, alpha.adminToken,
		map[string]string{"role": "read_only"}, updateKey)
	mustStatus(t, updReplay, http.StatusOK)
	if !jsonEqual(t, upd1.Body.Bytes(), updReplay.Body.Bytes()) {
		t.Errorf("user update replay differs:\nfirst:  %s\nreplay: %s", upd1.Body.Bytes(), updReplay.Body.Bytes())
	}
	var liveRole string
	if err := pool.QueryRow(ctx, `SELECT role FROM core.users WHERE id = $1`, userID).Scan(&liveRole); err != nil {
		t.Fatalf("read live role: %v", err)
	}
	if liveRole != "dispatcher" {
		t.Errorf("role after replay = %q, want dispatcher (replay must not reapply)", liveRole)
	}
	if got := count(`
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'user.updated'`, alpha.tenantID); got != 2 {
		t.Errorf("user.updated audit count = %d, want 2", got)
	}

	// Suspension replays its stored 200 response for the same key; a new key
	// still gets the real 409 already-suspended outcome.
	suspendKey := map[string]string{"Idempotency-Key": "suspend-alpha-1"}
	suspendPath := "/v1/platform/tenants/" + alpha.tenantID + "/suspend"
	s1 := call(t, h, http.MethodPost, suspendPath, platformToken, nil, suspendKey)
	mustStatus(t, s1, http.StatusOK)
	s2 := call(t, h, http.MethodPost, suspendPath, platformToken, nil, suspendKey)
	mustStatus(t, s2, http.StatusOK)
	if !jsonEqual(t, s1.Body.Bytes(), s2.Body.Bytes()) {
		t.Errorf("suspend replay differs:\nfirst:  %s\nreplay: %s", s1.Body.Bytes(), s2.Body.Bytes())
	}
	if got := count(`
		SELECT count(*) FROM core.audit_events
		 WHERE subject_id = $1 AND action = 'tenant.suspended'`, alpha.tenantID); got != 1 {
		t.Errorf("tenant.suspended audit count after replay = %d, want 1", got)
	}
	wantErr(t, call(t, h, http.MethodPost, suspendPath, platformToken, nil,
		map[string]string{"Idempotency-Key": "suspend-alpha-2"}),
		http.StatusConflict, "TENANT_ALREADY_SUSPENDED")
}
