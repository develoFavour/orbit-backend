package money

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core/audit"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/core/store"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

// Obligation is the derived read model of one payment obligation. Status is
// replayed from the latest event in core.obligation_events by the view; DueAt
// and Overdue are computed at read time and never stored (D-09, D-30, FR-37,
// FR-38).
type Obligation struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	DeliveryID    string     `json:"delivery_id"`
	GrantID       *string    `json:"grant_id,omitempty"`
	PayerTenantID string     `json:"payer_tenant_id"`
	PayeeTenantID string     `json:"payee_tenant_id"`
	AmountMinor   int64      `json:"amount_minor"`
	Currency      string     `json:"currency"`
	TermDays      int        `json:"term_days"`
	Status        string     `json:"status"`
	StatusAt      time.Time  `json:"status_at"`
	DueAt         *time.Time `json:"due_at,omitempty"`
	Overdue       bool       `json:"overdue"`
	CreatedAt     time.Time  `json:"created_at"`
}

// Money returns the obligation amount as the shared Money value.
func (o Obligation) Money() Money {
	return Money{AmountMinor: o.AmountMinor, Currency: Currency(o.Currency)}
}

// ObligationEvent is one append-only log row. EventType is the raw recorded
// event (for example BORN); Obligation.Status is the derived state name.
type ObligationEvent struct {
	ID            string          `json:"id"`
	ObligationID  string          `json:"obligation_id"`
	Seq           int             `json:"seq"`
	EventType     string          `json:"event_type"`
	ActorTenantID *string         `json:"actor_tenant_id,omitempty"`
	ActorUserID   *string         `json:"actor_user_id,omitempty"`
	At            time.Time       `json:"at"`
	Payload       json.RawMessage `json:"payload"`
}

// Claim is one payment claim recorded by the payer. It is evidence, not a
// movement of money (D-05, D-31).
type Claim struct {
	ID           string    `json:"id"`
	ObligationID string    `json:"obligation_id"`
	AmountMinor  int64     `json:"amount_minor"`
	Currency     string    `json:"currency"`
	Reference    string    `json:"reference"`
	ClaimedBy    string    `json:"claimed_by"`
	ClaimedAt    time.Time `json:"claimed_at"`
}

// ObligationDetail is the record plus its full event log and claim history.
type ObligationDetail struct {
	Obligation Obligation        `json:"obligation"`
	Events     []ObligationEvent `json:"events"`
	Claims     []Claim           `json:"claims"`
}

// ClaimInput is the body of POST /v1/obligations/{obligationID}/claims.
type ClaimInput struct {
	AmountMinor *int64 `json:"amount_minor"`
	Currency    string `json:"currency,omitempty"`
	Reference   string `json:"reference"`
}

// ClaimResult carries the new claim and the replayed obligation state.
type ClaimResult struct {
	Claim      Claim      `json:"claim"`
	Obligation Obligation `json:"obligation"`
}

// Service holds the bookkeeping operations. Every method opens its own
// transaction with the caller's tenant applied.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service
	Now  func() time.Time
}

