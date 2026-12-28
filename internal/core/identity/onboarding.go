package identity

import (
	"context"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
	"time"
	_ "time/tzdata" // IANA zones are needed in distroless images for timezone validation

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/develoFavour/orbit-backend/internal/core/audit"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/core/store"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	"github.com/develoFavour/orbit-backend/internal/mail"
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

const (
	// VerificationTTL is how long a self-service email verification link works.
	VerificationTTL = 24 * time.Hour
	// ResendCooldown is the minimum gap between verification emails per user.
	ResendCooldown = 60 * time.Second
	// MaxVerificationEmailsPerDay caps token issuance per user in 24 hours,
	// including the signup email.
	MaxVerificationEmailsPerDay = 5
	// PendingSignupRetention is how long an unverified, untouched pending
	// workspace survives before cleanup deletes it and releases its slug.
	PendingSignupRetention = 7 * 24 * time.Hour
	// DefaultTimezone is prefilled on new workspaces and editable later.
	DefaultTimezone = "Africa/Lagos"
)

// SignupInput is the minimal public self-service signup contract.
type SignupInput struct {
	Email       string `json:"email"`
	Password    string `json:"password"`
	CompanyName string `json:"company_name"`
	Country     string `json:"country"`
	Slug        string `json:"slug"`
	AcceptTerms bool   `json:"accept_terms"`
}

// SignupResult never carries the verification token: only the email does.
type SignupResult struct {
	Tenant  Tenant `json:"tenant"`
	Message string `json:"message"`
}

// VerifyResult is returned after a verification token activates a workspace.
type VerifyResult struct {
	Verified bool   `json:"verified"`
	Tenant   Tenant `json:"tenant"`
}

// ResendInput identifies the pending workspace and admin awaiting verification.
type ResendInput struct {
	TenantSlug string `json:"tenant_slug"`
	Email      string `json:"email"`
}

// Profile is the company profile collected progressively after activation.
type Profile struct {
	TenantID      string  `json:"tenant_id"`
	Slug          string  `json:"slug"`
	Name          string  `json:"name"`
	LegalName     *string `json:"legal_name"`
	Country       string  `json:"country"`
	Currency      string  `json:"currency"`
	CompanyType   *string `json:"company_type"`
	BusinessPhone *string `json:"business_phone"`
	City          *string `json:"city"`
	State         *string `json:"state"`
	Timezone      string  `json:"timezone"`
	FleetSizeBand *string `json:"fleet_size_band"`
	FullName      string  `json:"full_name"`
}

// Complete reports whether the required profile fields have been provided.
func (p Profile) Complete() bool {
	return strings.TrimSpace(p.FullName) != "" &&
		p.CompanyType != nil && *p.CompanyType != "" &&
		p.BusinessPhone != nil && *p.BusinessPhone != "" &&
		p.City != nil && *p.City != "" &&
		p.State != nil && *p.State != "" &&
		strings.TrimSpace(p.Timezone) != ""
}

// ChecklistItem is one derived getting-started step. Nothing is stored: Done
// is computed from the tenant's current data.
type ChecklistItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Done   bool   `json:"done"`
	Method string `json:"method"`
	Path   string `json:"path"`
}

// OnboardingView is what the authenticated onboarding screen reads.
type OnboardingView struct {
	Profile         Profile         `json:"profile"`
	ProfileComplete bool            `json:"profile_complete"`
	Checklist       []ChecklistItem `json:"checklist"`
}

// UpdateProfileInput is a partial company-profile update. Omitted fields stay
// unchanged; empty legal_name or fleet_size_band clears the optional field.
type UpdateProfileInput struct {
	FullName      *string `json:"full_name"`
	CompanyType   *string `json:"company_type"`
	BusinessPhone *string `json:"business_phone"`
	City          *string `json:"city"`
	State         *string `json:"state"`
	Timezone      *string `json:"timezone"`
	LegalName     *string `json:"legal_name"`
	FleetSizeBand *string `json:"fleet_size_band"`
}

