package identity_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/identity"
	"github.com/develoFavour/orbit-backend/internal/mail"
	"github.com/develoFavour/orbit-backend/internal/ratelimit"
)

type fakeMailer struct {
	mu   sync.Mutex
	sent []mail.Message
	fail bool
}

func (f *fakeMailer) Send(_ context.Context, m mail.Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("fake mail provider unavailable")
	}
	f.sent = append(f.sent, m)
	return nil
}

func (f *fakeMailer) setFail(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = fail
}

func (f *fakeMailer) messages() []mail.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]mail.Message, len(f.sent))
	copy(out, f.sent)
	return out
}

func (f *fakeMailer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent)
}

func (f *fakeMailer) last(t *testing.T) mail.Message {
	t.Helper()
	msgs := f.messages()
	if len(msgs) == 0 {
		t.Fatal("no verification email was sent")
	}
	return msgs[len(msgs)-1]
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newOnboardingEnv(t *testing.T, configure func(*identity.Service)) (*testEnv, *fakeMailer, *testClock) {
	t.Helper()
	mailer := &fakeMailer{}
	clock := &testClock{now: time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)}
	env := newTestEnv(t,
		identity.WithMailer(mailer),
		identity.WithAppURL("https://app.orbit.test/"),
		identity.WithTermsVersion("v1"),
		identity.WithLogger(testLogger()),
	)
	env.svc.Now = clock.Now
	if configure != nil {
		configure(env.svc)
	}
	return env, mailer, clock
}

var verificationTokenPattern = regexp.MustCompile(`token=([A-Za-z0-9_-]+)`)

func tokenFromMessage(t *testing.T, m mail.Message) string {
	t.Helper()
	match := verificationTokenPattern.FindStringSubmatch(m.Text)
	if len(match) != 2 || len(match[1]) < 32 {
		t.Fatalf("verification email has no plausible token in text: %q", m.Text)
	}
	if !strings.Contains(m.HTML, "https://app.orbit.test/verify-email?token="+match[1]) {
		t.Errorf("verification HTML does not contain the link: %s", m.HTML)
	}
	return match[1]
}

func signupBody(email, company string) map[string]any {
	return map[string]any{
		"email":        email,
		"password":     userPassword,
		"company_name": company,
		"country":      "NG",
		"accept_terms": true,
	}
}

func doSignup(t *testing.T, h http.Handler, body map[string]any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/v1/onboarding/signup", "", body, headers)
}

func doResend(t *testing.T, h http.Handler, slug, email string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/v1/onboarding/resend-verification", "", map[string]string{
		"tenant_slug": slug, "email": email,
	}, nil)
}

func doVerify(t *testing.T, h http.Handler, token string) *httptest.ResponseRecorder {
	t.Helper()
	return call(t, h, http.MethodPost, "/v1/onboarding/verify-email", "", map[string]string{
		"token": token,
	}, nil)
}

func countRows(t *testing.T, env *testEnv, query string, args ...any) int {
	t.Helper()
	var n int
	if err := env.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count query failed: %v", err)
	}
	return n
}

