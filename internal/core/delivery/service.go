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
	VehicleID  string     `json:"vehicle_id"`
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
		       a.id::text, a.vehicle_id::text, a.assigned_at, a.assigned_by::text
		  FROM core.deliveries d
		  LEFT JOIN core.assignments a
		    ON a.delivery_id = d.id AND a.tenant_id = d.tenant_id AND a.released_at IS NULL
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
			       a.id::text, a.vehicle_id::text, a.assigned_at, a.assigned_by::text
			  FROM core.deliveries d
			  LEFT JOIN core.assignments a
			    ON a.delivery_id = d.id AND a.tenant_id = d.tenant_id AND a.released_at IS NULL
			 WHERE d.tenant_id = $1 AND d.id = $2`, actor.TenantID, deliveryID)
		var err error
		out, err = scanDelivery(row)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "DELIVERY_NOT_FOUND", "delivery not found")
		}
		if err != nil {
			return err
		}

		history, err := loadAssignments(ctx, tx, actor.TenantID, deliveryID)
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
// transaction (FR-16, FR-22, FR-23). The partial unique indexes are the
// arbiters under concurrency: this function never checks "is the vehicle
// free?" first, so two simultaneous requests cannot both see a free vehicle.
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

		// Lock the delivery so assignments and releases for the same job are
		// serialized. Concurrent assignments of the same vehicle to different
		// deliveries are decided by assignments_one_open_per_vehicle.
		var status string
		err := tx.QueryRow(ctx, `
			SELECT status FROM core.deliveries
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, deliveryID).Scan(&status)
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

		var previousID, previousVehicleID *string
		if status == "ASSIGNED" {
			var prevID, prevVehicle string
			err := tx.QueryRow(ctx, `
				SELECT id::text, vehicle_id::text FROM core.assignments
				 WHERE tenant_id = $1 AND delivery_id = $2 AND released_at IS NULL
				   FOR UPDATE`, actor.TenantID, deliveryID).Scan(&prevID, &prevVehicle)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			if err == nil {
				if prevVehicle == vehicleID {
					return httpx.E(http.StatusConflict, "VEHICLE_ALREADY_ASSIGNED",
						"vehicle is already assigned to this delivery")
				}
				previousID, previousVehicleID = &prevID, &prevVehicle
			}
		}

		now := s.now()
		if previousID != nil {
			// Reassignment closes the old row and opens a new one in the same
			// transaction; a failure below rolls the release back too.
			if _, err := tx.Exec(ctx, `
				UPDATE core.assignments SET released_at = $3
				 WHERE tenant_id = $1 AND id = $2 AND released_at IS NULL`,
				actor.TenantID, *previousID, now); err != nil {
				return err
			}
		}

		err = tx.QueryRow(ctx, `
			INSERT INTO core.assignments (tenant_id, delivery_id, vehicle_id, assigned_by, assigned_at)
			VALUES ($1, $2, $3, $4, $5)
			RETURNING id::text, delivery_id::text, vehicle_id::text, assigned_at, assigned_by::text`,
			actor.TenantID, deliveryID, vehicleID, actor.UserID, now,
		).Scan(&out.ID, &out.DeliveryID, &out.VehicleID, &out.AssignedAt, &out.AssignedBy)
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
			if _, err := tx.Exec(ctx, `
				UPDATE core.deliveries SET status = 'ASSIGNED'
				 WHERE tenant_id = $1 AND id = $2 AND status = 'OPEN'`,
				actor.TenantID, deliveryID); err != nil {
				return err
			}
		}

		action := "delivery.assigned"
		before := map[string]any{"status": "OPEN"}
		if previousID != nil {
			action = "delivery.reassigned"
			before = map[string]any{
				"status":        "ASSIGNED",
				"assignment_id": *previousID,
				"vehicle_id":    *previousVehicleID,
				"released_at":   now,
			}
		} else if status == "ASSIGNED" {
			before = map[string]any{"status": "ASSIGNED"}
		}
		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    actor.TenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      action,
			SubjectType: "delivery",
			SubjectID:   deliveryID,
			Before:      before,
			After: map[string]any{
				"status":        "ASSIGNED",
				"assignment_id": out.ID,
				"vehicle_id":    out.VehicleID,
			},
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
// OPEN. The released row stays as history (FR-16); releasing an already
// released assignment is a conflict, not a silent success.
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

		var status string
		err := tx.QueryRow(ctx, `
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
			SELECT id::text, delivery_id::text, vehicle_id::text, assigned_at, released_at, assigned_by::text
			  FROM core.assignments
			 WHERE tenant_id = $1 AND delivery_id = $2 AND id = $3
			   FOR UPDATE`, actor.TenantID, deliveryID, assignmentID,
		).Scan(&out.ID, &out.DeliveryID, &out.VehicleID, &out.AssignedAt, &releasedAt, &out.AssignedBy)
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

		now := s.now()
		if _, err := tx.Exec(ctx, `
			UPDATE core.assignments SET released_at = $4
			 WHERE tenant_id = $1 AND delivery_id = $2 AND id = $3 AND released_at IS NULL`,
			actor.TenantID, deliveryID, assignmentID, now); err != nil {
			return err
		}
		out.ReleasedAt = &now

		if _, err := tx.Exec(ctx, `
			UPDATE core.deliveries SET status = 'OPEN'
			 WHERE tenant_id = $1 AND id = $2 AND status = 'ASSIGNED'`,
			actor.TenantID, deliveryID); err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:    actor.TenantID,
			ActorType:   "user",
			ActorID:     actor.UserID,
			Action:      "delivery.released",
			SubjectType: "delivery",
			SubjectID:   deliveryID,
			Before: map[string]any{
				"status":        "ASSIGNED",
				"assignment_id": out.ID,
				"vehicle_id":    out.VehicleID,
			},
			After: map[string]any{
				"status":        "OPEN",
				"assignment_id": out.ID,
				"vehicle_id":    out.VehicleID,
				"released_at":   now,
			},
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

