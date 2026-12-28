// Package identity owns tenants, users, platform administrators and the
// actions of Phase 2 milestone M1 (docs/design/phase2-core-design.md §4.1–4.3).
package identity

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core/audit"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/core/store"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	orbitmail "github.com/develoFavour/orbit-backend/internal/mail"
	"github.com/develoFavour/orbit-backend/internal/ratelimit"
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$`)

// Service holds the identity operations. Every method opens its own
// transaction with the right row-level-security context.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service
	Now  func() time.Time

	// Self-service onboarding collaborators. Zero values are safe defaults;
	// production wires Mailer from config and tests inject a fake.
	Mailer        orbitmail.Mailer
	AppURL        string
	TermsVersion  string
	SignupLimiter *ratelimit.Limiter
	VerifyLimiter *ratelimit.Limiter
	ResendLimiter *ratelimit.Limiter
	Logger        *slog.Logger
}

// ServiceOption configures optional identity dependencies.
type ServiceOption func(*Service)

// WithMailer sets the outbound email adapter used by self-service signup.
func WithMailer(m orbitmail.Mailer) ServiceOption {
	return func(s *Service) { s.Mailer = m }
}

// WithAppURL sets the public frontend base URL used to build email links.
func WithAppURL(u string) ServiceOption {
	return func(s *Service) { s.AppURL = strings.TrimRight(strings.TrimSpace(u), "/") }
}

// WithTermsVersion sets the terms version recorded on self-service signup.
func WithTermsVersion(v string) ServiceOption {
	return func(s *Service) {
		if v = strings.TrimSpace(v); v != "" {
			s.TermsVersion = v
		}
	}
}

// WithSignupLimiter sets the per-IP limiter for public signup.
func WithSignupLimiter(l *ratelimit.Limiter) ServiceOption {
	return func(s *Service) { s.SignupLimiter = l }
}

// WithVerifyLimiter sets the per-IP limiter for email verification.
func WithVerifyLimiter(l *ratelimit.Limiter) ServiceOption {
	return func(s *Service) { s.VerifyLimiter = l }
}

// WithResendLimiter sets the per-IP limiter for resending verification email.
func WithResendLimiter(l *ratelimit.Limiter) ServiceOption {
	return func(s *Service) { s.ResendLimiter = l }
}

// WithLogger sets the logger used for background failures.
func WithLogger(l *slog.Logger) ServiceOption {
	return func(s *Service) {
		if l != nil {
			s.Logger = l
		}
	}
}

// NewService wires an identity service.
func NewService(pool *pgxpool.Pool, authSvc *auth.Service, opts ...ServiceOption) *Service {
	s := &Service{
		Pool:         pool,
		Auth:         authSvc,
		Now:          time.Now,
		AppURL:       "http://localhost:3000",
		TermsVersion: "v1",
		Logger:       slog.Default(),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// Tenant is the public view of a tenant.
type Tenant struct {
	ID          string     `json:"id"`
	Slug        string     `json:"slug"`
	Name        string     `json:"name"`
	Country     string     `json:"country"`
	Currency    string     `json:"currency"`
	Status      string     `json:"status"`
	CreatedAt   time.Time  `json:"created_at"`
	SuspendedAt *time.Time `json:"suspended_at,omitempty"`
}

// User is the public view of a tenant user. It never carries the password hash.
type User struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id,omitempty"`
	Email     string    `json:"email"`
	FullName  string    `json:"full_name,omitempty"`
	Role      string    `json:"role"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

// OnboardInput is what a platform administrator supplies to create a tenant.
type OnboardInput struct {
	Slug       string `json:"slug"`
	Name       string `json:"name"`
	Country    string `json:"country"`
	Currency   string `json:"currency"`
	AdminEmail string `json:"admin_email"`
}

// OnboardResult is the newly created tenant, its first tenant administrator
// (status invited) and the one-time activation secret. The secret is only
// returned here; the database stores its SHA-256 hash.
type OnboardResult struct {
	Tenant           Tenant `json:"tenant"`
	Admin            User   `json:"admin"`
	ActivationSecret string `json:"activation_secret"`
}

// AuditRow is the platform-safe view of an audit event: metadata only, no
// before/after payloads, because a platform admin must never read tenant
// business records (FR-04).
type AuditRow struct {
	ID            int64     `json:"id"`
	TenantID      *string   `json:"tenant_id,omitempty"`
	ActorType     string    `json:"actor_type"`
	ActorID       *string   `json:"actor_id,omitempty"`
	Action        string    `json:"action"`
	SubjectType   string    `json:"subject_type"`
	SubjectID     string    `json:"subject_id"`
	CorrelationID string    `json:"correlation_id"`
	At            time.Time `json:"at"`
}

// OnboardTenant creates the tenant, its first tenant_admin (status invited)
// and the audit rows in one transaction (UC-01). The returned activation
// secret is the only copy of its plaintext.
func (s *Service) OnboardTenant(ctx context.Context, actor auth.Principal, in OnboardInput) (OnboardResult, error) {
	if actor.Kind != auth.KindPlatform {
		return OnboardResult{}, httpx.E(403, "FORBIDDEN", "platform administrator only")
	}

	slug := strings.ToLower(strings.TrimSpace(in.Slug))
	if !slugPattern.MatchString(slug) {
		return OnboardResult{}, httpx.E(400, "INVALID_SLUG",
			"slug must be 3-40 lowercase letters, digits or hyphens, starting and ending with a letter or digit")
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 200 {
		return OnboardResult{}, httpx.E(400, "INVALID_NAME", "name is required and must be at most 200 characters")
	}
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if len(country) != 2 || !isLetters(country) {
		return OnboardResult{}, httpx.E(400, "INVALID_COUNTRY", "country must be a two-letter ISO code, e.g. NG")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if len(currency) != 3 || !isLetters(currency) {
		return OnboardResult{}, httpx.E(400, "INVALID_CURRENCY", "currency must be a three-letter ISO code, e.g. NGN")
	}
	email, err := normaliseEmail(in.AdminEmail)
	if err != nil {
		return OnboardResult{}, err
	}

	secret, secretHash, err := auth.NewToken()
	if err != nil {
		return OnboardResult{}, err
	}

	var res OnboardResult
	now := s.Now().UTC()
	err = store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO core.tenants (slug, name, country, currency)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text, slug, name, country, currency, status, created_at, suspended_at`,
			slug, name, country, currency,
		).Scan(&res.Tenant.ID, &res.Tenant.Slug, &res.Tenant.Name, &res.Tenant.Country,
			&res.Tenant.Currency, &res.Tenant.Status, &res.Tenant.CreatedAt, &res.Tenant.SuspendedAt)
		if isUniqueViolation(err) {
			return httpx.E(409, "TENANT_SLUG_TAKEN", "tenant slug is already in use")
		}
		if err != nil {
			return err
		}

		err = tx.QueryRow(ctx, `
			INSERT INTO core.users
			    (tenant_id, email, password_hash, role, status, activation_token_hash, activation_expires_at)
			VALUES ($1, $2, '', 'tenant_admin', 'invited', $3, $4)
			RETURNING id::text, tenant_id::text, email, full_name, role, status, created_at`,
			res.Tenant.ID, email, secretHash, now.Add(auth.ActivationTTL),
		).Scan(&res.Admin.ID, &res.Admin.TenantID, &res.Admin.Email, &res.Admin.FullName, &res.Admin.Role,
			&res.Admin.Status, &res.Admin.CreatedAt)
		if err != nil {
			return err
		}

		corr := reqctx.RequestID(ctx)
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      res.Tenant.ID,
			ActorType:     "platform_admin",
			ActorID:       actor.UserID,
			Action:        "tenant.onboarded",
			SubjectType:   "tenant",
			SubjectID:     res.Tenant.ID,
			After:         map[string]any{"slug": slug, "name": name, "country": country, "currency": currency},
			CorrelationID: corr,
		}); err != nil {
			return err
		}
		return audit.Write(ctx, tx, audit.Event{
			TenantID:      res.Tenant.ID,
			ActorType:     "platform_admin",
			ActorID:       actor.UserID,
			Action:        "user.invited",
			SubjectType:   "user",
			SubjectID:     res.Admin.ID,
			After:         map[string]any{"email": email, "role": "tenant_admin"},
			CorrelationID: corr,
		})
	})
	if err != nil {
		return OnboardResult{}, err
	}
	res.ActivationSecret = secret
	return res, nil
}