func TestOnboardingLifecycle(t *testing.T) {
	env, mailer, _ := newOnboardingEnv(t, nil)
	h := env.handler
	ctx := context.Background()

	// Validation failures create nothing and send nothing.
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "a@example.test", "password": userPassword, "company_name": "Acme", "country": "NG",
		"accept_terms": false,
	}, nil), http.StatusBadRequest, "TERMS_NOT_ACCEPTED")
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "not-an-email", "password": userPassword, "company_name": "Acme", "country": "NG",
		"accept_terms": true,
	}, nil), http.StatusBadRequest, "INVALID_EMAIL")
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "a@example.test", "password": "short", "company_name": "Acme", "country": "NG",
		"accept_terms": true,
	}, nil), http.StatusBadRequest, "WEAK_PASSWORD")
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "a@example.test", "password": userPassword, "company_name": "  ", "country": "NG",
		"accept_terms": true,
	}, nil), http.StatusBadRequest, "INVALID_NAME")
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "a@example.test", "password": userPassword, "company_name": "Acme", "country": "NGA",
		"accept_terms": true,
	}, nil), http.StatusBadRequest, "INVALID_COUNTRY")
	wantErr(t, doSignup(t, h, map[string]any{
		"email": "a@example.test", "password": userPassword, "company_name": "Acme", "country": "NG",
		"slug": "x", "accept_terms": true,
	}, nil), http.StatusBadRequest, "INVALID_SLUG")
	// Public onboarding routes refuse Idempotency-Key (no tenant context yet).
	wantErr(t, doSignup(t, h, signupBody("a@example.test", "Acme"), map[string]string{
		"Idempotency-Key": "signup-1",
	}), http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED")
	if got := countRows(t, env, `SELECT count(*) FROM core.tenants`); got != 0 {
		t.Fatalf("tenants created by invalid signups = %d, want 0", got)
	}
	if mailer.count() != 0 {
		t.Fatalf("emails sent by invalid signups = %d, want 0", mailer.count())
	}

	// Successful signup: pending tenant, invited admin, hashed single-use token.
	rec := doSignup(t, h, signupBody("Founder@KanoExpress.test", "Kano Express Logistics"), nil)
	body := mustStatus(t, rec, http.StatusCreated)
	tenant := body["tenant"].(map[string]any)
	tenantID := tenant["id"].(string)
	slug := tenant["slug"].(string)
	if slug != "kano-express-logistics" {
		t.Errorf("generated slug = %q, want kano-express-logistics", slug)
	}
	if tenant["status"] != "pending_verification" || tenant["country"] != "NG" || tenant["currency"] != "NGN" {
		t.Errorf("signup tenant = %v", tenant)
	}
	if msg, _ := body["message"].(string); msg == "" {
		t.Error("signup response has no message")
	}
	if _, leaked := body["token"]; leaked {
		t.Error("signup response leaked a token field")
	}
	if _, leaked := body["verification_token"]; leaked {
		t.Error("signup response leaked a verification_token field")
	}
	if mailer.count() != 1 {
		t.Fatalf("signup emails sent = %d, want 1", mailer.count())
	}
	firstMsg := mailer.last(t)
	if firstMsg.To != "founder@kanoexpress.test" || firstMsg.Subject != "Verify your ORBIT email" {
		t.Errorf("verification message = to %q subject %q", firstMsg.To, firstMsg.Subject)
	}
	if !strings.Contains(firstMsg.Text, "Kano Express Logistics") || !strings.Contains(firstMsg.Text, "24 hours") {
		t.Errorf("verification text missing company or expiry: %q", firstMsg.Text)
	}
	token1 := tokenFromMessage(t, firstMsg)
	if strings.Contains(rec.Body.String(), token1) {
		t.Error("signup response body contains the plaintext verification token")
	}

	var status string
	var termsAt time.Time
	var termsVersion string
	var verifiedAt *time.Time
	if err := env.pool.QueryRow(ctx, `
		SELECT status, terms_accepted_at, terms_version, verified_at
		  FROM core.tenants WHERE id = $1`, tenantID,
	).Scan(&status, &termsAt, &termsVersion, &verifiedAt); err != nil {
		t.Fatalf("read tenant: %v", err)
	}
	if status != "pending_verification" || termsVersion != "v1" || termsAt.IsZero() || verifiedAt != nil {
		t.Errorf("pending tenant row: status=%q terms=%q/%v verified=%v", status, termsVersion, termsAt, verifiedAt)
	}

	var adminID, adminStatus, adminHash string
	var emailVerifiedAt *time.Time
	if err := env.pool.QueryRow(ctx, `
		SELECT id::text, status, password_hash, email_verified_at
		  FROM core.users WHERE tenant_id = $1 AND email = 'founder@kanoexpress.test'`, tenantID,
	).Scan(&adminID, &adminStatus, &adminHash, &emailVerifiedAt); err != nil {
		t.Fatalf("read admin: %v", err)
	}
	if adminStatus != "invited" || !strings.HasPrefix(adminHash, "$argon2id$") || emailVerifiedAt != nil {
		t.Errorf("pending admin row: status=%q hash=%q verified=%v", adminStatus, adminHash[:min(12, len(adminHash))], emailVerifiedAt)
	}

	var storedHash []byte
	var tokenExpires time.Time
	var consumedAt, supersededAt *time.Time
	if err := env.pool.QueryRow(ctx, `
		SELECT token_hash, expires_at, consumed_at, superseded_at
		  FROM core.email_verifications WHERE tenant_id = $1 AND user_id = $2`, tenantID, adminID,
	).Scan(&storedHash, &tokenExpires, &consumedAt, &supersededAt); err != nil {
		t.Fatalf("read verification row: %v", err)
	}
	if string(storedHash) == token1 || !bytes.Equal(storedHash, auth.HashToken(token1)) {
		t.Error("stored verification token_hash is not the SHA-256 of the emailed token")
	}
	if consumedAt != nil || supersededAt != nil {
		t.Errorf("fresh verification token consumed=%v superseded=%v", consumedAt, supersededAt)
	}
	if d := tokenExpires.Sub(termsAt); d != identity.VerificationTTL {
		t.Errorf("verification expiry - creation = %v, want %v", d, identity.VerificationTTL)
	}

	// Platform admin sees metadata of the pending tenant.
	platformToken := platformLogin(t, h)
	tenants := mustStatus(t, call(t, h, http.MethodGet, "/v1/platform/tenants", platformToken, nil, nil),
		http.StatusOK)["tenants"].([]any)
	if len(tenants) != 1 || tenants[0].(map[string]any)["status"] != "pending_verification" {
		t.Errorf("platform tenant list during pending signup = %v", tenants)
	}
	wantErr(t, call(t, h, http.MethodGet, "/v1/onboarding", platformToken, nil, nil),
		http.StatusForbidden, "FORBIDDEN")

	// Correct password before verification gives the pending message; a wrong
	// password is still just invalid credentials.
	wantErr(t, call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": slug, "email": "founder@kanoexpress.test", "password": "wrong-long-password",
	}, nil), http.StatusUnauthorized, "INVALID_CREDENTIALS")
	wantErr(t, call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": slug, "email": "founder@kanoexpress.test", "password": userPassword,
	}, nil), http.StatusForbidden, "TENANT_PENDING_VERIFICATION")

	// Verification: wrong/empty token fails; the emailed token activates.
	wantErr(t, doVerify(t, h, "not-a-token"), http.StatusBadRequest, "INVALID_VERIFICATION")
	wantErr(t, doVerify(t, h, ""), http.StatusBadRequest, "INVALID_VERIFICATION")
	rec = doVerify(t, h, token1)
	body = mustStatus(t, rec, http.StatusOK)
	if body["verified"] != true || body["tenant"].(map[string]any)["status"] != "active" {
		t.Errorf("verify response = %v", body)
	}
	if _, leaked := body["token"]; leaked {
		t.Error("verify response must not open a session automatically")
	}
	// Single use.
	wantErr(t, doVerify(t, h, token1), http.StatusBadRequest, "INVALID_VERIFICATION")

	if err := env.pool.QueryRow(ctx, `
		SELECT status, verified_at FROM core.tenants WHERE id = $1`, tenantID,
	).Scan(&status, &verifiedAt); err != nil {
		t.Fatalf("read verified tenant: %v", err)
	}
	if status != "active" || verifiedAt == nil {
		t.Errorf("verified tenant status=%q verified_at=%v", status, verifiedAt)
	}
	if err := env.pool.QueryRow(ctx, `
		SELECT status, email_verified_at FROM core.users WHERE id = $1`, adminID,
	).Scan(&adminStatus, &emailVerifiedAt); err != nil {
		t.Fatalf("read verified user: %v", err)
	}
	if adminStatus != "active" || emailVerifiedAt == nil {
		t.Errorf("verified admin status=%q email_verified_at=%v", adminStatus, emailVerifiedAt)
	}
	if err := env.pool.QueryRow(ctx, `
		SELECT consumed_at FROM core.email_verifications
		 WHERE token_hash = $1`, auth.HashToken(token1),
	).Scan(&consumedAt); err != nil {
		t.Fatalf("read consumed verification: %v", err)
	}
	if consumedAt == nil {
		t.Error("verification token was not marked consumed")
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action IN ('user.email_verified', 'tenant.activated')`, tenantID); got != 2 {
		t.Errorf("activation audit rows = %d, want 2", got)
	}

	// Sign in now works.
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": slug, "email": "founder@kanoexpress.test", "password": userPassword,
	}, nil)
	login := mustStatus(t, rec, http.StatusOK)
	adminToken := login["token"].(string)
	p := login["principal"].(map[string]any)
	if p["tenant_id"] != tenantID || p["role"] != "tenant_admin" {
		t.Errorf("login principal = %v", p)
	}

	// Onboarding state starts incomplete with an empty checklist.
	wantErr(t, call(t, h, http.MethodGet, "/v1/onboarding", "", nil, nil),
		http.StatusUnauthorized, "UNAUTHENTICATED")
	view := mustStatus(t, call(t, h, http.MethodGet, "/v1/onboarding", adminToken, nil, nil), http.StatusOK)
	if view["profile_complete"] != false {
		t.Errorf("profile_complete at start = %v", view["profile_complete"])
	}
	profile := view["profile"].(map[string]any)
	if profile["tenant_id"] != tenantID || profile["slug"] != slug ||
		profile["timezone"] != "Africa/Lagos" || profile["full_name"] != "" {
		t.Errorf("initial profile = %v", profile)
	}
	for _, key := range []string{"company_type", "business_phone", "city", "state", "legal_name", "fleet_size_band"} {
		if profile[key] != nil {
			t.Errorf("initial profile %s = %v, want null", key, profile[key])
		}
	}
	checklist := view["checklist"].([]any)
	if len(checklist) != 4 {
		t.Fatalf("checklist length = %d, want 4", len(checklist))
	}
	for _, raw := range checklist {
		item := raw.(map[string]any)
		if item["done"] != false {
			t.Errorf("checklist item %v should not be done yet", item)
		}
		if item["method"] != "POST" || item["path"] == "" || item["label"] == "" || item["key"] == "" {
			t.Errorf("checklist item shape = %v", item)
		}
	}

	// A dispatcher cannot update the company profile.
	rec = call(t, h, http.MethodPost, "/v1/users", adminToken, map[string]string{
		"email": "dispatch@kanoexpress.test", "password": secondPassword, "role": "dispatcher",
	}, nil)
	dispatcherID := mustStatus(t, rec, http.StatusCreated)["user"].(map[string]any)["id"].(string)
	rec = call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": slug, "email": "dispatch@kanoexpress.test", "password": secondPassword,
	}, nil)
	dispatcherToken := mustStatus(t, rec, http.StatusOK)["token"].(string)
	wantErr(t, call(t, h, http.MethodPatch, "/v1/onboarding/profile", dispatcherToken,
		map[string]any{"full_name": "Not Allowed"}, nil), http.StatusForbidden, "FORBIDDEN")

	// Validation on profile patches.
	for _, tc := range []struct {
		body map[string]any
		code string
	}{
		{map[string]any{}, "VALIDATION"},
		{map[string]any{"full_name": ""}, "INVALID_FULL_NAME"},
		{map[string]any{"company_type": "courier"}, "INVALID_COMPANY_TYPE"},
		{map[string]any{"business_phone": "call me"}, "INVALID_PHONE"},
		{map[string]any{"business_phone": "12345"}, "INVALID_PHONE"},
		{map[string]any{"city": ""}, "INVALID_CITY"},
		{map[string]any{"state": ""}, "INVALID_STATE"},
		{map[string]any{"timezone": "Mars/Olympus"}, "INVALID_TIMEZONE"},
		{map[string]any{"fleet_size_band": "999"}, "INVALID_FLEET_SIZE_BAND"},
		{map[string]any{"legal_name": strings.Repeat("x", 201)}, "INVALID_LEGAL_NAME"},
	} {
		wantErr(t, call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken, tc.body, nil),
			http.StatusBadRequest, tc.code)
	}

	// Progressive update: name first, profile still incomplete.
	view = mustStatus(t, call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken,
		map[string]any{"full_name": "Ada Obi"}, nil), http.StatusOK)
	profile = view["profile"].(map[string]any)
	if profile["full_name"] != "Ada Obi" || view["profile_complete"] != false {
		t.Errorf("after name patch: profile=%v complete=%v", profile, view["profile_complete"])
	}

	// Required profile fields complete the profile; Idempotency-Key replays.
	fullPatch := map[string]any{
		"company_type":    "fleet_operator",
		"business_phone":  "+234 801 234 5678",
		"city":            "Lagos",
		"state":           "Lagos",
		"timezone":        "Africa/Lagos",
		"legal_name":      "Kano Express Ltd",
		"fleet_size_band": "21-100",
	}
	idemHeader := map[string]string{"Idempotency-Key": "profile-update-1"}
	rec = call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken, fullPatch, idemHeader)
	view = mustStatus(t, rec, http.StatusOK)
	if view["profile_complete"] != true {
		t.Errorf("profile_complete after required fields = %v", view["profile_complete"])
	}
	profile = view["profile"].(map[string]any)
	if profile["company_type"] != "fleet_operator" || profile["business_phone"] != "+234 801 234 5678" ||
		profile["city"] != "Lagos" || profile["state"] != "Lagos" || profile["timezone"] != "Africa/Lagos" ||
		profile["legal_name"] != "Kano Express Ltd" || profile["fleet_size_band"] != "21-100" {
		t.Errorf("completed profile = %v", profile)
	}
	replay := call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken, fullPatch, idemHeader)
	mustStatus(t, replay, http.StatusOK)
	if !jsonEqual(t, rec.Body.Bytes(), replay.Body.Bytes()) {
		t.Errorf("profile replay differs:\nfirst:  %s\nreplay: %s", rec.Body.Bytes(), replay.Body.Bytes())
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id = $1 AND action = 'tenant.profile_updated'`, tenantID); got != 2 {
		t.Errorf("profile_updated audit rows = %d, want 2 (name patch + full patch, not replay)", got)
	}
	wantErr(t, call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken,
		map[string]any{"city": "Abuja"}, idemHeader), http.StatusConflict, "IDEMPOTENCY_KEY_REUSED")

	// Optional fields can be cleared without making the profile incomplete.
	view = mustStatus(t, call(t, h, http.MethodPatch, "/v1/onboarding/profile", adminToken,
		map[string]any{"legal_name": "", "fleet_size_band": ""}, nil), http.StatusOK)
	profile = view["profile"].(map[string]any)
	if profile["legal_name"] != nil || profile["fleet_size_band"] != nil || view["profile_complete"] != true {
		t.Errorf("after clearing optional fields: profile=%v complete=%v", profile, view["profile_complete"])
	}
	var foundName string
	if err := env.pool.QueryRow(ctx, `SELECT full_name FROM core.users WHERE id = $1`, adminID).Scan(&foundName); err != nil {
		t.Fatalf("read full_name: %v", err)
	}
	if foundName != "Ada Obi" {
		t.Errorf("stored full_name = %q, want Ada Obi", foundName)
	}

	// The checklist is derived live from real rows.
	findItem := func(key string) map[string]any {
		t.Helper()
		v := mustStatus(t, call(t, h, http.MethodGet, "/v1/onboarding", adminToken, nil, nil), http.StatusOK)
		for _, raw := range v["checklist"].([]any) {
			item := raw.(map[string]any)
			if item["key"] == key {
				return item
			}
		}
		t.Fatalf("checklist item %q not found", key)
		return nil
	}
	if findItem("invite_team_member")["done"] != true {
		t.Error("invite_team_member should be done after creating the dispatcher")
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
		VALUES ($1, 'LAG-001', 'truck', 1500)`, tenantID); err != nil {
		t.Fatalf("insert vehicle: %v", err)
	}
	if findItem("add_vehicle")["done"] != true || findItem("add_driver")["done"] != false {
		t.Error("vehicle/driver checklist did not reflect the vehicle insert")
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO core.drivers (tenant_id, name, phone)
		VALUES ($1, 'Driver One', '+2348012345678')`, tenantID); err != nil {
		t.Fatalf("insert driver: %v", err)
	}
	start := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO core.deliveries
		    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
		     consignee_name, consignee_phone, declared_value_minor, currency)
		VALUES ($1, 'Lagos', 'Abuja', $2, $3, 'Consignee', '+2348012345678', 100000, 'NGN')`,
		tenantID, start, start.Add(2*time.Hour)); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}
	for _, key := range []string{"add_vehicle", "add_driver", "invite_team_member", "create_delivery"} {
		if findItem(key)["done"] != true {
			t.Errorf("checklist item %q should be done", key)
		}
	}
	// Deactivating the only teammate makes that derived step open again.
	mustStatus(t, call(t, h, http.MethodPatch, "/v1/users/"+dispatcherID, adminToken,
		map[string]any{"status": "deactivated"}, nil), http.StatusOK)
	if findItem("invite_team_member")["done"] != false {
		t.Error("invite_team_member should be open when the only teammate is deactivated")
	}
}

func TestOnboardingSlugGenerationConflictAndRace(t *testing.T) {
	env, mailer, _ := newOnboardingEnv(t, nil)
	h := env.handler

	// Explicit slug is trimmed and lower-cased, then reserved.
	rec := call(t, h, http.MethodPost, "/v1/onboarding/signup", "", map[string]any{
		"email": "one@acme.test", "password": userPassword, "company_name": "Acme Logistics",
		"country": "NG", "slug": "  Acme-Logistics  ", "accept_terms": true,
	}, nil)
	body := mustStatus(t, rec, http.StatusCreated)
	if slug := body["tenant"].(map[string]any)["slug"]; slug != "acme-logistics" {
		t.Errorf("explicit slug = %v, want acme-logistics", slug)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/onboarding/signup", "", map[string]any{
		"email": "two@acme.test", "password": userPassword, "company_name": "Another Acme",
		"country": "NG", "slug": "acme-logistics", "accept_terms": true,
	}, nil), http.StatusConflict, "TENANT_SLUG_TAKEN")
	if mailer.count() != 1 {
		t.Fatalf("duplicate slug sent an email; count = %d", mailer.count())
	}

	// Generated slugs avoid an existing name deterministically.
	for i, want := range []string{"kano-express", "kano-express-2", "kano-express-3"} {
		rec = doSignup(t, h, signupBody(fmt.Sprintf("owner%d@kano.test", i), "Kano Express"), nil)
		body = mustStatus(t, rec, http.StatusCreated)
		if got := body["tenant"].(map[string]any)["slug"]; got != want {
			t.Errorf("generated slug #%d = %v, want %s", i, got, want)
		}
	}

	// A company name with no usable characters falls back to a valid slug;
	// long names are truncated to the 40-character limit.
	validSlug := regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)
	for _, tc := range []struct{ company, prefix string }{
		{"!!!", "logistics"},
		{"A Very Long Company Name That Exceeds Forty Characters In Total", "a-very-long-company-name-that-exceeds"},
		{"Café & Co.", "caf-co"},
	} {
		body = mustStatus(t, doSignup(t, h, signupBody("long@example.test", tc.company), nil), http.StatusCreated)
		got := body["tenant"].(map[string]any)["slug"].(string)
		if !validSlug.MatchString(got) || !strings.HasPrefix(got, tc.prefix) {
			t.Errorf("slug for %q = %q, want valid prefix %q", tc.company, got, tc.prefix)
		}
	}

	// Concurrent signups with the same company name all succeed with distinct
	// slugs: the unique index decides each race, the loser retries the next
	// candidate.
	const workers = 4
	type result struct {
		status int
		slug   string
		body   string
	}
	results := make(chan result, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		payload, err := json.Marshal(signupBody(fmt.Sprintf("racer%d@race.test", i), "Race Logistics"))
		if err != nil {
			t.Fatalf("marshal race payload: %v", err)
		}
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/onboarding/signup", bytes.NewReader(payload))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			slug := ""
			if t, ok := out["tenant"].(map[string]any); ok {
				slug, _ = t["slug"].(string)
			}
			results <- result{status: rec.Code, slug: slug, body: rec.Body.String()}
		}(payload)
	}
	wg.Wait()
	close(results)
	seen := map[string]bool{}
	for res := range results {
		if res.status != http.StatusCreated {
			t.Fatalf("concurrent signup status = %d, body: %s", res.status, res.body)
		}
		if !validSlug.MatchString(res.slug) || !strings.HasPrefix(res.slug, "race-logistics") {
			t.Errorf("concurrent signup slug = %q", res.slug)
		}
		if seen[res.slug] {
			t.Errorf("duplicate slug %q from concurrent signups", res.slug)
		}
		seen[res.slug] = true
	}
	if len(seen) != workers {
		t.Errorf("unique concurrent slugs = %d, want %d", len(seen), workers)
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.tenants WHERE slug LIKE 'race-logistics%'`); got != workers {
		t.Errorf("race tenants = %d, want %d", got, workers)
	}
}

