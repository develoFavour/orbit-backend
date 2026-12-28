package auth

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core/audit"
	"github.com/develoFavour/orbit-backend/internal/core/store"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

const (
	// SessionTTL is the lifetime of an opaque bearer token (ADR-0004).
	SessionTTL = 12 * time.Hour
	// SessionSlideThreshold: when less than this remains, using the token
	// extends it back to SessionTTL.
	SessionSlideThreshold = 6 * time.Hour
	// ActivationTTL is how long a one-time activation secret for the first
	// tenant administrator stays valid.
	ActivationTTL = 72 * time.Hour

	// KindUser and KindPlatform are the two principal kinds.
	KindUser     = "user"
	KindPlatform = "platform_admin"
)

// Principal is the authenticated caller resolved from a bearer token.
type Principal struct {
	Kind       string
	TokenHash  []byte
	UserID     string
	TenantID   string
	TenantSlug string
	Email      string
	Role       string
}

// Service resolves sessions. It is the only place that authenticates a token.
type Service struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// LoginUser checks a tenant slug, email and password and opens a session.
func (s *Service) LoginUser(ctx context.Context, tenantSlug, email, password string) (string, Principal, error) {
	slug := strings.ToLower(strings.TrimSpace(tenantSlug))
	em := strings.ToLower(strings.TrimSpace(email))

	var tenantID, tenantStatus string
	err := store.WithSystem(ctx, s.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT id::text, status FROM core.tenants WHERE lower(slug) = $1`, slug,
		).Scan(&tenantID, &tenantStatus)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(dummyHash, password)
		return "", Principal{}, invalidCredentials()
	}
	if err != nil {
		return "", Principal{}, err
	}

	var userID, role, userStatus, hash string
	err = store.WithTenant(ctx, s.Pool, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT id::text, role, status, password_hash
			   FROM core.users
			  WHERE tenant_id = $1 AND lower(email) = $2`, tenantID, em,
		).Scan(&userID, &role, &userStatus, &hash)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(dummyHash, password)
		return "", Principal{}, invalidCredentials()
	}
	if err != nil {
		return "", Principal{}, err
	}

	if hash == "" {
		// Invited users have no password yet; still spend argon time so the
		// response time does not reveal the account state.
		_, _ = VerifyPassword(dummyHash, password)
		if tenantStatus == "pending_verification" {
			return "", Principal{}, tenantAccessError(tenantStatus)
		}
		if userStatus == "invited" {
			return "", Principal{}, httpx.E(http.StatusForbidden, "USER_NOT_ACTIVATED",
				"the account has not been activated yet")
		}
		return "", Principal{}, invalidCredentials()
	}
	verified, verr := VerifyPassword(hash, password)
	if verr != nil || !verified {
		return "", Principal{}, invalidCredentials()
	}
	if tenantStatus != "active" {
		return "", Principal{}, tenantAccessError(tenantStatus)
	}
	switch userStatus {
	case "active":
	case "invited":
		if tenantStatus == "pending_verification" {
			return "", Principal{}, tenantAccessError(tenantStatus)
		}
		return "", Principal{}, httpx.E(http.StatusForbidden, "USER_NOT_ACTIVATED",
			"the account has not been activated yet")
	default:
		return "", Principal{}, httpx.E(http.StatusForbidden, "USER_DEACTIVATED", "user is deactivated")
	}

	now := s.now()
	var token string
	var tokenHash []byte
	err = store.WithTenant(ctx, s.Pool, tenantID, func(tx pgx.Tx) error {
		var ierr error
		token, tokenHash, ierr = insertUserSession(ctx, tx, userID, tenantID, now)
		return ierr
	})
	if err != nil {
		return "", Principal{}, err
	}

	return token, Principal{
		Kind:       KindUser,
		TokenHash:  tokenHash,
		UserID:     userID,
		TenantID:   tenantID,
		TenantSlug: slug,
		Email:      em,
		Role:       role,
	}, nil
}

func invalidCredentials() error {
	return httpx.E(http.StatusUnauthorized, "INVALID_CREDENTIALS", "invalid tenant, email or password")
}

func tenantAccessError(status string) error {
	if status == "pending_verification" {
		return httpx.E(http.StatusForbidden, "TENANT_PENDING_VERIFICATION",
			"verify your email before signing in")
	}
	return httpx.E(http.StatusForbidden, "TENANT_SUSPENDED", "tenant is suspended")
}

func insertUserSession(ctx context.Context, tx pgx.Tx, userID, tenantID string, now time.Time) (string, []byte, error) {
	token, tokenHash, err := NewToken()
	if err != nil {
		return "", nil, err
	}
	_, err = tx.Exec(ctx,
		`INSERT INTO core.sessions (token_hash, user_id, tenant_id, created_at, last_seen_at, expires_at)
		 VALUES ($1, $2, $3, $4, $4, $5)`,
		tokenHash, userID, tenantID, now, now.Add(SessionTTL),
	)
	if err != nil {
		return "", nil, err
	}
	return token, tokenHash, nil
}

