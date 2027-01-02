// Package collab owns offers, grants and the grant-scoped cross-tenant
// projection (Phase 2 milestone M4; docs/design/phase2-core-design.md
// §4.5, §5.4, §6.2–6.3, §7.2–7.3, §8.2, §8.4).
//
// Accepting an offer is one transaction: mark the offer ACCEPTED, insert the
// grant, insert the subcontract obligation, append its BORN event, and write
// the audit rows into the delivery owner's timeline. There is no intermediate
// state in which B has permission without the obligation or vice versa.
package collab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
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
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

const (
	// grantAccessBuffer is the backstop expiry added after the later of the
	// delivery window end and acceptance. Terminal delivery state and an
	// explicit revoke end access earlier; this only bounds abandoned rows.
	grantAccessBuffer = 7 * 24 * time.Hour

	defaultOfferPageLimit = 200
)

// defaultGrantFields is the fixed allow-list from the grant-scope table
// (docs/requirements.md, D-18). declared_value_minor is deliberately absent:
// B needs to plan a vehicle, not know A's commercial value.
var defaultGrantFields = []string{
	"pickup_address",
	"dropoff_address",
	"window_start",
	"window_end",
	"consignee_name",
	"consignee_phone",
	"currency",
}

// offerColumns is the shared SELECT list for offers.
const offerColumns = `id::text, delivery_id::text, from_tenant_id::text, to_tenant_id::text,
	price_minor, currency::text, term_days, status, expires_at, created_by::text,
	created_at, decided_at`

// Offer is the read model of a subcontract offer.
type Offer struct {
	ID              string     `json:"id"`
	DeliveryID      string     `json:"delivery_id"`
	FromTenantID    string     `json:"from_tenant_id"`
	ToTenantID      string     `json:"to_tenant_id"`
	PriceMinor      int64      `json:"price_minor"`
	Currency        string     `json:"currency"`
	TermDays        int        `json:"term_days"`
	Status          string     `json:"status"`
	EffectiveStatus string     `json:"effective_status"`
	ExpiresAt       time.Time  `json:"expires_at"`
	CreatedBy       string     `json:"created_by"`
	CreatedAt       time.Time  `json:"created_at"`
	DecidedAt       *time.Time `json:"decided_at,omitempty"`
}

// Grant is the read model of a grant. Status is derived at read time:
// ACTIVE, REVOKED (draining) or ENDED.
type Grant struct {
	ID              string     `json:"id"`
	DeliveryID      string     `json:"delivery_id"`
	OfferID         string     `json:"offer_id"`
	GrantorTenantID string     `json:"grantor_tenant_id"`
	GranteeTenantID string     `json:"grantee_tenant_id"`
	AllowedFields   []string   `json:"allowed_fields"`
	Status          string     `json:"status"`
	ExpiresAt       time.Time  `json:"expires_at"`
	RevokedAt       *time.Time `json:"revoked_at,omitempty"`
	CreatedAt       time.Time  `json:"created_at"`
	PriceMinor      int64      `json:"price_minor"`
	Currency        string     `json:"currency"`
	TermDays        int        `json:"term_days"`
}