func TestOnboardingResendCooldownExpiryAndCap(t *testing.T) {
	env, mailer, clock := newOnboardingEnv(t, nil)
	h := env.handler

	body := mustStatus(t, doSignup(t, h, signupBody("alice@example.test", "Alpha Freight"), nil), http.StatusCreated)
	slug := body["tenant"].(map[string]any)["slug"].(string)
	tenantID := body["tenant"].(map[string]any)["id"].(string)
	token1 := tokenFromMessage(t, mailer.last(t))

	// Immediate resend is inside the per-user cooldown: accepted generically,
	// but no second email and no new token.
	rec := doResend(t, h, slug, "alice@example.test")
	msg := mustStatus(t, rec, http.StatusAccepted)
	if msg["message"] == nil {
		t.Error("resend response has no message")
	}
	if mailer.count() != 1 {
		t.Fatalf("resend during cooldown sent an email; count=%d", mailer.count())
	}
	clock.Advance(30 * time.Second)
	mustStatus(t, doResend(t, h, slug, "alice@example.test"), http.StatusAccepted)
	if mailer.count() != 1 {
		t.Fatal("resend after 30s sent an email; cooldown is 60s")
	}

	// Once cooldown passes a new token is issued and the old one is dead.
	clock.Advance(31 * time.Second)
	mustStatus(t, doResend(t, h, slug, "alice@example.test"), http.StatusAccepted)
	if mailer.count() != 2 {
		t.Fatalf("resend after cooldown emails = %d, want 2", mailer.count())
	}
	token2 := tokenFromMessage(t, mailer.last(t))
	if token2 == token1 {
		t.Fatal("resend reused the previous verification token")
	}
	wantErr(t, doVerify(t, h, token1), http.StatusBadRequest, "INVALID_VERIFICATION")
	if got := countRows(t, env, `
		SELECT count(*) FROM core.email_verifications
		 WHERE tenant_id = $1 AND superseded_at IS NOT NULL`, tenantID); got != 1 {
		t.Errorf("superseded verification rows = %d, want 1", got)
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.email_verifications
		 WHERE tenant_id = $1 AND consumed_at IS NULL AND superseded_at IS NULL`, tenantID); got != 1 {
		t.Errorf("active verification rows = %d, want 1", got)
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.audit_events
		 WHERE tenant_id IS NULL AND action = 'tenant.verification_reissued' AND subject_id = $1`, tenantID); got != 1 {
		t.Errorf("pending resend audit rows = %d, want 1", got)
	}

	// Unknown workspace, wrong email, and active tenant are all generic 202s
	// that send nothing and reveal nothing.
	clock.Advance(61 * time.Second)
	mustStatus(t, doResend(t, h, slug, "other@example.test"), http.StatusAccepted)
	mustStatus(t, doResend(t, h, "no-such-workspace", "alice@example.test"), http.StatusAccepted)
	if mailer.count() != 2 {
		t.Fatalf("resend for wrong email/unknown workspace sent email; count=%d", mailer.count())
	}
	// Invalid input still gets a validation error.
	wantErr(t, doResend(t, h, "x", "alice@example.test"), http.StatusBadRequest, "INVALID_SLUG")
	wantErr(t, doResend(t, h, slug, "not-an-email"), http.StatusBadRequest, "INVALID_EMAIL")

	// Verify token2; afterwards resend is a no-op.
	mustStatus(t, doVerify(t, h, token2), http.StatusOK)
	clock.Advance(61 * time.Second)
	mustStatus(t, doResend(t, h, slug, "alice@example.test"), http.StatusAccepted)
	if mailer.count() != 2 {
		t.Errorf("resend for active tenant sent email; count=%d", mailer.count())
	}

	// Token expiry: at the exact 24h boundary the link is invalid and the
	// workspace stays pending; a resend recovers it.
	body = mustStatus(t, doSignup(t, h, signupBody("bob@example.test", "Beta Transport"), nil), http.StatusCreated)
	slugB := body["tenant"].(map[string]any)["slug"].(string)
	tenantB := body["tenant"].(map[string]any)["id"].(string)
	tokenB := tokenFromMessage(t, mailer.last(t))
	clock.Advance(identity.VerificationTTL)
	wantErr(t, doVerify(t, h, tokenB), http.StatusBadRequest, "INVALID_VERIFICATION")
	if got := countRows(t, env, `SELECT count(*) FROM core.tenants WHERE id = $1 AND status = 'pending_verification'`, tenantB); got != 1 {
		t.Error("expired verification changed the tenant status")
	}
	clock.Advance(time.Minute)
	mustStatus(t, doResend(t, h, slugB, "bob@example.test"), http.StatusAccepted)
	tokenB2 := tokenFromMessage(t, mailer.last(t))
	if tokenB2 == tokenB {
		t.Fatal("resend after expiry reused the expired token")
	}
	mustStatus(t, doVerify(t, h, tokenB2), http.StatusOK)
}

