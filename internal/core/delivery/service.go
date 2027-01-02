// Package delivery owns deliveries and their assignments (Phase 2 milestone
// M3; docs/design/phase2-core-design.md §4.4, §5.3).
//
// A delivery is the work record owned by one tenant. An assignment is the
// historical fact that a vehicle carried (or is carrying) that delivery.
// Assignment rows are never overwritten: releasing sets released_at and
// reassigning inserts a new row after releasing the old one, so the history
// survives (FR-16). Exclusivity is decided by PostgreSQL partial unique
// indexes, not by a read-then-write check in Go.
package delivery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/develoFavour/orbit-backend/internal/core/audit"
	"github.com/develoFavour/orbit-backend/internal/core/auth"
	"github.com/develoFavour/orbit-backend/internal/core/idem"
	"github.com/develoFavour/orbit-backend/internal/core/money"
	"github.com/develoFavour/orbit-backend/internal/core/store"
	"github.com/develoFavour/orbit-backend/internal/httpx"
	"github.com/develoFavour/orbit-backend/internal/reqctx"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 100
)

// Delivery is the read model of a delivery. EffectiveStatus is derived at
// read time; in M3 it equals the stored status because acceptance and POD
// arrive in later milestones.
type Delivery struct {
	ID                 string       `json:"id"`
	PickupAddress      string       `json:"pickup_address"`
	DropoffAddress     string       `json:"dropoff_address"`
	WindowStart        time.Time    `json:"window_start"`
	WindowEnd          time.Time    `json:"window_end"`
	ConsigneeName      string       `json:"consignee_name"`
	ConsigneePhone     string       `json:"consignee_phone"`
	DeclaredValueMinor int64        `json:"declared_value_minor"`
	Currency           string       `json:"currency"`
	Status             string       `json:"status"`
	EffectiveStatus    string       `json:"effective_status"`
	PodAt              *time.Time   `json:"pod_at,omitempty"`
	CompletedAt        *time.Time   `json:"completed_at,omitempty"`
	CancelledAt        *time.Time   `json:"cancelled_at,omitempty"`
	CreatedAt          time.Time    `json:"created_at"`
	CurrentAssignment  *Assignment  `json:"current_assignment"`
	Assignments        []Assignment `json:"assignments,omitempty"`
}

// Assignment is one vehicle's turn carrying a delivery. released_at empty
// means the assignment is open; a populated value is preserved history.
type Assignment struct {
	ID         string     `json:"id"`
	DeliveryID string     `json:"delivery_id"`
	TenantID   string     `json:"tenant_id"`
	VehicleID  string     `json:"vehicle_id"`
	GrantID    *string    `json:"grant_id,omitempty"`
	AssignedAt time.Time  `json:"assigned_at"`
	ReleasedAt *time.Time `json:"released_at,omitempty"`
	AssignedBy string     `json:"assigned_by"`
}

// CreateDeliveryInput is the body of POST /v1/deliveries.
type CreateDeliveryInput struct {
	PickupAddress      string `json:"pickup_address"`
	DropoffAddress     string `json:"dropoff_address"`
	WindowStart        string `json:"window_start"`
	WindowEnd          string `json:"window_end"`
	ConsigneeName      string `json:"consignee_name"`
	ConsigneePhone     string `json:"consignee_phone"`
	DeclaredValueMinor *int64 `json:"declared_value_minor"`
	Currency           string `json:"currency,omitempty"`
}

// AssignVehicleInput is the body of POST /v1/deliveries/{deliveryID}/assignments.
type AssignVehicleInput struct {
	VehicleID string `json:"vehicle_id"`
}

// PodInput is the body of POST /v1/deliveries/{deliveryID}/pod. CompletedAt is
// when the work actually finished, reported by the assigned tenant (D-11).
type PodInput struct {
	CompletedAt string `json:"completed_at"`
}

// PodResult is the response of recording proof of delivery: the delivered
// delivery, the closed assignment and, for a subcontractor assignment, the
// obligation that moved to DUE.
type PodResult struct {
	Delivery   Delivery          `json:"delivery"`
	Assignment Assignment        `json:"assignment"`
	Obligation *money.Obligation `json:"obligation,omitempty"`
}

// ListDeliveriesInput carries the raw query-string filters. The service parses
// and validates them so the same rules apply to HTTP and direct callers.
type ListDeliveriesInput struct {
	Status     string
	WindowFrom string
	WindowTo   string
	Cursor     string
	Limit      string
}