// Signup creates a pending_verification tenant, its invited first tenant_admin
// (password already hashed), and a single-use verification token, then sends
// the verification email. The workspace cannot sign in until VerifyEmail.
func (s *Service) Signup(ctx context.Context, in SignupInput) (SignupResult, error) {
	email, err := normaliseEmail(in.Email)
	if err != nil {
		return SignupResult{}, err
	}
	name := strings.TrimSpace(in.CompanyName)
	if name == "" || len(name) > 200 {
		return SignupResult{}, httpx.E(http.StatusBadRequest, "INVALID_NAME",
			"company_name is required and must be at most 200 characters")
	}
	country := strings.ToUpper(strings.TrimSpace(in.Country))
	if country == "" {
		country = "NG"
	}
	if len(country) != 2 || !isLetters(country) {
		return SignupResult{}, httpx.E(http.StatusBadRequest, "INVALID_COUNTRY",
			"country must be a two-letter ISO code, e.g. NG")
	}
	explicitSlug := strings.ToLower(strings.TrimSpace(in.Slug))
	if explicitSlug != "" && !slugPattern.MatchString(explicitSlug) {
		return SignupResult{}, httpx.E(http.StatusBadRequest, "INVALID_SLUG",
			"slug must be 3-40 lowercase letters, digits or hyphens, starting and ending with a letter or digit")
	}
	if !in.AcceptTerms {
		return SignupResult{}, httpx.E(http.StatusBadRequest, "TERMS_NOT_ACCEPTED",
			"accept_terms must be true to create a workspace")
	}
	passwordHash, err := auth.HashPassword(in.Password)
	if err != nil {
		return SignupResult{}, auth.PasswordValidationError(err)
	}
	if s.Mailer == nil {
		return SignupResult{}, httpx.E(http.StatusServiceUnavailable, "EMAIL_NOT_CONFIGURED",
			"email delivery is not configured")
	}

	now := s.now()
	token, tokenHash, err := auth.NewToken()
	if err != nil {
		return SignupResult{}, err
	}
	expiresAt := now.Add(VerificationTTL)

	generated := explicitSlug == ""
	candidates := []string{explicitSlug}
	if generated {
		candidates = slugCandidates(name)
	}

	var res SignupResult
	var chosen string
	for _, candidate := range candidates {
		res = SignupResult{}
		err = store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
			err := tx.QueryRow(ctx, `
				INSERT INTO core.tenants
				    (slug, name, country, currency, status, terms_accepted_at, terms_version, created_at)
				VALUES ($1, $2, $3, 'NGN', 'pending_verification', $4, $5, $4)
				RETURNING id::text, slug, name, country, currency, status, created_at, suspended_at`,
				candidate, name, country, now, s.TermsVersion,
			).Scan(&res.Tenant.ID, &res.Tenant.Slug, &res.Tenant.Name, &res.Tenant.Country,
				&res.Tenant.Currency, &res.Tenant.Status, &res.Tenant.CreatedAt, &res.Tenant.SuspendedAt)
			if err != nil {
				return err
			}
			var adminID string
			err = tx.QueryRow(ctx, `
				INSERT INTO core.users
				    (tenant_id, email, password_hash, role, status, created_at)
				VALUES ($1, $2, $3, 'tenant_admin', 'invited', $4)
				RETURNING id::text`,
				res.Tenant.ID, email, passwordHash, now,
			).Scan(&adminID)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO core.email_verifications
				    (tenant_id, user_id, token_hash, created_at, expires_at)
				VALUES ($1, $2, $3, $4, $5)`,
				res.Tenant.ID, adminID, tokenHash, now, expiresAt,
			); err != nil {
				return err
			}
			return audit.Write(ctx, tx, audit.Event{
				// Platform-level row so deleting an abandoned pending tenant
				// later never hits the audit_events tenant foreign key.
				ActorType:     "system",
				Action:        "tenant.signup_requested",
				SubjectType:   "tenant",
				SubjectID:     res.Tenant.ID,
				After:         map[string]any{"slug": candidate, "name": name, "country": country},
				CorrelationID: reqctx.RequestID(ctx),
			})
		})
		if err == nil {
			chosen = candidate
			break
		}
		if isUniqueViolationOn(err, "tenants_slug_key") {
			if !generated {
				return SignupResult{}, httpx.E(http.StatusConflict, "TENANT_SLUG_TAKEN",
					"workspace slug is already in use")
			}
			continue
		}
		return SignupResult{}, err
	}
	if chosen == "" {
		return SignupResult{}, httpx.E(http.StatusConflict, "TENANT_SLUG_TAKEN",
			"workspace slug is already in use")
	}

	if err := s.sendVerificationEmail(ctx, email, name, token); err != nil {
		s.logger().ErrorContext(ctx, "verification email failed; removing pending signup",
			"tenant_id", res.Tenant.ID, "error", err.Error())
		if derr := s.deletePendingSignup(ctx, res.Tenant.ID); derr != nil {
			s.logger().ErrorContext(ctx, "compensating pending signup delete failed",
				"tenant_id", res.Tenant.ID, "error", derr.Error())
		}
		return SignupResult{}, httpx.E(http.StatusBadGateway, "EMAIL_SEND_FAILED",
			"could not send the verification email; please try again")
	}
	res.Message = "Check your email to verify and activate your workspace."
	return res, nil
}

// VerifyEmail consumes a single-use verification token and activates both the
// pending tenant and its invited first administrator.
func (s *Service) VerifyEmail(ctx context.Context, token string) (VerifyResult, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return VerifyResult{}, invalidVerification()
	}
	now := s.now()
	tokenHash := auth.HashToken(token)

	var out VerifyResult
	err := store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		var tenantID, userID string
		err := tx.QueryRow(ctx, `
			SELECT tenant_id::text, user_id::text
			  FROM core.email_verifications
			 WHERE token_hash = $1`, tokenHash,
		).Scan(&tenantID, &userID)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidVerification()
		}
		if err != nil {
			return err
		}

		// Lock order everywhere is tenant -> user -> token. Cleanup locks
		// tenants before deleting users; resend and verify take the same order
		// so a concurrent sweep cannot delete a workspace being verified.
		var tenantStatus string
		err = tx.QueryRow(ctx,
			`SELECT status FROM core.tenants WHERE id = $1 FOR UPDATE`, tenantID,
		).Scan(&tenantStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidVerification()
		}
		if err != nil {
			return err
		}
		if tenantStatus == "suspended" {
			return httpx.E(http.StatusForbidden, "TENANT_SUSPENDED", "tenant is suspended")
		}
		if tenantStatus != "pending_verification" {
			return invalidVerification()
		}

		var userStatus, userEmail string
		err = tx.QueryRow(ctx, `
			SELECT status, email
			  FROM core.users
			 WHERE id = $1 AND tenant_id = $2
			   FOR UPDATE`, userID, tenantID,
		).Scan(&userStatus, &userEmail)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidVerification()
		}
		if err != nil {
			return err
		}
		if userStatus != "invited" {
			return invalidVerification()
		}

		var evID string
		var expiresAt time.Time
		var consumedAt, supersededAt *time.Time
		err = tx.QueryRow(ctx, `
			SELECT id::text, expires_at, consumed_at, superseded_at
			  FROM core.email_verifications
			 WHERE token_hash = $1 AND tenant_id = $2 AND user_id = $3
			   FOR UPDATE`, tokenHash, tenantID, userID,
		).Scan(&evID, &expiresAt, &consumedAt, &supersededAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidVerification()
		}
		if err != nil {
			return err
		}
		if consumedAt != nil || supersededAt != nil || !expiresAt.After(now) {
			return invalidVerification()
		}

		err = tx.QueryRow(ctx, `
			UPDATE core.tenants
			   SET status = 'active', verified_at = $2
			 WHERE id = $1 AND status = 'pending_verification'
			RETURNING id::text, slug, name, country, currency, status, created_at, suspended_at`,
			tenantID, now,
		).Scan(&out.Tenant.ID, &out.Tenant.Slug, &out.Tenant.Name, &out.Tenant.Country,
			&out.Tenant.Currency, &out.Tenant.Status, &out.Tenant.CreatedAt, &out.Tenant.SuspendedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalidVerification()
		}
		if err != nil {
			return err
		}

		if _, err := tx.Exec(ctx, `
			UPDATE core.users
			   SET status = 'active', email_verified_at = $2
			 WHERE id = $1 AND tenant_id = $3`, userID, now, tenantID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE core.email_verifications
			   SET consumed_at = $2
			 WHERE id = $1`, evID, now); err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      tenantID,
			ActorType:     "user",
			ActorID:       userID,
			Action:        "user.email_verified",
			SubjectType:   "user",
			SubjectID:     userID,
			After:         map[string]any{"email": userEmail, "status": "active"},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      tenantID,
			ActorType:     "user",
			ActorID:       userID,
			Action:        "tenant.activated",
			SubjectType:   "tenant",
			SubjectID:     tenantID,
			After:         map[string]any{"slug": out.Tenant.Slug, "status": "active"},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		out.Verified = true
		return nil
	})
	if err != nil {
		return VerifyResult{}, err
	}
	return out, nil
}

