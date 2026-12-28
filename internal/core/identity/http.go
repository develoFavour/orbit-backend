package identity

import (
	"net"
	"net/http"
	"strconv"
	"strings"

	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	"github.com/develoFavour/orbit-backend/internal/ratelimit"
)

// Register mounts the M1 identity routes on the Core mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /v1/auth/activate", s.handleActivate)
	mux.HandleFunc("POST /v1/platform/auth/login", s.handlePlatformLogin)

	// Self-service onboarding: signup, email verification and resend are
	// public and rate limited by client IP. Profile and checklist require a
	// signed-in tenant user.
	mux.HandleFunc("POST /v1/onboarding/signup", s.handleSignup)
	mux.HandleFunc("POST /v1/onboarding/verify-email", s.handleVerifyEmail)
	mux.HandleFunc("POST /v1/onboarding/resend-verification", s.handleResendVerification)

	authd := s.Auth.Authenticate
	mux.Handle("POST /v1/auth/logout", authd(http.HandlerFunc(s.handleLogout)))
	mux.Handle("GET /v1/me", authd(http.HandlerFunc(s.handleMe)))
	mux.Handle("GET /v1/onboarding", authd(http.HandlerFunc(s.handleGetOnboarding)))
	mux.Handle("PATCH /v1/onboarding/profile", authd(http.HandlerFunc(s.handleUpdateOnboardingProfile)))
	mux.Handle("POST /v1/platform/tenants", authd(http.HandlerFunc(s.handleOnboard)))
	mux.Handle("GET /v1/platform/tenants", authd(http.HandlerFunc(s.handleListTenants)))
	mux.Handle("POST /v1/platform/tenants/{tenantID}/suspend", authd(http.HandlerFunc(s.handleSuspendTenant)))
	mux.Handle("GET /v1/platform/audit-events", authd(http.HandlerFunc(s.handlePlatformAudit)))
	mux.Handle("POST /v1/users", authd(http.HandlerFunc(s.handleCreateUser)))
	mux.Handle("GET /v1/users", authd(http.HandlerFunc(s.handleListUsers)))
	mux.Handle("PATCH /v1/users/{userID}", authd(http.HandlerFunc(s.handleUpdateUser)))
}

type principalView struct {
	Kind       string `json:"kind"`
	UserID     string `json:"user_id,omitempty"`
	TenantID   string `json:"tenant_id,omitempty"`
	TenantSlug string `json:"tenant_slug,omitempty"`
	Email      string `json:"email"`
	Role       string `json:"role"`
}

func viewOf(p auth.Principal) principalView {
	return principalView{
		Kind:       p.Kind,
		UserID:     p.UserID,
		TenantID:   p.TenantID,
		TenantSlug: p.TenantSlug,
		Email:      p.Email,
		Role:       p.Role,
	}
}

type loginResponse struct {
	Token     string        `json:"token"`
	ExpiresIn int           `json:"expires_in"`
	Principal principalView `json:"principal"`
}

// rejectIdempotencyKey refuses a key on routes whose response carries a
// one-time secret or session token. Storing that response in the idempotency
// table would persist the plaintext, violating the hash-only rule.
func rejectIdempotencyKey(w http.ResponseWriter, r *http.Request) bool {
	if strings.TrimSpace(r.Header.Get("Idempotency-Key")) == "" {
		return false
	}
	httpx.WriteError(w, r, http.StatusBadRequest, "IDEMPOTENCY_NOT_SUPPORTED",
		"this route returns a one-time secret or session token and cannot be replayed")
	return true
}

func (s *Service) handleLogin(w http.ResponseWriter, r *http.Request) {
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in struct {
		TenantSlug string `json:"tenant_slug"`
		Email      string `json:"email"`
		Password   string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	token, p, err := s.Auth.LoginUser(r.Context(), in.TenantSlug, in.Email, in.Password)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresIn: int(auth.SessionTTL.Seconds()),
		Principal: viewOf(p),
	})
}

func (s *Service) handleActivate(w http.ResponseWriter, r *http.Request) {
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in struct {
		TenantSlug string `json:"tenant_slug"`
		Email      string `json:"email"`
		Secret     string `json:"secret"`
		Password   string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	token, p, err := s.Auth.ActivateUser(r.Context(), in.TenantSlug, in.Email, in.Secret, in.Password)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresIn: int(auth.SessionTTL.Seconds()),
		Principal: viewOf(p),
	})
}

func (s *Service) handlePlatformLogin(w http.ResponseWriter, r *http.Request) {
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	token, p, err := s.Auth.LoginPlatform(r.Context(), in.Email, in.Password)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresIn: int(auth.SessionTTL.Seconds()),
		Principal: viewOf(p),
	})
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	if err := s.Auth.LogoutHash(r.Context(), p.TokenHash); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) handleMe(w http.ResponseWriter, r *http.Request) {
	p, _ := auth.FromContext(r.Context())
	httpx.Write(w, http.StatusOK, map[string]any{"principal": viewOf(p)})
}