// ListTenants lists tenants and their metadata. Platform administrators never
// read tenant business records (FR-04).
func (s *Service) ListTenants(ctx context.Context, actor auth.Principal) ([]Tenant, error) {
	if actor.Kind != auth.KindPlatform {
		return nil, httpx.E(403, "FORBIDDEN", "platform administrator only")
	}
	tenants := make([]Tenant, 0)
	err := store.WithSystem(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, slug, name, country, currency, status, created_at, suspended_at
			  FROM core.tenants
			 ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var t Tenant
			if err := rows.Scan(&t.ID, &t.Slug, &t.Name, &t.Country, &t.Currency,
				&t.Status, &t.CreatedAt, &t.SuspendedAt); err != nil {
				return err
			}
			tenants = append(tenants, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return tenants, nil
}

// SuspendTenant suspends a tenant and revokes every user session, device
// credential and grant involving it immediately (UC-18). The transaction runs
// with the target tenant's RLS context, so the fleet and collaboration tables
// need no platform-administrator bypass (FR-04). A grant is soft-drained, not
// deleted, and the grantee keeps read access only until expiry or terminal
// delivery; data is retained, never deleted.
func (s *Service) SuspendTenant(ctx context.Context, actor auth.Principal, tenantID string, rec *idem.Recorder) error {
	if actor.Kind != auth.KindPlatform {
		return httpx.E(403, "FORBIDDEN", "platform administrator only")
	}
	if !isUUID(tenantID) {
		return httpx.E(404, "TENANT_NOT_FOUND", "tenant not found")
	}

	return store.WithTenant(ctx, s.Pool, tenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, tenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		var slug string
		// Pending self-service signups can be suspended too, so a platform
		// administrator can stop an abusive pending workspace before it verifies.
		err := tx.QueryRow(ctx, `
			UPDATE core.tenants
			   SET status = 'suspended', suspended_at = now()
			 WHERE id = $1 AND status <> 'suspended'
			RETURNING slug`, tenantID,
		).Scan(&slug)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if qerr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM core.tenants WHERE id = $1)`, tenantID,
			).Scan(&exists); qerr != nil {
				return qerr
			}
			if exists {
				return httpx.E(409, "TENANT_ALREADY_SUSPENDED", "tenant is already suspended")
			}
			return httpx.E(404, "TENANT_NOT_FOUND", "tenant not found")
		}
		if err != nil {
			return err
		}

		tag, err := tx.Exec(ctx, `
			UPDATE core.sessions SET revoked_at = now()
			 WHERE tenant_id = $1 AND revoked_at IS NULL`, tenantID)
		if err != nil {
			return err
		}
		credTag, err := tx.Exec(ctx, `
			UPDATE core.device_credentials SET revoked_at = now()
			 WHERE tenant_id = $1 AND revoked_at IS NULL`, tenantID)
		if err != nil {
			return err
		}
		grantTag, err := tx.Exec(ctx, `
			UPDATE core.grants SET revoked_at = now()
			 WHERE (grantor_tenant_id = $1 OR grantee_tenant_id = $1)
			   AND revoked_at IS NULL`, tenantID)
		if err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    tenantID,
			ActorType:   "platform_admin",
			ActorID:     actor.UserID,
			Action:      "tenant.suspended",
			SubjectType: "tenant",
			SubjectID:   tenantID,
			After: map[string]any{
				"slug":                slug,
				"sessions_revoked":    tag.RowsAffected(),
				"credentials_revoked": credTag.RowsAffected(),
				"grants_revoked":      grantTag.RowsAffected(),
			},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, tenantID, map[string]string{"status": "suspended"})
	})
}

// ListPlatformAudit returns recent audit metadata for the platform
// administrator. Payloads are omitted on purpose (FR-04).
func (s *Service) ListPlatformAudit(ctx context.Context, actor auth.Principal, limit int) ([]AuditRow, error) {
	if actor.Kind != auth.KindPlatform {
		return nil, httpx.E(403, "FORBIDDEN", "platform administrator only")
	}
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rowsOut := make([]AuditRow, 0)
	err := store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, tenant_id::text, actor_type, actor_id::text, action,
			       subject_type, subject_id::text, correlation_id, at
			  FROM core.audit_events
			 ORDER BY id DESC
			 LIMIT $1`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r AuditRow
			if err := rows.Scan(&r.ID, &r.TenantID, &r.ActorType, &r.ActorID, &r.Action,
				&r.SubjectType, &r.SubjectID, &r.CorrelationID, &r.At); err != nil {
				return err
			}
			rowsOut = append(rowsOut, r)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return rowsOut, nil
}

// CreateUser adds a user to the caller's tenant (UC-02).
func (s *Service) CreateUser(ctx context.Context, actor auth.Principal, emailIn, password, role string, rec *idem.Recorder) (User, error) {
	if actor.Kind != auth.KindUser || actor.Role != "tenant_admin" {
		return User{}, httpx.E(403, "FORBIDDEN", "tenant administrator only")
	}
	if !validRole(role) {
		return User{}, httpx.E(400, "INVALID_ROLE", "role must be tenant_admin, dispatcher or read_only")
	}
	email, err := normaliseEmail(emailIn)
	if err != nil {
		return User{}, err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return User{}, auth.PasswordValidationError(err)
	}

	var user User
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		err := tx.QueryRow(ctx, `
			INSERT INTO core.users (tenant_id, email, password_hash, role)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text, tenant_id::text, email, full_name, role, status, created_at`,
			actor.TenantID, email, hash, role,
		).Scan(&user.ID, &user.TenantID, &user.Email, &user.FullName, &user.Role, &user.Status, &user.CreatedAt)
		if isUniqueViolation(err) {
			return httpx.E(409, "EMAIL_TAKEN", "a user with this email already exists in the tenant")
		}
		if err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "user.created",
			SubjectType:   "user",
			SubjectID:     user.ID,
			After:         map[string]any{"email": email, "role": role},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"user": user})
	})
	if err != nil {
		return User{}, err
	}
	return user, nil
}