// NewService wires a money service.
func NewService(pool *pgxpool.Pool, authSvc *auth.Service) *Service {
	return &Service{Pool: pool, Auth: authSvc, Now: time.Now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

const obligationColumns = `id::text, kind, delivery_id::text, grant_id::text,
	payer_tenant_id::text, payee_tenant_id::text, amount_minor, currency::text,
	term_days, created_at, status, status_at, due_at, overdue`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanObligation(row rowScanner) (Obligation, error) {
	var out Obligation
	err := row.Scan(
		&out.ID, &out.Kind, &out.DeliveryID, &out.GrantID,
		&out.PayerTenantID, &out.PayeeTenantID, &out.AmountMinor,
		&out.Currency, &out.TermDays, &out.CreatedAt,
		&out.Status, &out.StatusAt, &out.DueAt, &out.Overdue,
	)
	return out, err
}

// LoadObligation reads one derived obligation row inside tx. It returns
// pgx.ErrNoRows when the obligation does not exist or is outside the caller's
// tenant visibility.
func LoadObligation(ctx context.Context, tx pgx.Tx, obligationID string) (Obligation, error) {
	return scanObligation(tx.QueryRow(ctx, `
		SELECT `+obligationColumns+`
		  FROM core.obligation_current
		 WHERE id = $1`, obligationID))
}

// LockObligation serializes event appends and claims for one obligation with
// a transaction-scoped advisory lock. The obligations table is immutable and
// has no UPDATE policy, so SELECT ... FOR UPDATE would return no rows under
// RLS for a non-superuser caller. Callers must take this lock before reading
// the derived status they intend to transition.
func LockObligation(ctx context.Context, tx pgx.Tx, obligationID string) error {
	_, err := tx.Exec(ctx, `
		SELECT pg_advisory_xact_lock(hashtextextended('core.obligation:' || $1::text, 0))`,
		obligationID)
	return err
}

// AppendEvent appends the next sequence row to an obligation's event log. The
// caller must already hold LockObligation for this obligation so sequence
// allocation is serialized. payload may be nil, in which case an empty JSON
// object is stored.
func AppendEvent(ctx context.Context, tx pgx.Tx, obligationID, eventType, actorTenantID, actorUserID string, at time.Time, payload any) error {
	var seq int
	if err := tx.QueryRow(ctx, `
		SELECT coalesce(max(seq), 0) + 1
		  FROM core.obligation_events
		 WHERE obligation_id = $1`, obligationID).Scan(&seq); err != nil {
		return err
	}
	var encoded []byte
	var err error
	if payload == nil {
		encoded = []byte(`{}`)
	} else {
		encoded, err = json.Marshal(payload)
		if err != nil {
			return err
		}
	}

	var actorTenant, actorUser *string
	if actorTenantID != "" {
		actorTenant = &actorTenantID
	}
	if actorUserID != "" {
		actorUser = &actorUserID
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO core.obligation_events
		    (obligation_id, seq, event_type, actor_tenant_id, actor_user_id, at, payload)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb)`,
		obligationID, seq, eventType, actorTenant, actorUser, at, string(encoded))
	return err
}

// ListObligations returns obligations where the caller's tenant is payer or
// payee, newest first (FR-37, FR-38).
func (s *Service) ListObligations(ctx context.Context, actor auth.Principal, role string) ([]Obligation, error) {
	if err := requireDispatcher(actor); err != nil {
		return nil, err
	}
	role = strings.ToLower(strings.TrimSpace(role))
	var where string
	switch role {
	case "payer":
		where = "payer_tenant_id = $1"
	case "payee":
		where = "payee_tenant_id = $1"
	default:
		return nil, httpx.E(http.StatusBadRequest, "INVALID_ROLE",
			"role must be payer or payee")
	}

	obligations := make([]Obligation, 0)
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+obligationColumns+`
			  FROM core.obligation_current
			 WHERE `+where+`
			 ORDER BY created_at DESC, id DESC`, actor.TenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			o, err := scanObligation(rows)
			if err != nil {
				return err
			}
			obligations = append(obligations, o)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return obligations, nil
}

// GetObligation returns one obligation, its full event log and its claims.
// Only the payer or payee can see it.
func (s *Service) GetObligation(ctx context.Context, actor auth.Principal, obligationID string) (ObligationDetail, error) {
	if err := requireDispatcher(actor); err != nil {
		return ObligationDetail{}, err
	}
	if !isUUID(obligationID) {
		return ObligationDetail{}, httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
	}

	var out ObligationDetail
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		obligation, err := LoadObligation(ctx, tx, obligationID)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}
		if err != nil {
			return err
		}
		if obligation.PayerTenantID != actor.TenantID && obligation.PayeeTenantID != actor.TenantID {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}

		events := make([]ObligationEvent, 0)
		rows, err := tx.Query(ctx, `
			SELECT id::text, obligation_id::text, seq, event_type,
			       actor_tenant_id::text, actor_user_id::text, at, payload
			  FROM core.obligation_events
			 WHERE obligation_id = $1
			 ORDER BY seq`, obligationID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var event ObligationEvent
			var payload []byte
			if err := rows.Scan(&event.ID, &event.ObligationID, &event.Seq, &event.EventType,
				&event.ActorTenantID, &event.ActorUserID, &event.At, &payload); err != nil {
				rows.Close()
				return err
			}
			event.Payload = json.RawMessage(payload)
			events = append(events, event)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}

		claims := make([]Claim, 0)
		claimRows, err := tx.Query(ctx, `
			SELECT id::text, obligation_id::text, amount_minor, reference,
			       claimed_by::text, claimed_at
			  FROM core.payment_claims
			 WHERE obligation_id = $1
			 ORDER BY claimed_at, id`, obligationID)
		if err != nil {
			return err
		}
		for claimRows.Next() {
			var claim Claim
			if err := claimRows.Scan(&claim.ID, &claim.ObligationID, &claim.AmountMinor,
				&claim.Reference, &claim.ClaimedBy, &claim.ClaimedAt); err != nil {
				claimRows.Close()
				return err
			}
			claim.Currency = obligation.Currency
			claims = append(claims, claim)
		}
		claimRows.Close()
		if err := claimRows.Err(); err != nil {
			return err
		}

		out = ObligationDetail{Obligation: obligation, Events: events, Claims: claims}
		return nil
	})
	if err != nil {
		return ObligationDetail{}, err
	}
	return out, nil
}

// RecordClaim records the payer's full-amount payment claim with a reference
// (UC-12, FR-33, D-31). A short or over claim is rejected as a validation
// error and never written. Only the payer can claim; the obligation must be
// DUE or RESOLVED_PAYABLE.
func (s *Service) RecordClaim(ctx context.Context, actor auth.Principal, obligationID string, in ClaimInput, rec *idem.Recorder) (ClaimResult, error) {
	if err := requireDispatcher(actor); err != nil {
		return ClaimResult{}, err
	}
	if !isUUID(obligationID) {
		return ClaimResult{}, httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
	}
	if in.AmountMinor == nil || *in.AmountMinor <= 0 {
		return ClaimResult{}, httpx.E(http.StatusBadRequest, "INVALID_CLAIM_AMOUNT",
			"amount_minor must be a positive integer")
	}
	reference := strings.TrimSpace(in.Reference)
	if reference == "" {
		return ClaimResult{}, httpx.E(http.StatusBadRequest, "VALIDATION",
			"reference is required")
	}
	if utf8.RuneCountInString(reference) > 255 {
		return ClaimResult{}, httpx.E(http.StatusBadRequest, "VALIDATION",
			"reference must be at most 255 characters")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency != "" {
		if _, err := New(0, Currency(currency)); err != nil {
			return ClaimResult{}, httpx.E(http.StatusBadRequest, "INVALID_CURRENCY",
				"currency must be a three-letter code such as NGN")
		}
	}

	var out ClaimResult
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()
		if err := LockObligation(ctx, tx, obligationID); err != nil {
			return err
		}

		var obligationIDOut, deliveryID, payer, payee, obligationCurrency string
		var amountMinor int64
		err := tx.QueryRow(ctx, `
			SELECT id::text, delivery_id::text, payer_tenant_id::text,
			       payee_tenant_id::text, amount_minor, currency::text
			  FROM core.obligations
			 WHERE id = $1`, obligationID,
		).Scan(&obligationIDOut, &deliveryID, &payer, &payee, &amountMinor, &obligationCurrency)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}
		if err != nil {
			return err
		}
		if actor.TenantID == payee {
			return httpx.E(http.StatusForbidden, "FORBIDDEN",
				"only the payer can record a payment claim")
		}
		if actor.TenantID != payer {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}
		if currency != "" && currency != obligationCurrency {
			return httpx.E(http.StatusBadRequest, "CURRENCY_MISMATCH",
				"currency must match the obligation currency")
		}
		if *in.AmountMinor != amountMinor {
			return httpx.E(http.StatusBadRequest, "CLAIM_AMOUNT_MISMATCH",
				"a payment claim must equal the full obligation amount")
		}

		obligation, err := LoadObligation(ctx, tx, obligationID)
		if err != nil {
			return err
		}
		switch obligation.Status {
		case "DUE", "RESOLVED_PAYABLE":
		default:
			return httpx.E(http.StatusConflict, "OBLIGATION_NOT_CLAIMABLE",
				"obligation status "+obligation.Status+" cannot accept a payment claim")
		}

		claim := Claim{
			ObligationID: obligationIDOut,
			AmountMinor:  amountMinor,
			Currency:     obligationCurrency,
			Reference:    reference,
			ClaimedBy:    actor.UserID,
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.payment_claims
			    (obligation_id, amount_minor, reference, claimed_by, claimed_at)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id::text, claimed_at`,
			obligationIDOut, amountMinor, reference, actor.UserID, now,
		).Scan(&claim.ID, &claim.ClaimedAt); err != nil {
			return err
		}

		payload := map[string]any{
			"claim_id":     claim.ID,
			"reference":    claim.Reference,
			"amount_minor": claim.AmountMinor,
		}
		if err := AppendEvent(ctx, tx, obligationIDOut, "CLAIMED",
			actor.TenantID, actor.UserID, now, payload); err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    payer,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "obligation.claimed",
			SubjectType: "delivery",
			SubjectID:   deliveryID,
			Before: map[string]any{
				"obligation_id": obligationIDOut,
				"status":        obligation.Status,
			},
			After: map[string]any{
				"obligation_id": obligationIDOut,
				"status":        "PAYMENT_CLAIMED",
				"claim_id":      claim.ID,
				"amount_minor":  claim.AmountMinor,
				"currency":      claim.Currency,
				"reference":     claim.Reference,
			},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}

		updated, err := LoadObligation(ctx, tx, obligationIDOut)
		if err != nil {
			return err
		}
		out = ClaimResult{Claim: claim, Obligation: updated}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{
			"claim":      out.Claim,
			"obligation": out.Obligation,
		})
	})
	if err != nil {
		return ClaimResult{}, err
	}
	return out, nil
}