// Obligation is the M4 view of the subcontract obligation created at
// acceptance. Status is the derived status from the M5 obligation view: the
// raw initial event BORN maps to EXPECTED.
type Obligation struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	DeliveryID    string    `json:"delivery_id"`
	GrantID       string    `json:"grant_id"`
	PayerTenantID string    `json:"payer_tenant_id"`
	PayeeTenantID string    `json:"payee_tenant_id"`
	AmountMinor   int64     `json:"amount_minor"`
	Currency      string    `json:"currency"`
	TermDays      int       `json:"term_days"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
}

// CreateOfferInput is the body of POST /v1/deliveries/{deliveryID}/offers.
type CreateOfferInput struct {
	ToTenantID string `json:"to_tenant_id"`
	PriceMinor *int64 `json:"price_minor"`
	Currency   string `json:"currency,omitempty"`
	TermDays   int    `json:"term_days"`
	ExpiresAt  string `json:"expires_at"`
}

// AcceptResult is the response of an accept: the offer, the grant and the
// obligation created with it. Created is false on an idempotent repeat.
type AcceptResult struct {
	Offer      Offer      `json:"offer"`
	Grant      Grant      `json:"grant"`
	Obligation Obligation `json:"obligation"`
	Created    bool       `json:"-"`
}

// SharedDelivery is the grant-scoped projection. Delivery contains only the
// id and allow-listed fields; nothing else is selected from the table.
type SharedDelivery struct {
	Delivery map[string]any `json:"delivery"`
	Grant    Grant          `json:"grant"`
}

// Service holds collaboration operations. Every method opens its own
// transaction with the caller's tenant applied.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service
	Now  func() time.Time
}

// NewService wires a collaboration service.
func NewService(pool *pgxpool.Pool, authSvc *auth.Service) *Service {
	return &Service{Pool: pool, Auth: authSvc, Now: time.Now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// CreateOffer creates a fixed-price, expiring offer from the delivery owner
// to one other tenant (UC-05, FR-24). Creating an offer creates no money and
// no obligation.
func (s *Service) CreateOffer(ctx context.Context, actor auth.Principal, deliveryID string, in CreateOfferInput, rec *idem.Recorder) (Offer, error) {
	if err := requireDispatcher(actor); err != nil {
		return Offer{}, err
	}
	if !isUUID(deliveryID) {
		return Offer{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}
	toTenantID := strings.TrimSpace(in.ToTenantID)
	if toTenantID == "" {
		return Offer{}, httpx.E(http.StatusBadRequest, "VALIDATION", "to_tenant_id is required")
	}
	if !isUUID(toTenantID) {
		return Offer{}, httpx.E(http.StatusNotFound, "TENANT_NOT_FOUND", "tenant not found")
	}
	if toTenantID == actor.TenantID {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_RECIPIENT",
			"a delivery cannot be offered to your own tenant")
	}
	if in.PriceMinor == nil {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_PRICE",
			"price_minor is required")
	}
	if *in.PriceMinor <= 0 {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_PRICE",
			"price_minor must be greater than zero")
	}
	if in.TermDays < 0 || in.TermDays > 3650 {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_TERM_DAYS",
			"term_days must be between 0 and 3650")
	}
	expiresAt, err := parseTimestamp(in.ExpiresAt)
	if err != nil {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_EXPIRES_AT",
			"expires_at must be an RFC 3339 timestamp")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency != "" && !isCurrencyCode(currency) {
		return Offer{}, httpx.E(http.StatusBadRequest, "INVALID_CURRENCY",
			"currency must be a three-letter uppercase code such as NGN")
	}

	var out Offer
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		now := s.now()
		if !expiresAt.After(now) {
			return httpx.E(http.StatusBadRequest, "INVALID_EXPIRES_AT",
				"expires_at must be in the future")
		}

		var status, deliveryCurrency string
		err := tx.QueryRow(ctx, `
			SELECT status, currency::text
			  FROM core.deliveries
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, deliveryID).Scan(&status, &deliveryCurrency)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		switch status {
		case "OPEN", "ASSIGNED":
		case "CANCELLED":
			return httpx.E(http.StatusConflict, "DELIVERY_CANCELLED", "delivery is cancelled")
		default:
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_OFFERABLE",
				"delivery can only be offered while OPEN or ASSIGNED")
		}

		var toCurrency, toStatus string
		err = tx.QueryRow(ctx, `
			SELECT currency::text, status
			  FROM core.tenants
			 WHERE id = $1`, toTenantID).Scan(&toCurrency, &toStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "TENANT_NOT_FOUND", "tenant not found")
		}
		if err != nil {
			return err
		}
		if toStatus != "active" {
			return httpx.E(http.StatusConflict, "TENANT_SUSPENDED", "recipient tenant is suspended")
		}
		if currency == "" {
			currency = deliveryCurrency
		} else if currency != deliveryCurrency {
			return httpx.E(http.StatusBadRequest, "CURRENCY_MISMATCH",
				"currency must match the delivery currency")
		}
		if toCurrency != deliveryCurrency {
			return httpx.E(http.StatusBadRequest, "CURRENCY_MISMATCH",
				"recipient tenant currency must match the delivery currency")
		}

		if err := expireLazyOffers(ctx, tx, actor.TenantID, deliveryID, toTenantID, now); err != nil {
			return err
		}

		err = tx.QueryRow(ctx, `
			INSERT INTO core.offers
			    (delivery_id, from_tenant_id, to_tenant_id, price_minor, currency,
			     term_days, expires_at, created_by, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			RETURNING `+offerColumns,
			deliveryID, actor.TenantID, toTenantID, *in.PriceMinor, currency,
			in.TermDays, expiresAt, actor.UserID, now,
		).Scan(&out.ID, &out.DeliveryID, &out.FromTenantID, &out.ToTenantID,
			&out.PriceMinor, &out.Currency, &out.TermDays, &out.Status,
			&out.ExpiresAt, &out.CreatedBy, &out.CreatedAt, &out.DecidedAt)
		if err := mapOfferInsertError(err); err != nil {
			return err
		}
		out.EffectiveStatus = out.Status

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    actor.TenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "offer.created",
			SubjectType: "delivery",
			SubjectID:   deliveryID,
			After: map[string]any{
				"offer_id":     out.ID,
				"to_tenant_id": out.ToTenantID,
				"price_minor":  out.PriceMinor,
				"currency":     out.Currency,
				"term_days":    out.TermDays,
				"expires_at":   out.ExpiresAt,
				"status":       out.Status,
			},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"offer": out})
	})
	if err != nil {
		return Offer{}, err
	}
	return out, nil
}