// ResendVerification reissues a pending workspace's verification token. The
// caller always answers 202 for a valid request, whether or not the workspace
// exists, so the endpoint cannot enumerate accounts. Per-user cooldown and
// daily caps skip sending silently; delivery failures are logged and the
// previous token is restored, again without a distinguishable response.
func (s *Service) ResendVerification(ctx context.Context, in ResendInput) error {
	email, err := normaliseEmail(in.Email)
	if err != nil {
		return err
	}
	slug := strings.ToLower(strings.TrimSpace(in.TenantSlug))
	if !slugPattern.MatchString(slug) {
		return httpx.E(http.StatusBadRequest, "INVALID_SLUG",
			"tenant_slug must be 3-40 lowercase letters, digits or hyphens, starting and ending with a letter or digit")
	}
	if s.Mailer == nil {
		return httpx.E(http.StatusServiceUnavailable, "EMAIL_NOT_CONFIGURED",
			"email delivery is not configured")
	}

	now := s.now()
	token, tokenHash, err := auth.NewToken()
	if err != nil {
		return err
	}
	expiresAt := now.Add(VerificationTTL)

	var (
		send       bool
		tenantID   string
		tenantName string
		newID      string
		priorID    string
		recipient  string
	)
	// A single platform transaction is used because a pending tenant's audit
	// row must be platform-level (tenant_id NULL): the tenant may later be
	// deleted by cleanup, and audit rows for active tenants are readable only
	// in their tenant context.
	err = store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		var tenantStatus string
		err := tx.QueryRow(ctx,
			`SELECT id::text, name, status FROM core.tenants WHERE lower(slug) = $1 FOR UPDATE`, slug,
		).Scan(&tenantID, &tenantName, &tenantStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if tenantStatus != "pending_verification" {
			return nil
		}

		var userID, userEmail, userStatus string
		err = tx.QueryRow(ctx, `
			SELECT id::text, email, status
			  FROM core.users
			 WHERE tenant_id = $1 AND lower(email) = $2
			   FOR UPDATE`, tenantID, email,
		).Scan(&userID, &userEmail, &userStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if userStatus != "invited" {
			return nil
		}

		var latest time.Time
		err = tx.QueryRow(ctx, `
			SELECT created_at FROM core.email_verifications
			 WHERE user_id = $1 AND tenant_id = $2
			 ORDER BY created_at DESC LIMIT 1`, userID, tenantID,
		).Scan(&latest)
		if err == nil && now.Sub(latest) < ResendCooldown {
			return nil
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var recent int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM core.email_verifications
			 WHERE user_id = $1 AND tenant_id = $2 AND created_at > $3`,
			userID, tenantID, now.Add(-24*time.Hour),
		).Scan(&recent); err != nil {
			return err
		}
		if recent >= MaxVerificationEmailsPerDay {
			return nil
		}

		err = tx.QueryRow(ctx, `
			SELECT id::text FROM core.email_verifications
			 WHERE user_id = $1 AND tenant_id = $2
			   AND consumed_at IS NULL AND superseded_at IS NULL
			   FOR UPDATE`, userID, tenantID,
		).Scan(&priorID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE core.email_verifications
			   SET superseded_at = $3
			 WHERE user_id = $1 AND tenant_id = $2
			   AND consumed_at IS NULL AND superseded_at IS NULL`,
			userID, tenantID, now); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.email_verifications
			    (tenant_id, user_id, token_hash, created_at, expires_at)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id::text`,
			tenantID, userID, tokenHash, now, expiresAt,
		).Scan(&newID); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			ActorType:     "system",
			Action:        "tenant.verification_reissued",
			SubjectType:   "tenant",
			SubjectID:     tenantID,
			After:         map[string]any{"slug": slug},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		send = true
		recipient = userEmail
		return nil
	})
	if err != nil {
		return err
	}
	if !send {
		return nil
	}

	if err := s.sendVerificationEmail(ctx, recipient, tenantName, token); err != nil {
		s.logger().ErrorContext(ctx, "verification resend failed; restoring previous token",
			"tenant_id", tenantID, "error", err.Error())
		restoreErr := store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx,
				`DELETE FROM core.email_verifications WHERE id = $1 AND tenant_id = $2`,
				newID, tenantID); err != nil {
				return err
			}
			if priorID != "" {
				_, err := tx.Exec(ctx, `
					UPDATE core.email_verifications
					   SET superseded_at = NULL
					 WHERE id = $1 AND tenant_id = $2 AND consumed_at IS NULL`,
					priorID, tenantID)
				return err
			}
			return nil
		})
		if restoreErr != nil {
			s.logger().ErrorContext(ctx, "restoring previous verification token failed",
				"tenant_id", tenantID, "error", restoreErr.Error())
		}
		return nil
	}
	return nil
}

// ExpirePendingSignups deletes unverified workspaces whose most recent
// verification email is older than PendingSignupRetention, releasing their
// slugs. Active and suspended tenants are never touched.
func (s *Service) ExpirePendingSignups(ctx context.Context) (int, error) {
	cutoff := s.now().Add(-PendingSignupRetention)
	type expired struct {
		id   string
		slug string
	}
	var items []expired
	err := store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT t.id::text, t.slug
			  FROM core.tenants t
			 WHERE t.status = 'pending_verification'
			   AND t.created_at <= $1
			   AND NOT EXISTS (
			       SELECT 1 FROM core.email_verifications ev
			        WHERE ev.tenant_id = t.id AND ev.created_at > $1
			   )
			   FOR UPDATE OF t`, cutoff)
		if err != nil {
			return err
		}
		for rows.Next() {
			var it expired
			if err := rows.Scan(&it.id, &it.slug); err != nil {
				rows.Close()
				return err
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		if len(items) == 0 {
			return nil
		}
		// Re-check each locked tenant in a fresh statement: a conversion or
		// resend that committed while we waited for the row lock adds a fresh
		// email row or flips status, and must win.
		ids := make([]string, 0, len(items))
		for _, it := range items {
			var stillExpired bool
			if err := tx.QueryRow(ctx, `
				SELECT (t.status = 'pending_verification')
				       AND NOT EXISTS (
				           SELECT 1 FROM core.email_verifications ev
				            WHERE ev.tenant_id = t.id AND ev.created_at > $2
				       )
				  FROM core.tenants t
				 WHERE t.id = $1`, it.id, cutoff,
			).Scan(&stillExpired); err != nil {
				return err
			}
			if stillExpired {
				ids = append(ids, it.id)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM core.users WHERE tenant_id = ANY($1::uuid[])`, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM core.tenants WHERE id = ANY($1::uuid[]) AND status = 'pending_verification'`,
			ids); err != nil {
			return err
		}
		kept := make([]expired, 0, len(ids))
		keptIDs := make(map[string]bool, len(ids))
		for _, id := range ids {
			keptIDs[id] = true
		}
		for _, it := range items {
			if keptIDs[it.id] {
				kept = append(kept, it)
			}
		}
		items = kept
		for _, it := range items {
			if err := audit.Write(ctx, tx, audit.Event{
				ActorType:     "system",
				Action:        "tenant.signup_expired",
				SubjectType:   "tenant",
				SubjectID:     it.id,
				After:         map[string]any{"slug": it.slug},
				CorrelationID: reqctx.RequestID(ctx),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return len(items), nil
}

// GetOnboarding returns the company profile state and the derived
// getting-started checklist for any authenticated tenant user.
func (s *Service) GetOnboarding(ctx context.Context, actor auth.Principal) (OnboardingView, error) {
	if actor.Kind != auth.KindUser {
		return OnboardingView{}, httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant user only")
	}
	var view OnboardingView
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		var loadErr error
		view, loadErr = loadOnboarding(ctx, tx, actor)
		return loadErr
	})
	if err != nil {
		return OnboardingView{}, err
	}
	return view, nil
}

// UpdateOnboardingProfile patches the caller's full name and the tenant's
// company profile in one transaction. Tenant administrators only.
func (s *Service) UpdateOnboardingProfile(ctx context.Context, actor auth.Principal, in UpdateProfileInput, rec *idem.Recorder) (OnboardingView, error) {
	if actor.Kind != auth.KindUser || actor.Role != "tenant_admin" {
		return OnboardingView{}, httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant administrator only")
	}
	patch, err := validateProfileInput(in)
	if err != nil {
		return OnboardingView{}, err
	}

	var view OnboardingView
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		before, err := loadProfileForUpdate(ctx, tx, actor)
		if err != nil {
			return err
		}
		after := before
		if patch.fullName != nil {
			if _, err := tx.Exec(ctx,
				`UPDATE core.users SET full_name = $3 WHERE id = $1 AND tenant_id = $2`,
				actor.UserID, actor.TenantID, *patch.fullName); err != nil {
				return err
			}
			after.FullName = *patch.fullName
		}
		if patch.companyType != nil {
			after.CompanyType = patch.companyType
		}
		if patch.businessPhone != nil {
			after.BusinessPhone = patch.businessPhone
		}
		if patch.city != nil {
			after.City = patch.city
		}
		if patch.state != nil {
			after.State = patch.state
		}
		if patch.timezone != nil {
			after.Timezone = *patch.timezone
		}
		if patch.legalNameSet {
			after.LegalName = patch.legalName
		}
		if patch.fleetBandSet {
			after.FleetSizeBand = patch.fleetBand
		}

		if _, err := tx.Exec(ctx, `
			UPDATE core.tenants
			   SET legal_name = $2,
			       company_type = $3,
			       business_phone = $4,
			       city = $5,
			       state = $6,
			       timezone = $7,
			       fleet_size_band = $8
			 WHERE id = $1`,
			actor.TenantID, after.LegalName, after.CompanyType, after.BusinessPhone,
			after.City, after.State, after.Timezone, after.FleetSizeBand,
		); err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "tenant.profile_updated",
			SubjectType:   "tenant",
			SubjectID:     actor.TenantID,
			Before:        profileAuditMap(before),
			After:         profileAuditMap(after),
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}

		view, err = loadOnboarding(ctx, tx, actor)
		if err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, view)
	})
	if err != nil {
		return OnboardingView{}, err
	}
	return view, nil
}

func loadOnboarding(ctx context.Context, tx pgx.Tx, actor auth.Principal) (OnboardingView, error) {
	var view OnboardingView
	p := &view.Profile
	err := tx.QueryRow(ctx, `
		SELECT t.id::text, t.slug, t.name, t.legal_name, t.country, t.currency,
		       t.company_type, t.business_phone, t.city, t.state, t.timezone,
		       t.fleet_size_band, u.full_name
		  FROM core.tenants t
		  JOIN core.users u ON u.id = $2 AND u.tenant_id = t.id
		 WHERE t.id = $1`, actor.TenantID, actor.UserID,
	).Scan(
		&p.TenantID, &p.Slug, &p.Name, &p.LegalName, &p.Country, &p.Currency,
		&p.CompanyType, &p.BusinessPhone, &p.City, &p.State, &p.Timezone,
		&p.FleetSizeBand, &p.FullName)
	if errors.Is(err, pgx.ErrNoRows) {
		return OnboardingView{}, httpx.E(http.StatusNotFound, "USER_NOT_FOUND", "user not found")
	}
	if err != nil {
		return OnboardingView{}, err
	}

	var hasVehicle, hasDriver, hasTeammate, hasDelivery bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM core.vehicles WHERE tenant_id = $1),
		       EXISTS (SELECT 1 FROM core.drivers WHERE tenant_id = $1),
		       EXISTS (SELECT 1 FROM core.users
		                WHERE tenant_id = $1 AND id <> $2 AND status <> 'deactivated'),
		       EXISTS (SELECT 1 FROM core.deliveries WHERE tenant_id = $1)`,
		actor.TenantID, actor.UserID,
	).Scan(&hasVehicle, &hasDriver, &hasTeammate, &hasDelivery)
	if err != nil {
		return OnboardingView{}, err
	}

	view.ProfileComplete = p.Complete()
	view.Checklist = []ChecklistItem{
		{Key: "add_vehicle", Label: "Add your first vehicle", Done: hasVehicle, Method: "POST", Path: "/v1/vehicles"},
		{Key: "add_driver", Label: "Add your first driver", Done: hasDriver, Method: "POST", Path: "/v1/drivers"},
		{Key: "invite_team_member", Label: "Invite a team member", Done: hasTeammate, Method: "POST", Path: "/v1/users"},
		{Key: "create_delivery", Label: "Create your first delivery", Done: hasDelivery, Method: "POST", Path: "/v1/deliveries"},
	}
	return view, nil
}

func loadProfileForUpdate(ctx context.Context, tx pgx.Tx, actor auth.Principal) (Profile, error) {
	var p Profile
	err := tx.QueryRow(ctx, `
		SELECT id::text, slug, name, legal_name, country, currency,
		       company_type, business_phone, city, state, timezone, fleet_size_band
		  FROM core.tenants
		 WHERE id = $1
		   FOR UPDATE`, actor.TenantID,
	).Scan(
		&p.TenantID, &p.Slug, &p.Name, &p.LegalName, &p.Country, &p.Currency,
		&p.CompanyType, &p.BusinessPhone, &p.City, &p.State, &p.Timezone, &p.FleetSizeBand)
	if errors.Is(err, pgx.ErrNoRows) {
		return Profile{}, httpx.E(http.StatusNotFound, "TENANT_NOT_FOUND", "tenant not found")
	}
	if err != nil {
		return Profile{}, err
	}
	if err := tx.QueryRow(ctx,
		`SELECT full_name FROM core.users WHERE id = $1 AND tenant_id = $2`,
		actor.UserID, actor.TenantID,
	).Scan(&p.FullName); err != nil {
		return Profile{}, err
	}
	return p, nil
}

type profilePatch struct {
	fullName      *string
	companyType   *string
	businessPhone *string
	city          *string
	state         *string
	timezone      *string
	legalNameSet  bool
	legalName     *string
	fleetBandSet  bool
	fleetBand     *string
}

func validateProfileInput(in UpdateProfileInput) (profilePatch, error) {
	var p profilePatch
	if in.FullName != nil {
		v := strings.TrimSpace(*in.FullName)
		if v == "" || len(v) > 200 {
			return p, httpx.E(http.StatusBadRequest, "INVALID_FULL_NAME",
				"full_name is required and must be at most 200 characters")
		}
		p.fullName = &v
	}
	if in.CompanyType != nil {
		v := strings.ToLower(strings.TrimSpace(*in.CompanyType))
		if !validCompanyType(v) {
			return p, httpx.E(http.StatusBadRequest, "INVALID_COMPANY_TYPE",
				"company_type must be fleet_operator, freight_forwarder, shipper or other")
		}
		p.companyType = &v
	}
	if in.BusinessPhone != nil {
		v := strings.TrimSpace(*in.BusinessPhone)
		if !validPhone(v) {
			return p, httpx.E(http.StatusBadRequest, "INVALID_PHONE",
				"business_phone must contain 7-15 digits and only digits, spaces, +, -, parentheses or dots")
		}
		p.businessPhone = &v
	}
	if in.City != nil {
		v := strings.TrimSpace(*in.City)
		if v == "" || len(v) > 100 {
			return p, httpx.E(http.StatusBadRequest, "INVALID_CITY",
				"city is required and must be at most 100 characters")
		}
		p.city = &v
	}
	if in.State != nil {
		v := strings.TrimSpace(*in.State)
		if v == "" || len(v) > 100 {
			return p, httpx.E(http.StatusBadRequest, "INVALID_STATE",
				"state is required and must be at most 100 characters")
		}
		p.state = &v
	}
	if in.Timezone != nil {
		v := strings.TrimSpace(*in.Timezone)
		if v == "" || len(v) > 64 {
			return p, httpx.E(http.StatusBadRequest, "INVALID_TIMEZONE",
				"timezone must be a valid IANA name such as Africa/Lagos")
		}
		if _, err := time.LoadLocation(v); err != nil {
			return p, httpx.E(http.StatusBadRequest, "INVALID_TIMEZONE",
				"timezone must be a valid IANA name such as Africa/Lagos")
		}
		p.timezone = &v
	}
	if in.LegalName != nil {
		p.legalNameSet = true
		v := strings.TrimSpace(*in.LegalName)
		if len(v) > 200 {
			return p, httpx.E(http.StatusBadRequest, "INVALID_LEGAL_NAME",
				"legal_name must be at most 200 characters")
		}
		if v != "" {
			p.legalName = &v
		}
	}
	if in.FleetSizeBand != nil {
		p.fleetBandSet = true
		v := strings.TrimSpace(*in.FleetSizeBand)
		if v != "" {
			if !validFleetSizeBand(v) {
				return p, httpx.E(http.StatusBadRequest, "INVALID_FLEET_SIZE_BAND",
					"fleet_size_band must be one of 1-5, 6-20, 21-100 or 100+")
			}
			p.fleetBand = &v
		}
	}
	if p.fullName == nil && p.companyType == nil && p.businessPhone == nil &&
		p.city == nil && p.state == nil && p.timezone == nil &&
		!p.legalNameSet && !p.fleetBandSet {
		return p, httpx.E(http.StatusBadRequest, "VALIDATION", "at least one profile field is required")
	}
	return p, nil
}

func profileAuditMap(p Profile) map[string]any {
	return map[string]any{
		"full_name":       p.FullName,
		"legal_name":      p.LegalName,
		"company_type":    p.CompanyType,
		"business_phone":  p.BusinessPhone,
		"city":            p.City,
		"state":           p.State,
		"timezone":        p.Timezone,
		"fleet_size_band": p.FleetSizeBand,
	}
}

func validCompanyType(v string) bool {
	return v == "fleet_operator" || v == "freight_forwarder" || v == "shipper" || v == "other"
}

func validFleetSizeBand(v string) bool {
	return v == "1-5" || v == "6-20" || v == "21-100" || v == "100+"
}

func validPhone(v string) bool {
	if v == "" || len(v) > 40 {
		return false
	}
	digits := 0
	for _, r := range v {
		switch {
		case r >= '0' && r <= '9':
			digits++
		case r == '+' || r == '-' || r == '(' || r == ')' || r == ' ' || r == '.':
		default:
			return false
		}
	}
	return digits >= 7 && digits <= 15
}

// sendVerificationEmail builds the one verification link and sends it through
// the configured mailer. The token appears only in this message and never in
// an API response or the database.
func (s *Service) sendVerificationEmail(ctx context.Context, to, companyName, token string) error {
	if s.Mailer == nil {
		return errors.New("mailer is not configured")
	}
	base := strings.TrimRight(s.AppURL, "/")
	if base == "" {
		base = "http://localhost:3000"
	}
	link := base + "/verify-email?token=" + url.QueryEscape(token)
	text := fmt.Sprintf(
		"Hi,\n\nVerify your email to activate the ORBIT workspace for %s:\n\n%s\n\n"+
			"This link expires in 24 hours and can be used once. If you did not create this account, you can ignore this email.\n\n- ORBIT\n",
		companyName, link)
	htmlBody := fmt.Sprintf(
		`<p>Hi,</p><p>Verify your email to activate the ORBIT workspace for <strong>%s</strong>:</p>`+
			`<p><a href="%s">Verify my email</a></p>`+
			`<p>This link expires in 24 hours and can be used once. If you did not create this account, you can ignore this email.</p>`+
			`<p>- ORBIT</p>`,
		html.EscapeString(companyName), html.EscapeString(link))
	return s.Mailer.Send(ctx, mail.Message{
		To:      to,
		Subject: "Verify your ORBIT email",
		Text:    text,
		HTML:    htmlBody,
	})
}

func (s *Service) deletePendingSignup(ctx context.Context, tenantID string) error {
	return store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`DELETE FROM core.users WHERE tenant_id = $1`, tenantID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`DELETE FROM core.tenants WHERE id = $1 AND status = 'pending_verification'`, tenantID)
		return err
	})
}

// slugify turns a company name into a URL-safe workspace slug.
func slugify(name string) string {
	var b strings.Builder
	prevHyphen := false
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			if b.Len() >= 40 {
				break
			}
			b.WriteRune(r)
			prevHyphen = false
			continue
		}
		if b.Len() == 0 || prevHyphen {
			continue
		}
		prevHyphen = true
		b.WriteByte('-')
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if len(s) < 3 {
		return "logistics"
	}
	return s
}

func slugCandidates(name string) []string {
	base := slugify(name)
	out := []string{base}
	for i := 2; i <= 20; i++ {
		suffix := fmt.Sprintf("-%d", i)
		prefix := base
		if len(prefix)+len(suffix) > 40 {
			prefix = strings.TrimRight(prefix[:40-len(suffix)], "-")
		}
		cand := prefix + suffix
		if slugPattern.MatchString(cand) {
			out = append(out, cand)
		}
	}
	return out
}

func invalidVerification() error {
	return httpx.E(http.StatusBadRequest, "INVALID_VERIFICATION",
		"verification link is invalid, expired or already used")
}

func isUniqueViolationOn(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == constraint
}