// DeliveryPage is one cursor page of deliveries.
type DeliveryPage struct {
	Deliveries []Delivery `json:"deliveries"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

// TimelineEvent is one audit row for a delivery (FR-14).
type TimelineEvent struct {
	ID            int64           `json:"id"`
	Action        string          `json:"action"`
	ActorType     string          `json:"actor_type"`
	ActorID       *string         `json:"actor_id,omitempty"`
	SubjectType   string          `json:"subject_type"`
	SubjectID     string          `json:"subject_id"`
	Before        json.RawMessage `json:"before"`
	After         json.RawMessage `json:"after"`
	CorrelationID string          `json:"correlation_id"`
	At            time.Time       `json:"at"`
}

// Service holds delivery and assignment operations. Every method opens its
// own transaction with the caller's tenant already applied.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service
	Now  func() time.Time
}

// NewService wires a delivery service.
func NewService(pool *pgxpool.Pool, authSvc *auth.Service) *Service {
	return &Service{Pool: pool, Auth: authSvc, Now: time.Now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// CreateDelivery creates an OPEN delivery owned by the caller's tenant (FR-10).
func (s *Service) CreateDelivery(ctx context.Context, actor auth.Principal, in CreateDeliveryInput, rec *idem.Recorder) (Delivery, error) {
	if err := requireDispatcher(actor); err != nil {
		return Delivery{}, err
	}

	pickup := strings.TrimSpace(in.PickupAddress)
	if pickup == "" || len(pickup) > 500 {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_PICKUP_ADDRESS",
			"pickup_address is required and must be at most 500 characters")
	}
	dropoff := strings.TrimSpace(in.DropoffAddress)
	if dropoff == "" || len(dropoff) > 500 {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_DROPOFF_ADDRESS",
			"dropoff_address is required and must be at most 500 characters")
	}
	windowStart, err := parseTimestamp(in.WindowStart)
	if err != nil {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_START",
			"window_start must be an RFC 3339 timestamp")
	}
	windowEnd, err := parseTimestamp(in.WindowEnd)
	if err != nil {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_END",
			"window_end must be an RFC 3339 timestamp")
	}
	if !windowEnd.After(windowStart) {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_RANGE",
			"window_end must be after window_start")
	}
	consigneeName := strings.TrimSpace(in.ConsigneeName)
	if consigneeName == "" || len(consigneeName) > 120 {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_CONSIGNEE_NAME",
			"consignee_name is required and must be at most 120 characters")
	}
	consigneePhone := strings.TrimSpace(in.ConsigneePhone)
	if consigneePhone == "" || len(consigneePhone) > 32 {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_CONSIGNEE_PHONE",
			"consignee_phone is required and must be at most 32 characters")
	}
	if in.DeclaredValueMinor == nil {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_DECLARED_VALUE",
			"declared_value_minor is required")
	}
	if *in.DeclaredValueMinor < 0 {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_DECLARED_VALUE",
			"declared_value_minor must be zero or greater")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency != "" && !isCurrencyCode(currency) {
		return Delivery{}, httpx.E(http.StatusBadRequest, "INVALID_CURRENCY",
			"currency must be a three-letter uppercase code such as NGN")
	}

	var out Delivery
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		var tenantCurrency string
		if err := tx.QueryRow(ctx,
			`SELECT currency::text FROM core.tenants WHERE id = $1`, actor.TenantID,
		).Scan(&tenantCurrency); err != nil {
			return err
		}
		tenantCurrency = strings.TrimSpace(tenantCurrency)
		if currency == "" {
			currency = tenantCurrency
		} else if currency != tenantCurrency {
			return httpx.E(http.StatusBadRequest, "CURRENCY_MISMATCH",
				"currency must match the tenant currency")
		}

		now := s.now()
		err := tx.QueryRow(ctx, `
			INSERT INTO core.deliveries
			    (tenant_id, pickup_address, dropoff_address, window_start, window_end,
			     consignee_name, consignee_phone, declared_value_minor, currency, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
			RETURNING id::text, pickup_address, dropoff_address, window_start, window_end,
			          consignee_name, consignee_phone, declared_value_minor, currency::text,
			          status, pod_at, completed_at, cancelled_at, created_at`,
			actor.TenantID, pickup, dropoff, windowStart, windowEnd,
			consigneeName, consigneePhone, *in.DeclaredValueMinor, currency, now,
		).Scan(&out.ID, &out.PickupAddress, &out.DropoffAddress, &out.WindowStart, &out.WindowEnd,
			&out.ConsigneeName, &out.ConsigneePhone, &out.DeclaredValueMinor, &out.Currency,
			&out.Status, &out.PodAt, &out.CompletedAt, &out.CancelledAt, &out.CreatedAt)
		if err != nil {
			return err
		}
		out.EffectiveStatus = out.Status
		out.CurrentAssignment = nil

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    actor.TenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "delivery.created",
			SubjectType: "delivery",
			SubjectID:   out.ID,
			After: map[string]any{
				"status":               out.Status,
				"pickup_address":       out.PickupAddress,
				"dropoff_address":      out.DropoffAddress,
				"window_start":         out.WindowStart,
				"window_end":           out.WindowEnd,
				"consignee_name":       out.ConsigneeName,
				"consignee_phone":      out.ConsigneePhone,
				"declared_value_minor": out.DeclaredValueMinor,
				"currency":             out.Currency,
			},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"delivery": out})
	})
	if err != nil {
		return Delivery{}, err
	}
	return out, nil
}

// ListDeliveries returns the caller's tenant deliveries newest first, with
// optional status, window and keyset-cursor filters (FR-15).
func (s *Service) ListDeliveries(ctx context.Context, actor auth.Principal, in ListDeliveriesInput) (DeliveryPage, error) {
	if err := requireUser(actor); err != nil {
		return DeliveryPage{}, err
	}

	status := strings.ToUpper(strings.TrimSpace(in.Status))
	if status != "" && !validDeliveryStatus(status) {
		return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_STATUS",
			"status must be OPEN, ASSIGNED, DELIVERED, CANCELLED or COMPLETED")
	}

	var windowFrom, windowTo time.Time
	if strings.TrimSpace(in.WindowFrom) != "" {
		parsed, err := parseTimestamp(in.WindowFrom)
		if err != nil {
			return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_FROM",
				"window_from must be an RFC 3339 timestamp")
		}
		windowFrom = parsed
	}
	if strings.TrimSpace(in.WindowTo) != "" {
		parsed, err := parseTimestamp(in.WindowTo)
		if err != nil {
			return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_TO",
				"window_to must be an RFC 3339 timestamp")
		}
		windowTo = parsed
	}
	if !windowFrom.IsZero() && !windowTo.IsZero() && !windowTo.After(windowFrom) {
		return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_WINDOW_RANGE",
			"window_to must be after window_from")
	}

	limit := defaultPageLimit
	if raw := strings.TrimSpace(in.Limit); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 || parsed > maxPageLimit {
			return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_LIMIT",
				"limit must be an integer between 1 and 100")
		}
		limit = parsed
	}

	var cursor *deliveryCursor
	if strings.TrimSpace(in.Cursor) != "" {
		cur, err := decodeDeliveryCursor(in.Cursor)
		if err != nil {
			return DeliveryPage{}, httpx.E(http.StatusBadRequest, "INVALID_CURSOR",
				"cursor is not valid")
		}
		cursor = &cur
	}

	query := `
		SELECT d.id::text, d.pickup_address, d.dropoff_address, d.window_start, d.window_end,
		       d.consignee_name, d.consignee_phone, d.declared_value_minor, d.currency::text,
		       d.status, d.pod_at, d.completed_at, d.cancelled_at, d.created_at,
		       a.id::text, a.vehicle_id::text, a.tenant_id::text, a.grant_id::text,
		       a.assigned_at, a.assigned_by::text
		  FROM core.deliveries d
		  LEFT JOIN core.assignments a
		    ON a.delivery_id = d.id AND a.released_at IS NULL
		 WHERE d.tenant_id = $1`
	args := []any{actor.TenantID}
	add := func(clause string, value any) {
		args = append(args, value)
		query += fmt.Sprintf(clause, len(args))
	}
	if status != "" {
		add(" AND d.status = $%d", status)
	}
	if !windowFrom.IsZero() {
		// Overlap semantics: a delivery overlaps the requested range when its
		// window ends after the lower bound and starts before the upper bound.
		add(" AND d.window_end > $%d", windowFrom)
	}
	if !windowTo.IsZero() {
		add(" AND d.window_start < $%d", windowTo)
	}
	if cursor != nil {
		args = append(args, cursor.CreatedAt, cursor.ID)
		query += fmt.Sprintf(" AND (d.created_at, d.id) < ($%d, $%d::uuid)", len(args)-1, len(args))
	}
	args = append(args, limit+1)
	query += fmt.Sprintf(" ORDER BY d.created_at DESC, d.id DESC LIMIT $%d", len(args))

	page := DeliveryPage{Deliveries: make([]Delivery, 0)}
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDelivery(rows)
			if err != nil {
				return err
			}
			page.Deliveries = append(page.Deliveries, d)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return DeliveryPage{}, err
	}
	if len(page.Deliveries) > limit {
		page.Deliveries = page.Deliveries[:limit]
		last := page.Deliveries[limit-1]
		page.NextCursor = encodeDeliveryCursor(last)
	}
	return page, nil
}

// GetDelivery reads one delivery with its current assignment and full
// assignment history.
func (s *Service) GetDelivery(ctx context.Context, actor auth.Principal, deliveryID string) (Delivery, error) {
	if err := requireUser(actor); err != nil {
		return Delivery{}, err
	}
	if !isUUID(deliveryID) {
		return Delivery{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}

	var out Delivery
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		row := tx.QueryRow(ctx, `
			SELECT d.id::text, d.pickup_address, d.dropoff_address, d.window_start, d.window_end,
			       d.consignee_name, d.consignee_phone, d.declared_value_minor, d.currency::text,
			       d.status, d.pod_at, d.completed_at, d.cancelled_at, d.created_at,
			       a.id::text, a.vehicle_id::text, a.tenant_id::text, a.grant_id::text,
			       a.assigned_at, a.assigned_by::text
			  FROM core.deliveries d
			  LEFT JOIN core.assignments a
			    ON a.delivery_id = d.id AND a.released_at IS NULL
			 WHERE d.tenant_id = $1 AND d.id = $2`, actor.TenantID, deliveryID)
		var err error
		out, err = scanDelivery(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}

		history, err := loadAssignments(ctx, tx, deliveryID)
		if err != nil {
			return err
		}
		out.Assignments = history
		return nil
	})
	if err != nil {
		return Delivery{}, err
	}
	return out, nil
}

// Timeline returns the append-only audit rows for a delivery in order (FR-14).
func (s *Service) Timeline(ctx context.Context, actor auth.Principal, deliveryID string) ([]TimelineEvent, error) {
	if err := requireUser(actor); err != nil {
		return nil, err
	}
	if !isUUID(deliveryID) {
		return nil, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}

	events := make([]TimelineEvent, 0)
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
			    SELECT 1 FROM core.deliveries WHERE tenant_id = $1 AND id = $2
			)`, actor.TenantID, deliveryID,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}

		rows, err := tx.Query(ctx, `
			SELECT id, action, actor_type, actor_id::text, subject_type, subject_id::text,
			       before, after, correlation_id, at
			  FROM core.audit_events
			 WHERE tenant_id = $1 AND subject_type = 'delivery' AND subject_id = $2
			 ORDER BY id`, actor.TenantID, deliveryID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				e             TimelineEvent
				before, after []byte
			)
			if err := rows.Scan(&e.ID, &e.Action, &e.ActorType, &e.ActorID, &e.SubjectType,
				&e.SubjectID, &before, &after, &e.CorrelationID, &e.At); err != nil {
				return err
			}
			e.Before = append(json.RawMessage(nil), before...)
			e.After = append(json.RawMessage(nil), after...)
			events = append(events, e)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return events, nil
}