// expireLazyOffers marks OPEN offers past their expiry as EXPIRED before a new
// offer for the same pair is inserted, because the one-OPEN-per-pair unique
// index predicate cannot call now(). The expiry itself is derived; this is
// only bookkeeping so the old row leaves the index.
func expireLazyOffers(ctx context.Context, tx pgx.Tx, ownerTenantID, deliveryID, toTenantID string, now time.Time) error {
	rows, err := tx.Query(ctx, `
		UPDATE core.offers
		   SET status = 'EXPIRED',
		       decided_at = coalesce(decided_at, expires_at)
		 WHERE delivery_id = $1 AND from_tenant_id = $2 AND to_tenant_id = $3
		   AND status = 'OPEN' AND expires_at <= $4
		RETURNING id::text, expires_at`, deliveryID, ownerTenantID, toTenantID, now)
	if err != nil {
		return err
	}
	type expiredOffer struct {
		id        string
		expiresAt time.Time
	}
	var expired []expiredOffer
	for rows.Next() {
		var e expiredOffer
		if err := rows.Scan(&e.id, &e.expiresAt); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, e)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, e := range expired {
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      ownerTenantID,
			ActorType:     "system",
			Action:        "offer.expired",
			SubjectType:   "delivery",
			SubjectID:     deliveryID,
			Before:        map[string]any{"offer_id": e.id, "status": "OPEN"},
			After:         map[string]any{"offer_id": e.id, "status": "EXPIRED", "expires_at": e.expiresAt},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
	}
	return nil
}