// ConfirmSettlement lets only the payee mark a claimed obligation SETTLED
// (UC-13, FR-34, BR-08). Confirming an already settled obligation is
// idempotent without an Idempotency-Key and returns 200 with the same state.
func (s *Service) ConfirmSettlement(ctx context.Context, actor auth.Principal, obligationID string, rec *idem.Recorder) (Obligation, error) {
	if err := requireDispatcher(actor); err != nil {
		return Obligation{}, err
	}
	if !isUUID(obligationID) {
		return Obligation{}, httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
	}

	var out Obligation
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()
		if err := LockObligation(ctx, tx, obligationID); err != nil {
			return err
		}

		var obligationIDOut, deliveryID, payer, payee string
		err := tx.QueryRow(ctx, `
			SELECT id::text, delivery_id::text, payer_tenant_id::text, payee_tenant_id::text
			  FROM core.obligations
			 WHERE id = $1`, obligationID,
		).Scan(&obligationIDOut, &deliveryID, &payer, &payee)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}
		if err != nil {
			return err
		}
		if actor.TenantID == payer {
			return httpx.E(http.StatusForbidden, "FORBIDDEN",
				"only the payee can confirm settlement")
		}
		if actor.TenantID != payee {
			return httpx.E(http.StatusNotFound, "OBLIGATION_NOT_FOUND", "obligation not found")
		}

		obligation, err := LoadObligation(ctx, tx, obligationID)
		if err != nil {
			return err
		}
		if obligation.Status == "SETTLED" {
			out = obligation
			return rec.Record(ctx, tx, actor.TenantID, map[string]any{"obligation": out})
		}
		if obligation.Status != "PAYMENT_CLAIMED" {
			return httpx.E(http.StatusConflict, "OBLIGATION_NOT_CONFIRMABLE",
				"obligation status "+obligation.Status+" cannot be confirmed; a payment claim is required first")
		}

		var claimID, reference string
		err = tx.QueryRow(ctx, `
			SELECT id::text, reference
			  FROM core.payment_claims
			 WHERE obligation_id = $1
			 ORDER BY claimed_at DESC, id DESC
			 LIMIT 1`, obligationIDOut,
		).Scan(&claimID, &reference)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusConflict, "OBLIGATION_NOT_CONFIRMABLE",
				"no payment claim exists for this obligation")
		}
		if err != nil {
			return err
		}

		payload := map[string]any{"claim_id": claimID, "reference": reference}
		if err := AppendEvent(ctx, tx, obligationIDOut, "SETTLED",
			actor.TenantID, actor.UserID, now, payload); err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    payer,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "obligation.settled",
			SubjectType: "delivery",
			SubjectID:   deliveryID,
			Before: map[string]any{
				"obligation_id": obligationIDOut,
				"status":        obligation.Status,
			},
			After: map[string]any{
				"obligation_id": obligationIDOut,
				"status":        "SETTLED",
				"claim_id":      claimID,
			},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}

		updated, err := LoadObligation(ctx, tx, obligationIDOut)
		if err != nil {
			return err
		}
		out = updated
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"obligation": out})
	})
	if err != nil {
		return Obligation{}, err
	}
	return out, nil
}

func requireDispatcher(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" || actor.Role != "dispatcher" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "dispatcher only")
	}
	return nil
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