// AssignVehicle assigns a vehicle exclusively to a delivery, or reassigns an
// ASSIGNED delivery by releasing the previous assignment in the same
// transaction (FR-16, FR-22, FR-23). The delivery owner may assign its own
// vehicle or replace any open assignment; a grantee may assign only its own
// vehicle under an active grant and may not replace an existing assignment
// (M4 collaboration). The partial unique indexes are the arbiters under
// concurrency: this function never checks "is the vehicle free?" first, so two
// simultaneous requests cannot both see a free vehicle.
func (s *Service) AssignVehicle(ctx context.Context, actor auth.Principal, deliveryID string, in AssignVehicleInput, rec *idem.Recorder) (Assignment, error) {
	if err := requireDispatcher(actor); err != nil {
		return Assignment{}, err
	}
	if !isUUID(deliveryID) {
		return Assignment{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}
	vehicleID := strings.TrimSpace(in.VehicleID)
	if vehicleID == "" {
		return Assignment{}, httpx.E(http.StatusBadRequest, "VALIDATION", "vehicle_id is required")
	}
	if !isUUID(vehicleID) {
		return Assignment{}, httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
	}

	var out Assignment
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		// First visibility read under SELECT policies: the owner sees its own
		// delivery; a grantee sees it through a grant or an open offer. The
		// row is locked below after any grant preconditions are checked.
		var deliveryTenant, status string
		err := tx.QueryRow(ctx, `
			SELECT tenant_id::text, status FROM core.deliveries
			 WHERE id = $1`, deliveryID).Scan(&deliveryTenant, &status)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		owner := deliveryTenant == actor.TenantID
		var grantID *string
		if !owner {
			// Application-level visibility check keeps behaviour identical
			// whether or not the database role bypasses RLS. A terminal
			// delivery or an expired grant is invisible, matching the policy.
			visible, err := granteeCanSeeDelivery(ctx, tx, deliveryID, deliveryTenant,
				actor.TenantID, status, now)
			if err != nil {
				return err
			}
			if !visible {
				return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
			}

			var gid string
			err = tx.QueryRow(ctx, `
				SELECT id::text FROM core.grants
				 WHERE delivery_id = $1 AND grantor_tenant_id = $2
				   AND grantee_tenant_id = $3
				   AND revoked_at IS NULL AND expires_at > $4
				 ORDER BY created_at DESC, id DESC
				 LIMIT 1`, deliveryID, deliveryTenant, actor.TenantID, now).Scan(&gid)
			if errors.Is(err, pgx.ErrNoRows) {
				// A revoked grant still lets B read while draining but blocks
				// new work. An open offer alone does not grant action either.
				var revokedAt *time.Time
				err2 := tx.QueryRow(ctx, `
					SELECT revoked_at FROM core.grants
					 WHERE delivery_id = $1 AND grantor_tenant_id = $2
					   AND grantee_tenant_id = $3 AND expires_at > $4
					 ORDER BY created_at DESC, id DESC
					 LIMIT 1`, deliveryID, deliveryTenant, actor.TenantID, now,
				).Scan(&revokedAt)
				if err2 == nil && revokedAt != nil {
					return httpx.E(http.StatusConflict, "GRANT_REVOKED",
						"grant is revoked and blocks new work")
				}
				if err2 != nil && !errors.Is(err2, pgx.ErrNoRows) {
					return err2
				}
				var offered bool
				if qerr := tx.QueryRow(ctx, `
					SELECT EXISTS (
					    SELECT 1 FROM core.offers
					     WHERE delivery_id = $1 AND from_tenant_id = $2
					       AND to_tenant_id = $3 AND status = 'OPEN'
					       AND expires_at > $4
					)`, deliveryID, deliveryTenant, actor.TenantID, now,
				).Scan(&offered); qerr != nil {
					return qerr
				}
				if offered {
					return httpx.E(http.StatusConflict, "GRANT_NOT_ACTIVE",
						"an active grant is required to assign a vehicle")
				}
				return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
			}
			if err != nil {
				return err
			}
			grantID = &gid
		}

		// Lock the delivery so assignments, release, accept and revoke for the
		// same job are serialized. Concurrent assignments of the same vehicle
		// to different deliveries are decided by assignments_one_open_per_vehicle.
		var lockedTenant, lockedStatus string
		err = tx.QueryRow(ctx, `
			SELECT tenant_id::text, status FROM core.deliveries
			 WHERE id = $1
			   FOR UPDATE`, deliveryID).Scan(&lockedTenant, &lockedStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		if lockedTenant != deliveryTenant {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		status = lockedStatus

		if !owner {
			// Re-check the grant under the delivery lock. Revoke takes the same
			// delivery lock before setting revoked_at, so once this passes the
			// grant cannot be revoked until this transaction commits.
			var activeID string
			err = tx.QueryRow(ctx, `
				SELECT id::text FROM core.grants
				 WHERE id = $1 AND delivery_id = $2
				   AND grantor_tenant_id = $3 AND grantee_tenant_id = $4
				   AND revoked_at IS NULL AND expires_at > $5
				   FOR UPDATE`,
				*grantID, deliveryID, deliveryTenant, actor.TenantID, now,
			).Scan(&activeID)
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusConflict, "GRANT_NOT_ACTIVE",
					"an active grant is required to assign a vehicle")
			}
			if err != nil {
				return err
			}
			grantID = &activeID
		}

		switch status {
		case "OPEN", "ASSIGNED":
		case "CANCELLED":
			return httpx.E(http.StatusConflict, "DELIVERY_CANCELLED", "delivery is cancelled")
		default:
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_ASSIGNABLE",
				"delivery can only be assigned while OPEN or ASSIGNED")
		}

		var opStatus string
		err = tx.QueryRow(ctx, `
			SELECT op_status FROM core.vehicles
			 WHERE tenant_id = $1 AND id = $2`, actor.TenantID, vehicleID).Scan(&opStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}
		if err != nil {
			return err
		}
		if opStatus != "available" {
			return httpx.E(http.StatusConflict, "VEHICLE_NOT_AVAILABLE",
				"vehicle must be available to be assigned")
		}

		var previousID, previousVehicleID, previousTenantID *string
		if owner {
			var prevID, prevVehicle, prevTenant string
			var prevGrant *string
			err = tx.QueryRow(ctx, `
				SELECT id::text, vehicle_id::text, tenant_id::text, grant_id::text
				  FROM core.assignments
				 WHERE delivery_id = $1 AND released_at IS NULL
				   FOR UPDATE`, deliveryID,
			).Scan(&prevID, &prevVehicle, &prevTenant, &prevGrant)
			if err == nil {
				if prevVehicle == vehicleID {
					return httpx.E(http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED",
						"vehicle is already assigned to this delivery")
				}
				previousID, previousVehicleID, previousTenantID = &prevID, &prevVehicle, &prevTenant
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
		} else {
			// A subcontractor can add its own vehicle to an unassigned job but
			// cannot release or replace another tenant's assignment.
			var ownID, ownVehicle string
			err = tx.QueryRow(ctx, `
				SELECT id::text, vehicle_id::text FROM core.assignments
				 WHERE delivery_id = $1 AND tenant_id = $2 AND released_at IS NULL`,
				deliveryID, actor.TenantID).Scan(&ownID, &ownVehicle)
			if err == nil {
				if ownVehicle == vehicleID {
					return httpx.E(http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED",
						"vehicle is already assigned to this delivery")
				}
				return httpx.E(http.StatusConflict, "DELIVERY_ALREADY_ASSIGNED",
					"delivery already has an open assignment")
			} else if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if status == "ASSIGNED" {
				return httpx.E(http.StatusConflict, "DELIVERY_ALREADY_ASSIGNED",
					"delivery already has an open assignment")
			}
		}

		if previousID != nil {
			// Reassignment closes the old row and opens a new one in the same
			// transaction; a failure below rolls the release back too. The
			// owner may replace a subcontractor's assignment too.
			if _, err := tx.Exec(ctx, `
				UPDATE core.assignments SET released_at = $3
				 WHERE delivery_id = $1 AND id = $2 AND released_at IS NULL`,
				deliveryID, *previousID, now); err != nil {
				return err
			}
		}

		err = tx.QueryRow(ctx, `
			INSERT INTO core.assignments
			    (tenant_id, delivery_id, vehicle_id, grant_id, assigned_by, assigned_at)
			VALUES ($1, $2, $3, $4, $5, $6)
			RETURNING id::text, delivery_id::text, vehicle_id::text, tenant_id::text,
			          grant_id::text, assigned_at, assigned_by::text`,
			actor.TenantID, deliveryID, vehicleID, grantID, actor.UserID, now,
		).Scan(&out.ID, &out.DeliveryID, &out.VehicleID, &out.TenantID,
			&out.GrantID, &out.AssignedAt, &out.AssignedBy)
		if constraint := uniqueViolationConstraint(err); constraint != "" {
			switch constraint {
			case "assignments_one_open_per_vehicle":
				return httpx.E(http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED",
					"vehicle is already assigned to an open delivery")
			case "assignments_one_open_per_delivery":
				return httpx.E(http.StatusConflict, "DELIVERY_ALREADY_ASSIGNED",
					"delivery already has an open assignment")
			}
		}
		if err != nil {
			return err
		}

		if status == "OPEN" {
			if owner {
				if _, err := tx.Exec(ctx, `
					UPDATE core.deliveries SET status = 'ASSIGNED'
					 WHERE tenant_id = $1 AND id = $2 AND status = 'OPEN'`,
					actor.TenantID, deliveryID); err != nil {
					return err
				}
			} else {
				if _, err := tx.Exec(ctx, `
					UPDATE core.deliveries SET status = 'ASSIGNED'
					 WHERE id = $1 AND status = 'OPEN'`, deliveryID); err != nil {
					return err
				}
			}
		}

		action := "delivery.assigned"
		before := map[string]any{"status": "OPEN"}
		if previousID != nil {
			action = "delivery.reassigned"
			before = map[string]any{
				"status":               "ASSIGNED",
				"assignment_id":        *previousID,
				"assignment_tenant_id": *previousTenantID,
				"vehicle_id":           *previousVehicleID,
				"released_at":          now,
			}
		} else if status == "ASSIGNED" {
			before = map[string]any{"status": "ASSIGNED"}
		}
		after := map[string]any{
			"status":               "ASSIGNED",
			"assignment_id":        out.ID,
			"assignment_tenant_id": out.TenantID,
			"vehicle_id":           out.VehicleID,
		}
		if out.GrantID != nil {
			after["grant_id"] = *out.GrantID
		}
		// Cross-tenant transitions land on the delivery owner's timeline with
		// the acting subcontractor dispatcher kept as actor (FR-14, FR-21).
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      deliveryTenant,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        action,
			SubjectType:   "delivery",
			SubjectID:     deliveryID,
			Before:        before,
			After:         after,
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"assignment": out})
	})
	if err != nil {
		return Assignment{}, err
	}
	return out, nil
}