// ListOffers returns the inbox or outbox of the caller's tenant (FR-24).
// Expired OPEN offers report effective_status EXPIRED without a write.
func (s *Service) ListOffers(ctx context.Context, actor auth.Principal, box string) ([]Offer, error) {
	if err := requireDispatcher(actor); err != nil {
		return nil, err
	}
	box = strings.ToLower(strings.TrimSpace(box))
	var where string
	switch box {
	case "inbox":
		where = "to_tenant_id = $1"
	case "outbox":
		where = "from_tenant_id = $1"
	default:
		return nil, httpx.E(http.StatusBadRequest, "INVALID_BOX", "box must be inbox or outbox")
	}

	offers := make([]Offer, 0)
	now := s.now()
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT `+offerColumns+`
			  FROM core.offers
			 WHERE `+where+`
			 ORDER BY created_at DESC, id DESC
			 LIMIT $2`, actor.TenantID, defaultOfferPageLimit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			o, err := scanOffer(rows)
			if err != nil {
				return err
			}
			o.EffectiveStatus = offerEffectiveStatus(o, now)
			offers = append(offers, o)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return offers, nil
}

// AcceptOffer accepts an offer addressed to the caller's tenant. The first
// acceptance creates the grant and obligation in one transaction (201);
// accepting an already accepted offer returns the existing pair (200). Both
// accept and future cancel lock the delivery row first (D-27).
func (s *Service) AcceptOffer(ctx context.Context, actor auth.Principal, offerID string, rec *idem.Recorder) (AcceptResult, error) {
	if err := requireDispatcher(actor); err != nil {
		return AcceptResult{}, err
	}
	if !isUUID(offerID) {
		return AcceptResult{}, httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
	}

	var out AcceptResult
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		offer, err := loadOfferForRecipient(ctx, tx, actor.TenantID, offerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		offer.EffectiveStatus = offerEffectiveStatus(offer, now)

		if offer.Status == "ACCEPTED" {
			grant, obligation, err := loadAcceptedPair(ctx, tx, actor.TenantID, offer, now)
			if err != nil {
				return err
			}
			out = AcceptResult{Offer: offer, Grant: grant, Obligation: obligation, Created: false}
			rec.SetStatus(http.StatusOK)
			return rec.Record(ctx, tx, actor.TenantID, map[string]any{
				"offer": out.Offer, "grant": out.Grant, "obligation": out.Obligation,
			})
		}
		if offer.Status != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !offer.ExpiresAt.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}

		// D-27: lock the delivery first, then re-check the offer under its row
		// lock. Accept and withdraw/cancel serialize on this delivery row.
		var deliveryStatus string
		var windowEnd time.Time
		err = tx.QueryRow(ctx, `
			SELECT status, window_end
			  FROM core.deliveries
			 WHERE id = $1
			   FOR UPDATE`, offer.DeliveryID).Scan(&deliveryStatus, &windowEnd)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if err != nil {
			return err
		}

		var lockedStatus string
		var lockedExpiry time.Time
		err = tx.QueryRow(ctx, `
			SELECT status, expires_at
			  FROM core.offers
			 WHERE id = $1 AND to_tenant_id = $2
			   FOR UPDATE`, offerID, actor.TenantID).Scan(&lockedStatus, &lockedExpiry)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		if lockedStatus == "ACCEPTED" {
			// Another request accepted this offer while we waited on the
			// delivery lock. Return the existing grant + obligation (200).
			offer, err = loadOfferForRecipient(ctx, tx, actor.TenantID, offerID)
			if err != nil {
				return err
			}
			offer.EffectiveStatus = offer.Status
			grant, obligation, err := loadAcceptedPair(ctx, tx, actor.TenantID, offer, now)
			if err != nil {
				return err
			}
			out = AcceptResult{Offer: offer, Grant: grant, Obligation: obligation, Created: false}
			rec.SetStatus(http.StatusOK)
			return rec.Record(ctx, tx, actor.TenantID, map[string]any{
				"offer": out.Offer, "grant": out.Grant, "obligation": out.Obligation,
			})
		}
		if lockedStatus != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !lockedExpiry.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}
		switch deliveryStatus {
		case "OPEN", "ASSIGNED":
		case "CANCELLED":
			return httpx.E(http.StatusConflict, "DELIVERY_CANCELLED", "delivery is cancelled")
		default:
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_ACCEPTABLE",
				"delivery can no longer be accepted")
		}

		if err := tx.QueryRow(ctx, `
			UPDATE core.offers
			   SET status = 'ACCEPTED', decided_at = $2
			 WHERE id = $1 AND to_tenant_id = $3
			   AND status = 'OPEN' AND expires_at > $2
			RETURNING `+offerColumns, offerID, now, actor.TenantID,
		).Scan(&offer.ID, &offer.DeliveryID, &offer.FromTenantID, &offer.ToTenantID,
			&offer.PriceMinor, &offer.Currency, &offer.TermDays, &offer.Status,
			&offer.ExpiresAt, &offer.CreatedBy, &offer.CreatedAt, &offer.DecidedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
			}
			return err
		}
		offer.EffectiveStatus = offer.Status

		grantExpires := windowEnd
		if now.After(grantExpires) {
			grantExpires = now
		}
		grantExpires = grantExpires.Add(grantAccessBuffer)

		grant := Grant{
			DeliveryID:      offer.DeliveryID,
			OfferID:         offer.ID,
			GrantorTenantID: offer.FromTenantID,
			GranteeTenantID: offer.ToTenantID,
			AllowedFields:   append([]string(nil), defaultGrantFields...),
			Status:          "ACTIVE",
			ExpiresAt:       grantExpires,
			PriceMinor:      offer.PriceMinor,
			Currency:        offer.Currency,
			TermDays:        offer.TermDays,
		}
		err = tx.QueryRow(ctx, `
			INSERT INTO core.grants
			    (delivery_id, offer_id, grantor_tenant_id, grantee_tenant_id,
			     allowed_fields, expires_at, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING id::text, created_at`,
			grant.DeliveryID, grant.OfferID, grant.GrantorTenantID, grant.GranteeTenantID,
			grant.AllowedFields, grant.ExpiresAt, now,
		).Scan(&grant.ID, &grant.CreatedAt)
		if err != nil {
			return err
		}

		obligation := Obligation{
			Kind:          "SUBCONTRACT",
			DeliveryID:    offer.DeliveryID,
			GrantID:       grant.ID,
			PayerTenantID: offer.FromTenantID,
			PayeeTenantID: offer.ToTenantID,
			AmountMinor:   offer.PriceMinor,
			Currency:      offer.Currency,
			TermDays:      offer.TermDays,
			Status:        "EXPECTED",
		}
		if err := tx.QueryRow(ctx, `
			INSERT INTO core.obligations
			    (kind, delivery_id, payer_tenant_id, payee_tenant_id, amount_minor,
			     currency, term_days, created_at, grant_id)
			VALUES ('SUBCONTRACT', $1, $2, $3, $4, $5, $6, $7, $8)
			RETURNING id::text, created_at`,
			obligation.DeliveryID, obligation.PayerTenantID, obligation.PayeeTenantID,
			obligation.AmountMinor, obligation.Currency, obligation.TermDays, now, obligation.GrantID,
		).Scan(&obligation.ID, &obligation.CreatedAt); err != nil {
			return err
		}

		payload, err := json.Marshal(map[string]any{
			"offer_id": offer.ID,
			"grant_id": grant.ID,
		})
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO core.obligation_events
			    (obligation_id, seq, event_type, actor_tenant_id, actor_user_id, at, payload)
			VALUES ($1, 1, 'BORN', $2, $3, $4, $5::jsonb)`,
			obligation.ID, actor.TenantID, actor.UserID, now, string(payload),
		); err != nil {
			return err
		}

		corr := reqctx.RequestID(ctx)
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    offer.FromTenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "offer.accepted",
			SubjectType: "delivery",
			SubjectID:   offer.DeliveryID,
			Before:      map[string]any{"offer_id": offer.ID, "status": "OPEN"},
			After: map[string]any{
				"offer_id": offer.ID, "status": "ACCEPTED",
				"grant_id": grant.ID, "decided_at": now,
			},
			CorrelationID: corr,
		}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    offer.FromTenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "grant.issued",
			SubjectType: "delivery",
			SubjectID:   offer.DeliveryID,
			After: map[string]any{
				"grant_id":          grant.ID,
				"offer_id":          grant.OfferID,
				"grantor_tenant_id": grant.GrantorTenantID,
				"grantee_tenant_id": grant.GranteeTenantID,
				"allowed_fields":    grant.AllowedFields,
				"expires_at":        grant.ExpiresAt,
				"status":            grant.Status,
			},
			CorrelationID: corr,
		}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    offer.FromTenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "obligation.created",
			SubjectType: "delivery",
			SubjectID:   offer.DeliveryID,
			After: map[string]any{
				"obligation_id":   obligation.ID,
				"grant_id":        obligation.GrantID,
				"kind":            obligation.Kind,
				"payer_tenant_id": obligation.PayerTenantID,
				"payee_tenant_id": obligation.PayeeTenantID,
				"amount_minor":    obligation.AmountMinor,
				"currency":        obligation.Currency,
				"term_days":       obligation.TermDays,
				"event":           "BORN",
			},
			CorrelationID: corr,
		}); err != nil {
			return err
		}

		out = AcceptResult{Offer: offer, Grant: grant, Obligation: obligation, Created: true}
		rec.SetStatus(http.StatusCreated)
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{
			"offer": out.Offer, "grant": out.Grant, "obligation": out.Obligation,
		})
	})
	if err != nil {
		return AcceptResult{}, err
	}
	return out, nil
}