// ActivateUser consumes a one-time activation secret, sets the user's password
// and opens a session (UC-01). The same generic error is returned for an
// unknown tenant/user, a reused secret or an expired secret.
func (s *Service) ActivateUser(ctx context.Context, tenantSlug, email, secret, password string) (string, Principal, error) {
	invalid := func() error {
		return httpx.E(http.StatusBadRequest, "INVALID_ACTIVATION",
			"activation secret is invalid or has expired")
	}

	slug := strings.ToLower(strings.TrimSpace(tenantSlug))
	em := strings.ToLower(strings.TrimSpace(email))
	if secret == "" {
		return "", Principal{}, invalid()
	}
	hash, err := HashPassword(password)
	if err != nil {
		return "", Principal{}, PasswordValidationError(err)
	}

	var tenantID, tenantStatus string
	err = store.WithSystem(ctx, s.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT id::text, status FROM core.tenants WHERE lower(slug) = $1`, slug,
		).Scan(&tenantID, &tenantStatus)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", Principal{}, invalid()
	}
	if err != nil {
		return "", Principal{}, err
	}
	if tenantStatus != "active" {
		return "", Principal{}, tenantAccessError(tenantStatus)
	}

	now := s.now()
	secretHash := HashToken(secret)
	var (
		token     string
		tokenHash []byte
		p         Principal
	)
	err = store.WithTenant(ctx, s.Pool, tenantID, func(tx pgx.Tx) error {
		var (
			userID, role, status, storedEmail string
			storedHash                        []byte
			expiresAt                         *time.Time
		)
		err = tx.QueryRow(ctx, `
			SELECT id::text, role, status, email, activation_token_hash, activation_expires_at
			  FROM core.users
			 WHERE tenant_id = $1 AND lower(email) = $2
			   FOR UPDATE`, tenantID, em,
		).Scan(&userID, &role, &status, &storedEmail, &storedHash, &expiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return invalid()
		}
		if err != nil {
			return err
		}
		if status != "invited" || len(storedHash) == 0 || expiresAt == nil ||
			!expiresAt.After(now) || subtle.ConstantTimeCompare(storedHash, secretHash) != 1 {
			return invalid()
		}

		if _, err := tx.Exec(ctx, `
			UPDATE core.users
			   SET password_hash = $3,
			       status = 'active',
			       activation_token_hash = NULL,
			       activation_expires_at = NULL
			 WHERE id = $1 AND tenant_id = $2`, userID, tenantID, hash,
		); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      tenantID,
			ActorType:     "user",
			ActorID:       userID,
			Action:        "user.activated",
			SubjectType:   "user",
			SubjectID:     userID,
			After:         map[string]any{"email": storedEmail, "status": "active"},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}

		var ierr error
		token, tokenHash, ierr = insertUserSession(ctx, tx, userID, tenantID, now)
		if ierr != nil {
			return ierr
		}
		p = Principal{
			Kind:       KindUser,
			TokenHash:  tokenHash,
			UserID:     userID,
			TenantID:   tenantID,
			TenantSlug: slug,
			Email:      storedEmail,
			Role:       role,
		}
		return nil
	})
	if err != nil {
		return "", Principal{}, err
	}
	return token, p, nil
}

// LoginPlatform opens a session for a platform administrator.
func (s *Service) LoginPlatform(ctx context.Context, email, password string) (string, Principal, error) {
	em := strings.ToLower(strings.TrimSpace(email))

	var adminID, status, hash string
	err := store.WithSystem(ctx, s.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT id::text, status, password_hash FROM core.platform_admins WHERE lower(email) = $1`, em,
		).Scan(&adminID, &status, &hash)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		_, _ = VerifyPassword(dummyHash, password)
		return "", Principal{}, httpx.E(http.StatusUnauthorized, "INVALID_CREDENTIALS",
			"invalid email or password")
	}
	if err != nil {
		return "", Principal{}, err
	}

	ok, verr := VerifyPassword(hash, password)
	if verr != nil || !ok {
		return "", Principal{}, httpx.E(http.StatusUnauthorized, "INVALID_CREDENTIALS",
			"invalid email or password")
	}
	if status != "active" {
		return "", Principal{}, httpx.E(http.StatusForbidden, "ACCOUNT_DEACTIVATED", "account is deactivated")
	}

	token, tokenHash, err := NewToken()
	if err != nil {
		return "", Principal{}, err
	}
	now := s.now()
	err = store.WithSystem(ctx, s.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx,
			`INSERT INTO core.platform_sessions
			     (token_hash, platform_admin_id, created_at, last_seen_at, expires_at)
			 VALUES ($1, $2, $3, $3, $4)`,
			tokenHash, adminID, now, now.Add(SessionTTL),
		)
		return err
	})
	if err != nil {
		return "", Principal{}, err
	}

	return token, Principal{
		Kind:      KindPlatform,
		TokenHash: tokenHash,
		UserID:    adminID,
		Email:     em,
		Role:      KindPlatform,
	}, nil
}