type rowScanner interface {
	Scan(dest ...any) error
}

func scanDelivery(row rowScanner) (Delivery, error) {
	var (
		out                                 Delivery
		assignmentID, vehicleID, assignedBy *string
		assignedAt                          *time.Time
	)
	if err := row.Scan(
		&out.ID, &out.PickupAddress, &out.DropoffAddress, &out.WindowStart, &out.WindowEnd,
		&out.ConsigneeName, &out.ConsigneePhone, &out.DeclaredValueMinor, &out.Currency,
		&out.Status, &out.PodAt, &out.CompletedAt, &out.CancelledAt, &out.CreatedAt,
		&assignmentID, &vehicleID, &assignedAt, &assignedBy,
	); err != nil {
		return Delivery{}, err
	}
	out.EffectiveStatus = out.Status
	if assignmentID != nil && vehicleID != nil && assignedAt != nil && assignedBy != nil {
		out.CurrentAssignment = &Assignment{
			ID:         *assignmentID,
			DeliveryID: out.ID,
			VehicleID:  *vehicleID,
			AssignedAt: *assignedAt,
			AssignedBy: *assignedBy,
		}
	}
	return out, nil
}

func loadAssignments(ctx context.Context, tx pgx.Tx, tenantID, deliveryID string) ([]Assignment, error) {
	rows, err := tx.Query(ctx, `
		SELECT id::text, delivery_id::text, vehicle_id::text, assigned_at, released_at, assigned_by::text
		  FROM core.assignments
		 WHERE tenant_id = $1 AND delivery_id = $2
		 ORDER BY assigned_at, id`, tenantID, deliveryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	history := make([]Assignment, 0)
	for rows.Next() {
		var a Assignment
		if err := rows.Scan(&a.ID, &a.DeliveryID, &a.VehicleID, &a.AssignedAt, &a.ReleasedAt, &a.AssignedBy); err != nil {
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