// DeclineOffer lets the recipient tenant decline an open offer (FR-25).
func (s *Service) DeclineOffer(ctx context.Context, actor auth.Principal, offerID string, rec *idem.Recorder) (Offer, error) {
	if err := requireDispatcher(actor); err != nil {
		return Offer{}, err
	}
	if !isUUID(offerID) {
		return Offer{}, httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
	}

	var out Offer
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		offer, err := loadOfferForRecipient(ctx, tx, actor.TenantID, offerID)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		if offer.Status != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !offer.ExpiresAt.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}

		if err := lockDeliveryForOfferDecision(ctx, tx, offer.DeliveryID); err != nil {
			return err
		}
		var lockedStatus string
		var lockedExpiry time.Time
		err = tx.QueryRow(ctx, `
			SELECT status, expires_at
			  FROM core.offers
			 WHERE id = $1 AND to_tenant_id = $2
			   FOR UPDATE`, offerID, actor.TenantID).Scan(&lockedStatus, &lockedExpiry)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		if lockedStatus != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !lockedExpiry.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}

		if err := tx.QueryRow(ctx, `
			UPDATE core.offers
			   SET status = 'DECLINED', decided_at = $2
			 WHERE id = $1 AND to_tenant_id = $3
			   AND status = 'OPEN' AND expires_at > $2
			RETURNING `+offerColumns, offerID, now, actor.TenantID,
		).Scan(&out.ID, &out.DeliveryID, &out.FromTenantID, &out.ToTenantID,
			&out.PriceMinor, &out.Currency, &out.TermDays, &out.Status,
			&out.ExpiresAt, &out.CreatedBy, &out.CreatedAt, &out.DecidedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
			}
			return err
		}
		out.EffectiveStatus = out.Status

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      out.FromTenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "offer.declined",
			SubjectType:   "delivery",
			SubjectID:     out.DeliveryID,
			Before:        map[string]any{"offer_id": out.ID, "status": "OPEN"},
			After:         map[string]any{"offer_id": out.ID, "status": "DECLINED", "decided_at": now},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"offer": out})
	})
	if err != nil {
		return Offer{}, err
	}
	return out, nil
}

// WithdrawOffer lets the sender withdraw an open offer (FR-24, D-27).
func (s *Service) WithdrawOffer(ctx context.Context, actor auth.Principal, offerID string, rec *idem.Recorder) (Offer, error) {
	if err := requireDispatcher(actor); err != nil {
		return Offer{}, err
	}
	if !isUUID(offerID) {
		return Offer{}, httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
	}

	var out Offer
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		err := tx.QueryRow(ctx, `
			SELECT `+offerColumns+`
			  FROM core.offers
			 WHERE id = $1 AND from_tenant_id = $2`, offerID, actor.TenantID,
		).Scan(newOfferScan(&out)...)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		if out.Status != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !out.ExpiresAt.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}

		var deliveryStatus string
		err = tx.QueryRow(ctx, `
			SELECT status
			  FROM core.deliveries
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, out.DeliveryID).Scan(&deliveryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}

		var lockedStatus string
		var lockedExpiry time.Time
		err = tx.QueryRow(ctx, `
			SELECT status, expires_at
			  FROM core.offers
			 WHERE id = $1 AND from_tenant_id = $2
			   FOR UPDATE`, offerID, actor.TenantID).Scan(&lockedStatus, &lockedExpiry)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "OFFER_NOT_FOUND", "offer not found")
		}
		if err != nil {
			return err
		}
		if lockedStatus != "OPEN" {
			return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
		}
		if !lockedExpiry.After(now) {
			return httpx.E(http.StatusConflict, "OFFER_EXPIRED", "offer has expired")
		}

		if err := tx.QueryRow(ctx, `
			UPDATE core.offers
			   SET status = 'WITHDRAWN', decided_at = $2
			 WHERE id = $1 AND from_tenant_id = $3
			   AND status = 'OPEN' AND expires_at > $2
			RETURNING `+offerColumns, offerID, now, actor.TenantID,
		).Scan(&out.ID, &out.DeliveryID, &out.FromTenantID, &out.ToTenantID,
			&out.PriceMinor, &out.Currency, &out.TermDays, &out.Status,
			&out.ExpiresAt, &out.CreatedBy, &out.CreatedAt, &out.DecidedAt); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
			}
			return err
		}
		out.EffectiveStatus = out.Status

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "offer.withdrawn",
			SubjectType:   "delivery",
			SubjectID:     out.DeliveryID,
			Before:        map[string]any{"offer_id": out.ID, "status": "OPEN"},
			After:         map[string]any{"offer_id": out.ID, "status": "WITHDRAWN", "decided_at": now},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"offer": out})
	})
	if err != nil {
		return Offer{}, err
	}
	return out, nil
}

// GetGrant returns grant metadata and its allow-list to either party (FR-17).
func (s *Service) GetGrant(ctx context.Context, actor auth.Principal, grantID string) (Grant, error) {
	if err := requireDispatcher(actor); err != nil {
		return Grant{}, err
	}
	if !isUUID(grantID) {
		return Grant{}, httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
	}

	var out Grant
	var deliveryStatus *string
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT g.id::text, g.delivery_id::text, g.offer_id::text,
			       g.grantor_tenant_id::text, g.grantee_tenant_id::text,
			       g.allowed_fields, g.expires_at, g.revoked_at, g.created_at,
			       o.price_minor, o.currency::text, o.term_days,
			       d.status
			  FROM core.grants g
			  JOIN core.offers o ON o.id = g.offer_id
			  LEFT JOIN core.deliveries d ON d.id = g.delivery_id
			 WHERE g.id = $1
			   AND (g.grantor_tenant_id = $2 OR g.grantee_tenant_id = $2)`,
			grantID, actor.TenantID,
		).Scan(&out.ID, &out.DeliveryID, &out.OfferID, &out.GrantorTenantID,
			&out.GranteeTenantID, &out.AllowedFields, &out.ExpiresAt,
			&out.RevokedAt, &out.CreatedAt, &out.PriceMinor, &out.Currency,
			&out.TermDays, &deliveryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
		}
		return err
	})
	if err != nil {
		return Grant{}, err
	}
	out.Status = deriveGrantStatus(s.now(), out.ExpiresAt, out.RevokedAt, deliveryStatus)
	return out, nil
}