func (s *Service) handleSignup(w http.ResponseWriter, r *http.Request) {
	if !allowPublic(w, r, s.SignupLimiter) {
		return
	}
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in SignupInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	res, err := s.Signup(r.Context(), in)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusCreated, res)
}

func (s *Service) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	if !allowPublic(w, r, s.VerifyLimiter) {
		return
	}
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in struct {
		Token string `json:"token"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	res, err := s.VerifyEmail(r.Context(), in.Token)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, res)
}

func (s *Service) handleResendVerification(w http.ResponseWriter, r *http.Request) {
	if !allowPublic(w, r, s.ResendLimiter) {
		return
	}
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in ResendInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if err := s.ResendVerification(r.Context(), in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusAccepted, map[string]string{
		"message": "If the workspace and email match a pending signup, a new verification email is on its way.",
	})
}

func (s *Service) handleGetOnboarding(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		httpx.WriteError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "missing bearer token")
		return
	}
	view, err := s.GetOnboarding(r.Context(), p)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, view)
}

func (s *Service) handleUpdateOnboardingProfile(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		httpx.WriteError(w, r, http.StatusUnauthorized, "UNAUTHENTICATED", "missing bearer token")
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in UpdateProfileInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	view, err := s.UpdateOnboardingProfile(r.Context(), p, in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, view)
}

func allowPublic(w http.ResponseWriter, r *http.Request, limiter *ratelimit.Limiter) bool {
	if limiter == nil {
		return true
	}
	ok, retryAfter := limiter.Allow(clientIP(r))
	if ok {
		return true
	}
	seconds := int(retryAfter.Seconds())
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	httpx.WriteError(w, r, http.StatusTooManyRequests, "RATE_LIMITED",
		"too many requests; retry shortly")
	return false
}

// clientIP picks the address used for best-effort rate limiting. Behind a
// reverse proxy the first X-Forwarded-For hop is the client; locally it falls
// back to RemoteAddr. This limiter is defense in depth, not authentication.
func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
			return first
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (s *Service) handleOnboard(w http.ResponseWriter, r *http.Request) {
	p, err := requirePlatform(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rejectIdempotencyKey(w, r) {
		return
	}
	var in OnboardInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	res, err := s.OnboardTenant(r.Context(), p, in)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusCreated, res)
}

func (s *Service) handleListTenants(w http.ResponseWriter, r *http.Request) {
	p, err := requirePlatform(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	tenants, err := s.ListTenants(r.Context(), p)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"tenants": tenants})
}

func (s *Service) handlePlatformAudit(w http.ResponseWriter, r *http.Request) {
	p, err := requirePlatform(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	events, err := s.ListPlatformAudit(r.Context(), p, 200)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"audit_events": events})
}

func (s *Service) handleSuspendTenant(w http.ResponseWriter, r *http.Request) {
	p, err := requirePlatform(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if err := s.SuspendTenant(r.Context(), p, r.PathValue("tenantID"), rec); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]string{"status": "suspended"})
}

func (s *Service) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	p, err := requireTenantAdmin(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	rec, err := idem.FromRequest(r, http.StatusCreated)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Role     string `json:"role"`
	}
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	user, err := s.CreateUser(r.Context(), p, in.Email, in.Password, in.Role, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusCreated, map[string]any{"user": user})
}

func (s *Service) handleListUsers(w http.ResponseWriter, r *http.Request) {
	p, err := requireTenantAdmin(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	users, err := s.ListUsers(r.Context(), p)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"users": users})
}

func (s *Service) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	p, err := requireTenantAdmin(r)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	rec, err := idem.FromRequest(r, http.StatusOK)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	var in UpdateUserInput
	if err := httpx.DecodeJSON(r, &in); err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	user, err := s.UpdateUser(r.Context(), p, r.PathValue("userID"), in, rec)
	if err != nil {
		httpx.WriteErr(w, r, err)
		return
	}
	if rec.Replayed() {
		rec.WriteReplay(w)
		return
	}
	httpx.Write(w, http.StatusOK, map[string]any{"user": user})
}

func requirePlatform(r *http.Request) (auth.Principal, error) {
	p, ok := auth.FromContext(r.Context())
	if !ok || p.Kind != auth.KindPlatform {
		return p, httpx.E(http.StatusForbidden, "FORBIDDEN", "platform administrator only")
	}
	return p, nil
}

func requireTenantAdmin(r *http.Request) (auth.Principal, error) {
	p, ok := auth.FromContext(r.Context())
	if !ok || p.Kind != auth.KindUser || p.Role != "tenant_admin" {
		return p, httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant administrator only")
	}
	return p, nil
}