// Resolve turns a presented token into a Principal, sliding the expiry when
// the session is past its halfway point. A revoked session, deactivated user
// or suspended tenant is rejected on the very next request (ADR-0004).
func (s *Service) Resolve(ctx context.Context, token string) (Principal, error) {
	if token == "" {
		return Principal{}, httpx.E(http.StatusUnauthorized, "UNAUTHENTICATED", "missing bearer token")
	}
	tokenHash := HashToken(token)
	now := s.now()

	var p Principal
	err := store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		var (
			userStatus, tenantStatus, adminStatus string
			expires                               time.Time
		)

		err := tx.QueryRow(ctx, `
			SELECT s.user_id::text, s.tenant_id::text, u.email, u.role, u.status,
			       t.status, t.slug, s.expires_at
			  FROM core.sessions s
			  JOIN core.users u ON u.id = s.user_id
			  JOIN core.tenants t ON t.id = s.tenant_id
			 WHERE s.token_hash = $1 AND s.revoked_at IS NULL AND s.expires_at > $2`,
			tokenHash, now,
		).Scan(&p.UserID, &p.TenantID, &p.Email, &p.Role, &userStatus, &tenantStatus, &p.TenantSlug, &expires)

		if err == nil {
			if tenantStatus != "active" {
				return tenantAccessError(tenantStatus)
			}
			if userStatus != "active" {
				return httpx.E(http.StatusForbidden, "USER_DEACTIVATED", "user is deactivated")
			}
			p.Kind = KindUser
			p.TokenHash = tokenHash
			return slideSession(ctx, tx, "core.sessions", tokenHash, now, expires)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		err = tx.QueryRow(ctx, `
			SELECT ps.platform_admin_id::text, pa.email, pa.status, ps.expires_at
			  FROM core.platform_sessions ps
			  JOIN core.platform_admins pa ON pa.id = ps.platform_admin_id
			 WHERE ps.token_hash = $1 AND ps.revoked_at IS NULL AND ps.expires_at > $2`,
			tokenHash, now,
		).Scan(&p.UserID, &p.Email, &adminStatus, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusUnauthorized, "UNAUTHENTICATED", "invalid or expired session")
		}
		if err != nil {
			return err
		}
		if adminStatus != "active" {
			return httpx.E(http.StatusForbidden, "ACCOUNT_DEACTIVATED", "account is deactivated")
		}
		p.Kind = KindPlatform
		p.Role = KindPlatform
		p.TokenHash = tokenHash
		return slideSession(ctx, tx, "core.platform_sessions", tokenHash, now, expires)
	})
	if err != nil {
		return Principal{}, err
	}
	return p, nil
}

// slideSession updates last_seen_at and extends the expiry when fewer than
// SessionSlideThreshold remain. The table name is a constant supplied only by
// this file, never by a caller.
func slideSession(ctx context.Context, tx pgx.Tx, table string, hash []byte, now, expires time.Time) error {
	newExpiry := expires
	if expires.Sub(now) < SessionSlideThreshold {
		newExpiry = now.Add(SessionTTL)
	}
	query := `UPDATE ` + table + ` SET last_seen_at = $2, expires_at = $3 WHERE token_hash = $1`
	_, err := tx.Exec(ctx, query, hash, now, newExpiry)
	return err
}

// Logout revokes the presented session (user or platform). It is idempotent:
// logging out twice is not an error.
func (s *Service) Logout(ctx context.Context, token string) error {
	if token == "" {
		return httpx.E(http.StatusUnauthorized, "UNAUTHENTICATED", "missing bearer token")
	}
	return s.LogoutHash(ctx, HashToken(token))
}

// LogoutHash revokes a session by its stored hash. Logging out twice is not an error.
func (s *Service) LogoutHash(ctx context.Context, tokenHash []byte) error {
	now := s.now()
	return store.WithPlatform(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`UPDATE core.sessions SET revoked_at = $2 WHERE token_hash = $1 AND revoked_at IS NULL`,
			tokenHash, now,
		); err != nil {
			return err
		}
		_, err := tx.Exec(ctx,
			`UPDATE core.platform_sessions SET revoked_at = $2 WHERE token_hash = $1 AND revoked_at IS NULL`,
			tokenHash, now,
		)
		return err
	})
}