func TestOnboardingDailyResendCap(t *testing.T) {
	env, mailer, clock := newOnboardingEnv(t, nil)
	h := env.handler
	body := mustStatus(t, doSignup(t, h, signupBody("cap@example.test", "Cap Logistics"), nil), http.StatusCreated)
	slug := body["tenant"].(map[string]any)["slug"].(string)

	// Signup email + four resends = five tokens in 24h.
	for i := 0; i < 4; i++ {
		clock.Advance(61 * time.Second)
		mustStatus(t, doResend(t, h, slug, "cap@example.test"), http.StatusAccepted)
		if got, want := mailer.count(), i+2; got != want {
			t.Fatalf("after resend %d emails = %d, want %d", i+1, got, want)
		}
	}
	// The sixth request in 24h is accepted generically but silently skipped.
	clock.Advance(61 * time.Second)
	mustStatus(t, doResend(t, h, slug, "cap@example.test"), http.StatusAccepted)
	if mailer.count() != identity.MaxVerificationEmailsPerDay {
		t.Errorf("daily cap emails = %d, want %d", mailer.count(), identity.MaxVerificationEmailsPerDay)
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.email_verifications`); got != identity.MaxVerificationEmailsPerDay {
		t.Errorf("stored verification tokens = %d, want %d", got, identity.MaxVerificationEmailsPerDay)
	}
	// The most recent emailed token is still the only usable one.
	latest := tokenFromMessage(t, mailer.last(t))
	mustStatus(t, doVerify(t, h, latest), http.StatusOK)
}

func TestOnboardingMailFailureRecovery(t *testing.T) {
	env, mailer, clock := newOnboardingEnv(t, nil)
	h := env.handler

	// Signup mail failure rolls the pending workspace back so the slug and
	// email are not left stuck.
	mailer.setFail(true)
	wantErr(t, doSignup(t, h, signupBody("fail@example.test", "Recoverable Company"), nil),
		http.StatusBadGateway, "EMAIL_SEND_FAILED")
	if got := countRows(t, env, `SELECT count(*) FROM core.tenants`); got != 0 {
		t.Fatalf("tenants left after failed signup email = %d, want 0", got)
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.users`); got != 0 {
		t.Fatalf("users left after failed signup email = %d, want 0", got)
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.email_verifications`); got != 0 {
		t.Fatalf("verification rows left after failed signup email = %d, want 0", got)
	}

	mailer.setFail(false)
	body := mustStatus(t, doSignup(t, h, signupBody("fail@example.test", "Recoverable Company"), nil), http.StatusCreated)
	tenantID := body["tenant"].(map[string]any)["id"].(string)
	slug := body["tenant"].(map[string]any)["slug"].(string)
	token1 := tokenFromMessage(t, mailer.last(t))

	// A failed resend restores the still-valid previous token and does not
	// consume the cooldown with a deleted row.
	clock.Advance(61 * time.Second)
	mailer.setFail(true)
	mustStatus(t, doResend(t, h, slug, "fail@example.test"), http.StatusAccepted)
	if mailer.count() != 1 {
		t.Errorf("failed resend sent email count = %d, want 1", mailer.count())
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.email_verifications WHERE tenant_id = $1`, tenantID); got != 1 {
		t.Errorf("verification rows after failed resend = %d, want 1", got)
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.email_verifications
		 WHERE tenant_id = $1 AND superseded_at IS NULL AND consumed_at IS NULL`, tenantID); got != 1 {
		t.Errorf("active verification rows after failed resend = %d, want 1", got)
	}
	mustStatus(t, doVerify(t, h, token1), http.StatusOK)
}

func TestOnboardingCleanupReleasesSlugAndSuspension(t *testing.T) {
	env, mailer, clock := newOnboardingEnv(t, nil)
	h := env.handler
	ctx := context.Background()

	// Old pending signup at T0, never touched again.
	oldBody := mustStatus(t, doSignup(t, h, signupBody("old@example.test", "Old Company"), nil), http.StatusCreated)
	oldTenantID := oldBody["tenant"].(map[string]any)["id"].(string)
	oldSlug := oldBody["tenant"].(map[string]any)["slug"].(string)

	// Another T0 pending signup gets a resend at T0+6d, so it is still alive
	// when the sweep runs at T0+7d.
	resentBody := mustStatus(t, doSignup(t, h, signupBody("resent@example.test", "Resent Company"), nil), http.StatusCreated)
	resentTenantID := resentBody["tenant"].(map[string]any)["id"].(string)
	resentSlug := resentBody["tenant"].(map[string]any)["slug"].(string)

	clock.Advance(6 * 24 * time.Hour)

	// A recent pending signup.
	newBody := mustStatus(t, doSignup(t, h, signupBody("new@example.test", "New Company"), nil), http.StatusCreated)
	newTenantID := newBody["tenant"].(map[string]any)["id"].(string)

	// An activated tenant.
	activeBody := mustStatus(t, doSignup(t, h, signupBody("active@example.test", "Active Company"), nil), http.StatusCreated)
	activeTenantID := activeBody["tenant"].(map[string]any)["id"].(string)
	activeToken := tokenFromMessage(t, mailer.last(t))
	mustStatus(t, doVerify(t, h, activeToken), http.StatusOK)

	// A pending signup suspended by a platform administrator.
	badBody := mustStatus(t, doSignup(t, h, signupBody("bad@example.test", "Bad Company"), nil), http.StatusCreated)
	badTenantID := badBody["tenant"].(map[string]any)["id"].(string)
	badToken := tokenFromMessage(t, mailer.last(t))
	platformToken := platformLogin(t, h)
	mustStatus(t, call(t, h, http.MethodPost, "/v1/platform/tenants/"+badTenantID+"/suspend",
		platformToken, nil, nil), http.StatusOK)
	wantErr(t, doVerify(t, h, badToken), http.StatusForbidden, "TENANT_SUSPENDED")
	if got := countRows(t, env, `
		SELECT count(*) FROM core.email_verifications
		 WHERE tenant_id = $1 AND consumed_at IS NULL`, badTenantID); got != 1 {
		t.Error("verify on a suspended pending tenant consumed its token")
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/auth/login", "", map[string]string{
		"tenant_slug": oldSlug, "email": "old@example.test", "password": userPassword,
	}, nil), http.StatusForbidden, "TENANT_PENDING_VERIFICATION")

	// Resend for the resent company at T0+6d sends a fresh email.
	clock.Advance(time.Second)
	mustStatus(t, doResend(t, h, resentSlug, "resent@example.test"), http.StatusAccepted)

	// At T0+7d+1s, only the untouched T0 signup is expired.
	clock.Advance(24*time.Hour - time.Second)
	n, err := env.svc.ExpirePendingSignups(ctx)
	if err != nil {
		t.Fatalf("ExpirePendingSignups: %v", err)
	}
	if n != 1 {
		t.Fatalf("expired pending signups = %d, want 1", n)
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.tenants WHERE id = $1`, oldTenantID); got != 0 {
		t.Error("expired tenant was not deleted")
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.users WHERE tenant_id = $1`, oldTenantID); got != 0 {
		t.Error("expired tenant's user was not deleted")
	}
	if got := countRows(t, env, `SELECT count(*) FROM core.email_verifications WHERE tenant_id = $1`, oldTenantID); got != 0 {
		t.Error("expired tenant's verification rows were not deleted")
	}
	if got := countRows(t, env, `
		SELECT count(*) FROM core.audit_events
		 WHERE action = 'tenant.signup_expired' AND subject_id = $1`, oldTenantID); got != 1 {
		t.Errorf("signup_expired audit rows = %d, want 1", got)
	}
	for name, id := range map[string]string{
		"resent": resentTenantID, "new": newTenantID, "active": activeTenantID, "suspended": badTenantID,
	} {
		if got := countRows(t, env, `SELECT count(*) FROM core.tenants WHERE id = $1`, id); got != 1 {
			t.Errorf("%s tenant was unexpectedly deleted", name)
		}
	}

	// The released slug can be used by a new signup.
	reuse := mustStatus(t, doSignup(t, h, signupBody("reuse@example.test", "Old Company"), nil), http.StatusCreated)
	if got := reuse["tenant"].(map[string]any)["slug"]; got != oldSlug {
		t.Errorf("reused slug = %v, want %s", got, oldSlug)
	}

	// Running the sweep again does nothing.
	n, err = env.svc.ExpirePendingSignups(ctx)
	if err != nil || n != 0 {
		t.Errorf("second sweep = (%d, %v), want (0, nil)", n, err)
	}
}

func TestOnboardingRateLimits(t *testing.T) {
	env, _, _ := newOnboardingEnv(t, func(svc *identity.Service) {
		svc.SignupLimiter = ratelimit.New(2, time.Minute)
		svc.VerifyLimiter = ratelimit.New(2, time.Minute)
		svc.ResendLimiter = ratelimit.New(2, time.Minute)
	})
	h := env.handler
	ipA := map[string]string{"X-Forwarded-For": "203.0.113.10, 10.0.0.1"}
	ipB := map[string]string{"X-Forwarded-For": "203.0.113.20"}

	for i := 0; i < 2; i++ {
		rec := doSignup(t, h, signupBody(fmt.Sprintf("a%d@ratelimit.test", i), fmt.Sprintf("Limit Co %d", i)), ipA)
		mustStatus(t, rec, http.StatusCreated)
	}
	rec := doSignup(t, h, signupBody("a2@ratelimit.test", "Limit Co 2"), ipA)
	wantErr(t, rec, http.StatusTooManyRequests, "RATE_LIMITED")
	if ra := rec.Header().Get("Retry-After"); ra == "" || ra == "0" {
		t.Errorf("Retry-After = %q, want a positive number of seconds", ra)
	}
	// A different client IP has its own signup allowance.
	mustStatus(t, doSignup(t, h, signupBody("b0@ratelimit.test", "Limit B 0"), ipB), http.StatusCreated)

	// Verify has its own limiter and key.
	for i := 0; i < 2; i++ {
		wantErr(t, call(t, h, http.MethodPost, "/v1/onboarding/verify-email", "", map[string]string{
			"token": "wrong-token",
		}, ipB), http.StatusBadRequest, "INVALID_VERIFICATION")
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/onboarding/verify-email", "", map[string]string{
		"token": "wrong-token",
	}, ipB), http.StatusTooManyRequests, "RATE_LIMITED")

	// Resend has its own limiter and key.
	for i := 0; i < 2; i++ {
		mustStatus(t, call(t, h, http.MethodPost, "/v1/onboarding/resend-verification", "", map[string]string{
			"tenant_slug": "no-such-workspace", "email": "nobody@example.test",
		}, ipA), http.StatusAccepted)
	}
	wantErr(t, call(t, h, http.MethodPost, "/v1/onboarding/resend-verification", "", map[string]string{
		"tenant_slug": "no-such-workspace", "email": "nobody@example.test",
	}, ipA), http.StatusTooManyRequests, "RATE_LIMITED")
}

func TestOnboardingEmailVerificationRLS(t *testing.T) {
	env, _, _ := newOnboardingEnv(t, nil)
	h := env.handler
	ctx := context.Background()

	alphaBody := mustStatus(t, doSignup(t, h, signupBody("alpha@rls.test", "Alpha RLS"), nil), http.StatusCreated)
	alphaTenant := alphaBody["tenant"].(map[string]any)["id"].(string)
	betaBody := mustStatus(t, doSignup(t, h, signupBody("beta@rls.test", "Beta RLS"), nil), http.StatusCreated)
	betaTenant := betaBody["tenant"].(map[string]any)["id"].(string)

	var betaUserID string
	if err := env.pool.QueryRow(ctx,
		`SELECT id::text FROM core.users WHERE tenant_id = $1`, betaTenant).Scan(&betaUserID); err != nil {
		t.Fatalf("read beta user: %v", err)
	}

	roleName := fmt.Sprintf("orbit_onboarding_rls_%d", os.Getpid())
	quotedRole := pgx.Identifier{roleName}.Sanitize()
	if _, err := env.pool.Exec(ctx, `CREATE ROLE `+quotedRole+` NOLOGIN NOBYPASSRLS`); err != nil {
		t.Fatalf("create non-superuser role: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = env.pool.Exec(cleanupCtx, `DROP OWNED BY `+quotedRole)
		_, _ = env.pool.Exec(cleanupCtx, `DROP ROLE IF EXISTS `+quotedRole)
	})
	for _, stmt := range []string{
		`GRANT USAGE ON SCHEMA core TO ` + quotedRole,
		`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA core TO ` + quotedRole,
		`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA core TO ` + quotedRole,
	} {
		if _, err := env.pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("grant to role: %v", err)
		}
	}

	tx, err := env.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SET LOCAL ROLE `+quotedRole); err != nil {
		t.Fatalf("set role: %v", err)
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.email_verifications`).Scan(&count); err != nil {
		t.Fatalf("count without context: %v", err)
	}
	if count != 0 {
		t.Fatalf("role without context saw %d verification rows, want 0", count)
	}

	if _, err := tx.Exec(ctx, `SELECT set_config('app.tenant_id', $1, true)`, alphaTenant); err != nil {
		t.Fatalf("set tenant: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.email_verifications`).Scan(&count); err != nil {
		t.Fatalf("count as alpha: %v", err)
	}
	if count != 1 {
		t.Fatalf("alpha context saw %d verification rows, want 1", count)
	}
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM core.email_verifications WHERE tenant_id = $1`, betaTenant,
	).Scan(&count); err != nil {
		t.Fatalf("count beta as alpha: %v", err)
	}
	if count != 0 {
		t.Error("alpha context saw beta verification rows")
	}
	// A row inserted for another tenant is rejected by the RLS policy.
	if _, err := tx.Exec(ctx, `SAVEPOINT before_bad_insert`); err != nil {
		t.Fatalf("savepoint: %v", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core.email_verifications (tenant_id, user_id, token_hash, expires_at)
		VALUES ($1, $2, '\xdeadbeef', now() + interval '1 hour')`, betaTenant, betaUserID)
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("cross-tenant verification INSERT error = %v, want an RLS policy violation", err)
	}
	if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT before_bad_insert`); err != nil {
		t.Fatalf("rollback to savepoint: %v", err)
	}
	// Platform context sees both tenants' rows.
	if _, err := tx.Exec(ctx, `SELECT set_config('app.platform_admin', 'true', true)`); err != nil {
		t.Fatalf("set platform flag: %v", err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM core.email_verifications`).Scan(&count); err != nil {
		t.Fatalf("count as platform: %v", err)
	}
	if count != 2 {
		t.Errorf("platform context saw %d verification rows, want 2", count)
	}
}