// ListUsers lists the caller's tenant users.
func (s *Service) ListUsers(ctx context.Context, actor auth.Principal) ([]User, error) {
	if actor.Kind != auth.KindUser {
		return nil, httpx.E(403, "FORBIDDEN", "tenant user only")
	}
	users := make([]User, 0)
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, tenant_id::text, email, full_name, role, status, created_at
			  FROM core.users
			 WHERE tenant_id = $1
			 ORDER BY created_at, id`, actor.TenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var u User
			if err := rows.Scan(&u.ID, &u.TenantID, &u.Email, &u.FullName, &u.Role, &u.Status, &u.CreatedAt); err != nil {
				return err
			}
			users = append(users, u)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return users, nil
}

// UpdateUserInput carries the optional changes to a user.
type UpdateUserInput struct {
	Role   *string `json:"role"`
	Status *string `json:"status"`
}

// UpdateUser changes a user's role or status. Role changes take effect on the
// next request because the role is read live from core.users (ADR-0004).
func (s *Service) UpdateUser(ctx context.Context, actor auth.Principal, targetID string, in UpdateUserInput, rec *idem.Recorder) (User, error) {
	if actor.Kind != auth.KindUser || actor.Role != "tenant_admin" {
		return User{}, httpx.E(403, "FORBIDDEN", "tenant administrator only")
	}
	if in.Role == nil && in.Status == nil {
		return User{}, httpx.E(400, "VALIDATION", "at least one of role or status is required")
	}
	if in.Role != nil && !validRole(*in.Role) {
		return User{}, httpx.E(400, "INVALID_ROLE", "role must be tenant_admin, dispatcher or read_only")
	}
	if in.Status != nil && *in.Status != "active" && *in.Status != "deactivated" {
		return User{}, httpx.E(400, "INVALID_STATUS", "status must be active or deactivated")
	}
	if !isUUID(targetID) {
		return User{}, httpx.E(404, "USER_NOT_FOUND", "user not found")
	}

	var out User
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		err := tx.QueryRow(ctx, `
			SELECT id::text, tenant_id::text, email, full_name, role, status, created_at
			  FROM core.users
			 WHERE id = $1 AND tenant_id = $2
			   FOR UPDATE`, targetID, actor.TenantID,
		).Scan(&out.ID, &out.TenantID, &out.Email, &out.FullName, &out.Role, &out.Status, &out.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(404, "USER_NOT_FOUND", "user not found")
		}
		if err != nil {
			return err
		}
		if out.ID == actor.UserID {
			return httpx.E(409, "CANNOT_MODIFY_SELF", "you cannot change your own role or status")
		}

		before := map[string]any{"role": out.Role, "status": out.Status}
		if in.Role != nil {
			out.Role = *in.Role
		}
		if in.Status != nil {
			out.Status = *in.Status
		}

		if _, err := tx.Exec(ctx,
			`UPDATE core.users SET role = $2, status = $3 WHERE id = $1 AND tenant_id = $4`,
			out.ID, out.Role, out.Status, actor.TenantID,
		); err != nil {
			return err
		}
		if out.Status == "deactivated" {
			if _, err := tx.Exec(ctx, `
				UPDATE core.sessions SET revoked_at = now()
				 WHERE user_id = $1 AND tenant_id = $2 AND revoked_at IS NULL`, out.ID, actor.TenantID); err != nil {
				return err
			}
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "user.updated",
			SubjectType:   "user",
			SubjectID:     out.ID,
			Before:        before,
			After:         map[string]any{"role": out.Role, "status": out.Status},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"user": out})
	})
	if err != nil {
		return User{}, err
	}
	return out, nil
}

// BootstrapPlatformAdmin creates the first platform administrator when none
// with that email exists. It is used at startup from environment variables so
// a fresh deployment has a way in without a console.
func BootstrapPlatformAdmin(ctx context.Context, pool *pgxpool.Pool, email, password string) (bool, error) {
	em, err := normaliseEmail(email)
	if err != nil {
		return false, err
	}
	var exists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM core.platform_admins WHERE lower(email) = $1)`, em,
	).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return false, auth.PasswordValidationError(err)
	}
	var id string
	err = pool.QueryRow(ctx, `
		INSERT INTO core.platform_admins (email, password_hash)
		VALUES ($1, $2)
		RETURNING id::text`, em, hash,
	).Scan(&id)
	if isUniqueViolation(err) {
		// Two instances booted at once; the other one created it.
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func normaliseEmail(raw string) (string, error) {
	em := strings.ToLower(strings.TrimSpace(raw))
	addr, err := mail.ParseAddress(em)
	if err != nil || addr.Address != em || len(em) > 320 {
		return "", httpx.E(400, "INVALID_EMAIL", "a valid email address is required")
	}
	return em, nil
}

func validRole(role string) bool {
	return role == "tenant_admin" || role == "dispatcher" || role == "read_only"
}

func isLetters(s string) bool {
	for _, c := range s {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}