// ReleaseAssignment closes an open assignment and returns the delivery to
// OPEN. Only the delivery owner may release, including releasing a
// subcontractor's open assignment; the released row stays as history (FR-16).
// Releasing an already released assignment is a conflict, not silent success.
func (s *Service) ReleaseAssignment(ctx context.Context, actor auth.Principal, deliveryID, assignmentID string, rec *idem.Recorder) (Assignment, error) {
	if err := requireDispatcher(actor); err != nil {
		return Assignment{}, err
	}
	if !isUUID(deliveryID) {
		return Assignment{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}
	if !isUUID(assignmentID) {
		return Assignment{}, httpx.E(http.StatusNotFound, "ASSIGNMENT_NOT_FOUND", "assignment not found")
	}

	var out Assignment
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		// Visibility check first: a delivery the caller cannot see answers 404.
		// A grantee that can see the shared delivery still cannot release it.
		now := s.now()
		var deliveryTenant, deliveryStatus string
		err := tx.QueryRow(ctx, `
			SELECT tenant_id::text, status FROM core.deliveries
			 WHERE id = $1`, deliveryID).Scan(&deliveryTenant, &deliveryStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		if deliveryTenant != actor.TenantID {
			visible, err := granteeCanSeeDelivery(ctx, tx, deliveryID, deliveryTenant,
				actor.TenantID, deliveryStatus, now)
			if err != nil {
				return err
			}
			if !visible {
				return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
			}
			return httpx.E(http.StatusForbidden, "FORBIDDEN",
				"only the delivery owner can release assignments")
		}

		var status string
		err = tx.QueryRow(ctx, `
			SELECT status FROM core.deliveries
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, deliveryID).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}

		var releasedAt *time.Time
		err = tx.QueryRow(ctx, `
			SELECT id::text, delivery_id::text, vehicle_id::text, tenant_id::text,
			       grant_id::text, assigned_at, released_at, assigned_by::text
			  FROM core.assignments
			 WHERE delivery_id = $1 AND id = $2
			   FOR UPDATE`, deliveryID, assignmentID,
		).Scan(&out.ID, &out.DeliveryID, &out.VehicleID, &out.TenantID,
			&out.GrantID, &out.AssignedAt, &releasedAt, &out.AssignedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "ASSIGNMENT_NOT_FOUND", "assignment not found")
		}
		if err != nil {
			return err
		}
		if releasedAt != nil {
			return httpx.E(http.StatusConflict, "ASSIGNMENT_NOT_OPEN", "assignment is already released")
		}
		if status != "ASSIGNED" {
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_ASSIGNED",
				"delivery does not have an open assignment")
		}

		if _, err := tx.Exec(ctx, `
			UPDATE core.assignments SET released_at = $3
			 WHERE delivery_id = $1 AND id = $2 AND released_at IS NULL`,
			deliveryID, assignmentID, now); err != nil {
			return err
		}
		out.ReleasedAt = &now

		if _, err := tx.Exec(ctx, `
			UPDATE core.deliveries SET status = 'OPEN'
			 WHERE tenant_id = $1 AND id = $2 AND status = 'ASSIGNED'`,
			actor.TenantID, deliveryID); err != nil {
			return err
		}

		before := map[string]any{
			"status":               "ASSIGNED",
			"assignment_id":        out.ID,
			"assignment_tenant_id": out.TenantID,
			"vehicle_id":           out.VehicleID,
		}
		after := map[string]any{
			"status":               "OPEN",
			"assignment_id":        out.ID,
			"assignment_tenant_id": out.TenantID,
			"vehicle_id":           out.VehicleID,
			"released_at":          now,
		}
		if out.GrantID != nil {
			before["grant_id"] = *out.GrantID
			after["grant_id"] = *out.GrantID
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "delivery.released",
			SubjectType:   "delivery",
			SubjectID:     deliveryID,
			Before:        before,
			After:         after,
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"assignment": out})
	})
	if err != nil {
		return Assignment{}, err
	}
	return out, nil
}

// SubmitPod records proof of delivery for the delivery's open assignment
// (UC-11, FR-32, D-07, D-11). The assigned tenant's dispatcher reports when
// the work finished. The delivery becomes DELIVERED with pod_at set once; the
// open assignment closes; and the subcontract obligation attached to the
// assignment's grant moves from EXPECTED to DUE. A POD completed before a
// grant revocation still counts even when processed afterwards, while work
// completed after the revocation or expiry is refused.
func (s *Service) SubmitPod(ctx context.Context, actor auth.Principal, deliveryID string, in PodInput, rec *idem.Recorder) (PodResult, error) {
	if err := requireDispatcher(actor); err != nil {
		return PodResult{}, err
	}
	if !isUUID(deliveryID) {
		return PodResult{}, httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
	}
	completedAt, err := parseTimestamp(in.CompletedAt)
	if err != nil {
		return PodResult{}, httpx.E(http.StatusBadRequest, "INVALID_COMPLETED_AT",
			"completed_at must be an RFC 3339 timestamp")
	}
	if completedAt.After(s.now()) {
		return PodResult{}, httpx.E(http.StatusBadRequest, "COMPLETED_AT_IN_FUTURE",
			"completed_at cannot be in the future")
	}

	var out PodResult
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}
		now := s.now()

		// Mirror the deliveries RLS visibility rule in Go so the answer is
		// the same whether the database role bypasses RLS or not. A grantee
		// cannot see this delivery once it is terminal; only the owner or a
		// grantee linked by an unexpired grant/open offer can proceed.
		var visibleTenant, visibleStatus string
		err := tx.QueryRow(ctx, `
			SELECT tenant_id::text, status FROM core.deliveries WHERE id = $1`,
			deliveryID).Scan(&visibleTenant, &visibleStatus)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		if visibleTenant != actor.TenantID {
			visible, err := granteeCanSeeDelivery(ctx, tx, deliveryID, visibleTenant,
				actor.TenantID, visibleStatus, now)
			if err != nil {
				return err
			}
			if !visible {
				return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
			}
		}

		// Lock the delivery first, matching the lock order used by assign,
		// release, accept and revoke. Under RLS a grantee can lock the row
		// while draining after a revoke (0007 policy).
		var d Delivery
		var ownerTenant, status string
		var podAt *time.Time
		err = tx.QueryRow(ctx, `
			SELECT tenant_id::text, pickup_address, dropoff_address, window_start, window_end,
			       consignee_name, consignee_phone, declared_value_minor, currency::text,
			       status, pod_at, completed_at, cancelled_at, created_at
			  FROM core.deliveries
			 WHERE id = $1
			   FOR UPDATE`, deliveryID).Scan(
			&ownerTenant, &d.PickupAddress, &d.DropoffAddress, &d.WindowStart, &d.WindowEnd,
			&d.ConsigneeName, &d.ConsigneePhone, &d.DeclaredValueMinor, &d.Currency,
			&status, &podAt, &d.CompletedAt, &d.CancelledAt, &d.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}
		d.ID = deliveryID
		d.Status = status
		d.EffectiveStatus = status
		d.PodAt = podAt

		switch status {
		case "ASSIGNED":
		case "CANCELLED":
			return httpx.E(http.StatusConflict, "DELIVERY_CANCELLED", "delivery is cancelled")
		case "DELIVERED", "COMPLETED":
			return httpx.E(http.StatusConflict, "DELIVERY_ALREADY_DELIVERED",
				"delivery already has proof of delivery")
		default:
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_ASSIGNED",
				"delivery does not have an open assignment")
		}

		var a Assignment
		var releasedAt *time.Time
		err = tx.QueryRow(ctx, `
			SELECT id::text, delivery_id::text, vehicle_id::text, tenant_id::text,
			       grant_id::text, assigned_at, released_at, assigned_by::text
			  FROM core.assignments
			 WHERE delivery_id = $1 AND released_at IS NULL
			   FOR UPDATE`, deliveryID).Scan(
			&a.ID, &a.DeliveryID, &a.VehicleID, &a.TenantID,
			&a.GrantID, &a.AssignedAt, &releasedAt, &a.AssignedBy)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusConflict, "DELIVERY_NOT_ASSIGNED",
				"delivery does not have an open assignment")
		}
		if err != nil {
			return err
		}
		if a.TenantID != actor.TenantID {
			return httpx.E(http.StatusForbidden, "FORBIDDEN",
				"only the assigned tenant can record proof of delivery")
		}
		if completedAt.Before(a.AssignedAt) {
			return httpx.E(http.StatusBadRequest, "COMPLETED_AT_BEFORE_ASSIGNMENT",
				"completed_at cannot precede the assignment")
		}
		if completedAt.Before(d.WindowStart.Add(-7 * 24 * time.Hour)) {
			return httpx.E(http.StatusBadRequest, "COMPLETED_AT_TOO_EARLY",
				"completed_at is too far before the delivery window")
		}

		if a.GrantID != nil {
			var expiresAt time.Time
			var revokedAt *time.Time
			err = tx.QueryRow(ctx, `
				SELECT expires_at, revoked_at
				  FROM core.grants
				 WHERE id = $1 AND delivery_id = $2 AND grantee_tenant_id = $3
				   FOR UPDATE`, *a.GrantID, deliveryID, actor.TenantID).Scan(&expiresAt, &revokedAt)
			if errors.Is(err, pgx.ErrNoRows) {
				return httpx.E(http.StatusConflict, "GRANT_NOT_ACTIVE",
					"an active grant is required for this assignment")
			}
			if err != nil {
				return err
			}
			cutoff := expiresAt
			if revokedAt != nil {
				cutoff = *revokedAt
			}
			if completedAt.After(cutoff) {
				return httpx.E(http.StatusConflict, "GRANT_REVOKED_BEFORE_COMPLETION",
					"work completed after the grant was revoked or expired")
			}
		} else if ownerTenant != actor.TenantID {
			return httpx.E(http.StatusForbidden, "FORBIDDEN",
				"only the delivery owner can record proof for its own assignment")
		}

		// Update the delivery while the open assignment still exists: the
		// deliveries RLS policy lets a grantee finish a POD after expiry only
		// while the assignment is open (D-11). The assignment closes next.
		tag, err := tx.Exec(ctx, `
			UPDATE core.deliveries SET status = 'DELIVERED', pod_at = $2
			 WHERE id = $1 AND status = 'ASSIGNED' AND pod_at IS NULL`,
			deliveryID, completedAt)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return httpx.E(http.StatusConflict, "DELIVERY_ALREADY_DELIVERED",
				"delivery already has proof of delivery")
		}
		recordedPodAt := completedAt
		d.PodAt = &recordedPodAt
		d.Status = "DELIVERED"
		d.EffectiveStatus = "DELIVERED"
		d.CurrentAssignment = nil

		if _, err := tx.Exec(ctx, `
			UPDATE core.assignments SET released_at = $3
			 WHERE delivery_id = $1 AND id = $2 AND released_at IS NULL`,
			deliveryID, a.ID, now); err != nil {
			return err
		}
		a.ReleasedAt = &now

		var obligation *money.Obligation
		if a.GrantID != nil {
			var obligationID string
			err = tx.QueryRow(ctx, `
				SELECT id::text FROM core.obligations
				 WHERE grant_id = $1 AND delivery_id = $2`, *a.GrantID, deliveryID).Scan(&obligationID)
			if err != nil {
				return fmt.Errorf("load subcontract obligation for grant %s: %w", *a.GrantID, err)
			}
			if err := money.LockObligation(ctx, tx, obligationID); err != nil {
				return err
			}
			current, err := money.LoadObligation(ctx, tx, obligationID)
			if err != nil {
				return err
			}
			if current.Status != "EXPECTED" {
				return httpx.E(http.StatusConflict, "OBLIGATION_NOT_EXPECTED",
					"obligation status "+current.Status+" cannot move to DUE")
			}
			payload := map[string]any{
				"completed_at": completedAt,
				"pod_at":       completedAt,
			}
			if err := money.AppendEvent(ctx, tx, obligationID, "DUE",
				actor.TenantID, actor.UserID, now, payload); err != nil {
				return err
			}
			updated, err := money.LoadObligation(ctx, tx, obligationID)
			if err != nil {
				return err
			}
			obligation = &updated
		}

		before := map[string]any{
			"status":               "ASSIGNED",
			"assignment_id":        a.ID,
			"assignment_tenant_id": a.TenantID,
			"vehicle_id":           a.VehicleID,
		}
		after := map[string]any{
			"status":               "DELIVERED",
			"pod_at":               completedAt,
			"assignment_id":        a.ID,
			"assignment_tenant_id": a.TenantID,
			"vehicle_id":           a.VehicleID,
			"released_at":          now,
		}
		if a.GrantID != nil {
			before["grant_id"] = *a.GrantID
			after["grant_id"] = *a.GrantID
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      ownerTenant,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "delivery.pod_recorded",
			SubjectType:   "delivery",
			SubjectID:     deliveryID,
			Before:        before,
			After:         after,
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		if obligation != nil {
			if err := audit.Write(ctx, tx, audit.Event{
				TenantID:    ownerTenant,
				ActorType:   "user",
				ActorID:     actor.UserID,
				Action:      "obligation.due",
				SubjectType: "delivery",
				SubjectID:   deliveryID,
				Before: map[string]any{
					"obligation_id": obligation.ID,
					"status":        "EXPECTED",
				},
				After: map[string]any{
					"obligation_id": obligation.ID,
					"status":        obligation.Status,
					"pod_at":        completedAt,
					"due_at":        obligation.DueAt,
				},
				CorrelationID: reqctx.RequestID(ctx),
			}); err != nil {
				return err
			}
		}

		out = PodResult{Delivery: d, Assignment: a, Obligation: obligation}
		return rec.Record(ctx, tx, actor.TenantID, out)
	})
	if err != nil {
		return PodResult{}, err
	}
	return out, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDelivery(row rowScanner) (Delivery, error) {
	var (
		out                                                   Delivery
		assignmentID, vehicleID, assignmentTenant, assignedBy *string
		grantID                                               *string
		assignedAt                                            *time.Time
	)
	if err := row.Scan(
		&out.ID, &out.PickupAddress, &out.DropoffAddress, &out.WindowStart, &out.WindowEnd,
		&out.ConsigneeName, &out.ConsigneePhone, &out.DeclaredValueMinor, &out.Currency,
		&out.Status, &out.PodAt, &out.CompletedAt, &out.CancelledAt, &out.CreatedAt,
		&assignmentID, &vehicleID, &assignmentTenant, &grantID, &assignedAt, &assignedBy,
	); err != nil {
		return Delivery{}, err
	}
	out.EffectiveStatus = out.Status
	if assignmentID != nil && vehicleID != nil && assignmentTenant != nil && assignedAt != nil && assignedBy != nil {
		out.CurrentAssignment = &Assignment{
			ID:         *assignmentID,
			DeliveryID: out.ID,
			TenantID:   *assignmentTenant,
			VehicleID:  *vehicleID,
			GrantID:    grantID,
			AssignedAt: *assignedAt,
			AssignedBy: *assignedBy,
		}
	}
	return out, nil
}

func loadAssignments(ctx context.Context, tx pgx.Tx, deliveryID string) ([]Assignment, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text, delivery_id::text, vehicle_id::text, tenant_id::text, grant_id::text,
		       assigned_at, released_at, assigned_by::text
		  FROM core.assignments
		 WHERE delivery_id = $1
		 ORDER BY assigned_at, id`, deliveryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := make([]Assignment, 0)
	for rows.Next() {
		var a Assignment
		if err := rows.Scan(&a.ID, &a.DeliveryID, &a.VehicleID, &a.TenantID, &a.GrantID,
			&a.AssignedAt, &a.ReleasedAt, &a.AssignedBy); err != nil {
			return nil, err
		}
		history = append(history, a)
	}
	return history, rows.Err()
}

type deliveryCursor struct {
	CreatedAt time.Time
	ID        string
}

func encodeDeliveryCursor(d Delivery) string {
	raw := d.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + d.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeDeliveryCursor(encoded string) (deliveryCursor, error) {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return deliveryCursor{}, err
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 || !isUUID(parts[1]) {
		return deliveryCursor{}, errors.New("invalid cursor")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, parts[0])
	if err != nil {
		return deliveryCursor{}, err
	}
	return deliveryCursor{CreatedAt: createdAt.UTC(), ID: parts[1]}, nil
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

func validDeliveryStatus(status string) bool {
	switch status {
	case "OPEN", "ASSIGNED", "DELIVERED", "CANCELLED", "COMPLETED":
		return true
	default:
		return false
	}
}

func isTerminalDeliveryStatus(status string) bool {
	switch status {
	case "CANCELLED", "DELIVERED", "COMPLETED":
		return true
	default:
		return false
	}
}

// granteeCanSeeDelivery mirrors the deliveries_grantee_select RLS policy so
// the API behaves the same on a superuser connection (local Compose) and on a
// non-superuser connection (hosted). An open assignment under a grant keeps
// the delivery visible even after grant expiry so a POD completed before the
// cutoff can still be recorded (D-11), and transiently while that POD updates
// the row. Otherwise a grant lets B read while draining even after revoke
// until expiry or terminal delivery, and an open unexpired offer makes it
// visible so B can accept it.
func granteeCanSeeDelivery(ctx context.Context, tx pgx.Tx, deliveryID, ownerTenantID, granteeTenantID, status string, now time.Time) (bool, error) {
	var visible bool
	err := tx.QueryRow(ctx, `
		SELECT core.grantee_open_assignment($1)
		    OR (
		        $5 NOT IN ('CANCELLED', 'DELIVERED', 'COMPLETED')
		        AND (
		            EXISTS (
		                SELECT 1 FROM core.grants g
		                 WHERE g.delivery_id = $1
		                   AND g.grantor_tenant_id = $2
		                   AND g.grantee_tenant_id = $3
		                   AND g.expires_at > $4
		            )
		            OR EXISTS (
		                SELECT 1 FROM core.offers o
		                 WHERE o.delivery_id = $1
		                   AND o.from_tenant_id = $2
		                   AND o.to_tenant_id = $3
		                   AND o.status = 'OPEN'
		                   AND o.expires_at > $4
		            )
		        )
		    )`, deliveryID, ownerTenantID, granteeTenantID, now, status).Scan(&visible)
	return visible, err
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

func requireUser(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant user only")
	}
	return nil
}

func requireDispatcher(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" || actor.Role != "dispatcher" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "dispatcher only")
	}
	return nil
}

func uniqueViolationConstraint(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return pgErr.ConstraintName
	}
	return ""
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