// RevokeGrant is a soft-drain revoke (UC-16, FR-19, D-10). It blocks new work
// immediately; a revoked grant keeps shared read access until the delivery is
// terminal or the grant expires. Repeating the revoke is idempotent.
func (s *Service) RevokeGrant(ctx context.Context, actor auth.Principal, grantID string, rec *idem.Recorder) (Grant, error) {
	if err := requireDispatcher(actor); err != nil {
		return Grant{}, err
	}
	if !isUUID(grantID) {
		return Grant{}, httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
	}

	var out Grant
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		var deliveryID string
		err := tx.QueryRow(ctx, `
			SELECT delivery_id::text FROM core.grants
			 WHERE id = $1 AND grantor_tenant_id = $2`, grantID, actor.TenantID).Scan(&deliveryID)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
		}
		if err != nil {
			return err
		}

		// Lock the delivery first so a concurrent grantee assignment (which
		// also locks the delivery) is either before or after the revoke.
		var deliveryStatus string
		err = tx.QueryRow(ctx, `
			SELECT status FROM core.deliveries
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, deliveryID).Scan(&deliveryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
		}
		if err != nil {
			return err
		}

		err = tx.QueryRow(ctx, `
			SELECT g.id::text, g.delivery_id::text, g.offer_id::text,
			       g.grantor_tenant_id::text, g.grantee_tenant_id::text,
			       g.allowed_fields, g.expires_at, g.revoked_at, g.created_at,
			       o.price_minor, o.currency::text, o.term_days
			  FROM core.grants g
			  JOIN core.offers o ON o.id = g.offer_id
			 WHERE g.id = $1 AND g.grantor_tenant_id = $2
			   FOR UPDATE OF g`, grantID, actor.TenantID,
		).Scan(&out.ID, &out.DeliveryID, &out.OfferID, &out.GrantorTenantID,
			&out.GranteeTenantID, &out.AllowedFields, &out.ExpiresAt,
			&out.RevokedAt, &out.CreatedAt, &out.PriceMinor, &out.Currency,
			&out.TermDays)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "GRANT_NOT_FOUND", "grant not found")
		}
		if err != nil {
			return err
		}

		status := deriveGrantStatus(now, out.ExpiresAt, out.RevokedAt, &deliveryStatus)
		if status == "ENDED" {
			return httpx.E(http.StatusConflict, "GRANT_ENDED", "grant has already ended")
		}
		if out.RevokedAt != nil {
			out.Status = "REVOKED"
			return rec.Record(ctx, tx, actor.TenantID, map[string]any{"grant": out})
		}

		if err := tx.QueryRow(ctx, `
			UPDATE core.grants
			   SET revoked_at = $2
			 WHERE id = $1 AND grantor_tenant_id = $3 AND revoked_at IS NULL
			RETURNING revoked_at`, grantID, now, actor.TenantID).Scan(&out.RevokedAt); err != nil {
			return err
		}
		out.Status = "REVOKED"

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "grant.revoked",
			SubjectType:   "delivery",
			SubjectID:     out.DeliveryID,
			Before:        map[string]any{"grant_id": out.ID, "revoked_at": nil, "status": "ACTIVE"},
			After:         map[string]any{"grant_id": out.ID, "revoked_at": now, "status": "REVOKED"},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"grant": out})
	})
	if err != nil {
		return Grant{}, err
	}
	return out, nil
}

func loadOfferForRecipient(ctx context.Context, tx pgx.Tx, tenantID, offerID string) (Offer, error) {
	var o Offer
	err := tx.QueryRow(ctx, `
		SELECT `+offerColumns+`
		  FROM core.offers
		 WHERE id = $1 AND to_tenant_id = $2`, offerID, tenantID).Scan(newOfferScan(&o)...)
	return o, err
}

func newOfferScan(o *Offer) []any {
	return []any{
		&o.ID, &o.DeliveryID, &o.FromTenantID, &o.ToTenantID,
		&o.PriceMinor, &o.Currency, &o.TermDays, &o.Status,
		&o.ExpiresAt, &o.CreatedBy, &o.CreatedAt, &o.DecidedAt,
	}
}

func scanOffer(row pgx.Row) (Offer, error) {
	var o Offer
	err := row.Scan(newOfferScan(&o)...)
	return o, err
}

func lockDeliveryForOfferDecision(ctx context.Context, tx pgx.Tx, deliveryID string) error {
	var status string
	err := tx.QueryRow(ctx, `
		SELECT status FROM core.deliveries
		 WHERE id = $1
		   FOR UPDATE`, deliveryID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return httpx.E(http.StatusConflict, "OFFER_NOT_OPEN", "offer is no longer open")
	}
	return err
}

func loadAcceptedPair(ctx context.Context, tx pgx.Tx, tenantID string, offer Offer, now time.Time) (Grant, Obligation, error) {
	var g Grant
	var deliveryStatus *string
	err := tx.QueryRow(ctx, `
		SELECT g.id::text, g.delivery_id::text, g.offer_id::text,
		       g.grantor_tenant_id::text, g.grantee_tenant_id::text,
		       g.allowed_fields, g.expires_at, g.revoked_at, g.created_at,
		       o.price_minor, o.currency::text, o.term_days,
		       d.status
		  FROM core.grants g
		  JOIN core.offers o ON o.id = g.offer_id
		  LEFT JOIN core.deliveries d ON d.id = g.delivery_id
		 WHERE g.offer_id = $1 AND g.grantee_tenant_id = $2`, offer.ID, tenantID,
	).Scan(&g.ID, &g.DeliveryID, &g.OfferID, &g.GrantorTenantID, &g.GranteeTenantID,
		&g.AllowedFields, &g.ExpiresAt, &g.RevokedAt, &g.CreatedAt,
		&g.PriceMinor, &g.Currency, &g.TermDays, &deliveryStatus)
	if err != nil {
		return Grant{}, Obligation{}, err
	}
	g.Status = deriveGrantStatus(now, g.ExpiresAt, g.RevokedAt, deliveryStatus)

	var o Obligation
	var grantID *string
	err = tx.QueryRow(ctx, `
		SELECT id::text, kind, delivery_id::text, grant_id::text,
		       payer_tenant_id::text, payee_tenant_id::text, amount_minor,
		       currency, term_days, created_at, status
		  FROM core.obligation_current
		 WHERE grant_id = $1`, g.ID,
	).Scan(&o.ID, &o.Kind, &o.DeliveryID, &grantID, &o.PayerTenantID,
		&o.PayeeTenantID, &o.AmountMinor, &o.Currency, &o.TermDays, &o.CreatedAt, &o.Status)
	if err != nil {
		return Grant{}, Obligation{}, err
	}
	if grantID != nil {
		o.GrantID = *grantID
	}
	return g, o, nil
}

// GetSharedDelivery returns the grant-scoped projection (FR-18, D-18, D-19).
// The SQL column list and the response map are both built from the grant's
// allow-list through a fixed Go map. A field not in the list is never
// selected, so it cannot leak through serialisation.
func (s *Service) GetSharedDelivery(ctx context.Context, actor auth.Principal, deliveryID string) (SharedDelivery, error) {
	if err := requireDispatcher(actor); err != nil {
		return SharedDelivery{}, err
	}
	if !isUUID(deliveryID) {
		return SharedDelivery{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}

	var out SharedDelivery
	now := s.now()
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		var g Grant
		var deliveryStatus string
		err := tx.QueryRow(ctx, `
			SELECT g.id::text, g.delivery_id::text, g.offer_id::text,
			       g.grantor_tenant_id::text, g.grantee_tenant_id::text,
			       g.allowed_fields, g.expires_at, g.revoked_at, g.created_at,
			       o.price_minor, o.currency::text, o.term_days, d.status
			  FROM core.grants g
			  JOIN core.offers o ON o.id = g.offer_id
			  JOIN core.deliveries d ON d.id = g.delivery_id
			 WHERE g.delivery_id = $1
			   AND g.grantee_tenant_id = $2
			   AND g.grantor_tenant_id = d.tenant_id
			   AND g.expires_at > $3
			   AND d.status NOT IN ('CANCELLED', 'DELIVERED', 'COMPLETED')
			 ORDER BY g.created_at DESC, g.id DESC
			 LIMIT 1`, deliveryID, actor.TenantID, now,
		).Scan(&g.ID, &g.DeliveryID, &g.OfferID, &g.GrantorTenantID,
			&g.GranteeTenantID, &g.AllowedFields, &g.ExpiresAt, &g.RevokedAt,
			&g.CreatedAt, &g.PriceMinor, &g.Currency, &g.TermDays, &deliveryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		g.Status = deriveGrantStatus(now, g.ExpiresAt, g.RevokedAt, &deliveryStatus)

		projected, err := loadProjection(ctx, tx, g.AllowedFields, deliveryID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
			}
			return err
		}
		out = SharedDelivery{Delivery: projected, Grant: g}
		return nil
	})
	if err != nil {
		return SharedDelivery{}, err
	}
	return out, nil
}

// projectionColumn is one entry in the fixed Go map from a grant field name to
// its SQL expression. Only expressions in this map can ever reach the SELECT
// list (design §8.2). The order of projectionFieldOrder makes the SQL stable.
type projectionColumn struct {
	expr   string
	target func() any
	value  func(any) any
}

var projectionFieldOrder = []string{
	"pickup_address",
	"dropoff_address",
	"window_start",
	"window_end",
	"consignee_name",
	"consignee_phone",
	"currency",
	"declared_value_minor",
}

var projectionColumns = map[string]projectionColumn{
	"pickup_address": {
		expr:   "pickup_address",
		target: func() any { return new(string) },
		value:  func(p any) any { return *(p.(*string)) },
	},
	"dropoff_address": {
		expr:   "dropoff_address",
		target: func() any { return new(string) },
		value:  func(p any) any { return *(p.(*string)) },
	},
	"window_start": {
		expr:   "window_start",
		target: func() any { return new(time.Time) },
		value:  func(p any) any { return *(p.(*time.Time)) },
	},
	"window_end": {
		expr:   "window_end",
		target: func() any { return new(time.Time) },
		value:  func(p any) any { return *(p.(*time.Time)) },
	},
	"consignee_name": {
		expr:   "consignee_name",
		target: func() any { return new(string) },
		value:  func(p any) any { return *(p.(*string)) },
	},
	"consignee_phone": {
		expr:   "consignee_phone",
		target: func() any { return new(string) },
		value:  func(p any) any { return *(p.(*string)) },
	},
	"currency": {
		expr:   "btrim(currency::text)",
		target: func() any { return new(string) },
		value:  func(p any) any { return *(p.(*string)) },
	},
	"declared_value_minor": {
		expr:   "declared_value_minor",
		target: func() any { return new(int64) },
		value:  func(p any) any { return *(p.(*int64)) },
	},
}

// loadProjection builds and runs the grant-scoped SELECT. The column list and
// the response map come from the same allow-list walk; a field absent from the
// grant is not in the SQL at all, so serialisation cannot leak it (D-19).
func loadProjection(ctx context.Context, tx pgx.Tx, allowed []string, deliveryID string) (map[string]any, error) {
	allowedSet := make(map[string]bool, len(allowed))
	for _, field := range allowed {
		if _, ok := projectionColumns[field]; !ok {
			return nil, fmt.Errorf("grant allow-list contains unknown field %q", field)
		}
		allowedSet[field] = true
	}

	var (
		selects = []string{"id::text"}
		targets = []any{new(string)}
		fields  []projectionColumn
		names   []string
	)
	for _, field := range projectionFieldOrder {
		if !allowedSet[field] {
			continue
		}
		col := projectionColumns[field]
		selects = append(selects, col.expr)
		targets = append(targets, col.target())
		fields = append(fields, col)
		names = append(names, field)
	}

	row := tx.QueryRow(ctx, `
		SELECT `+strings.Join(selects, ", ")+`
		  FROM core.deliveries
		 WHERE id = $1`, deliveryID)
	if err := row.Scan(targets...); err != nil {
		return nil, err
	}

	out := map[string]any{"id": *(targets[0].(*string))}
	for i, col := range fields {
		out[names[i]] = col.value(targets[i+1])
	}
	return out, nil
}

func offerEffectiveStatus(o Offer, now time.Time) string {
	if o.Status == "OPEN" && !o.ExpiresAt.After(now) {
		return "EXPIRED"
	}
	return o.Status
}

func deriveGrantStatus(now, expiresAt time.Time, revokedAt *time.Time, deliveryStatus *string) string {
	if deliveryStatus == nil || !expiresAt.After(now) || isTerminalDeliveryStatus(*deliveryStatus) {
		return "ENDED"
	}
	if revokedAt != nil {
		return "REVOKED"
	}
	return "ACTIVE"
}

func isTerminalDeliveryStatus(status string) bool {
	switch status {
	case "CANCELLED", "DELIVERED", "COMPLETED":
		return true
	default:
		return false
	}
}

func mapOfferInsertError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "offers_one_open_per_pair":
			return httpx.E(http.StatusConflict, "OFFER_ALREADY_OPEN",
				"an open offer already exists for this delivery and tenant")
		}
	}
	return err
}

func parseTimestamp(raw string) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("timestamp is required")
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC(), nil
}

func isCurrencyCode(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range s {
		if c < 'A' || c > 'Z' {
			return false
		}
	}
	return true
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

func requireDispatcher(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" || actor.Role != "dispatcher" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "dispatcher only")
	}
	return nil
}
