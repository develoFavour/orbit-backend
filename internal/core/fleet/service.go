// Package fleet owns vehicles, drivers and device credentials (Phase 2
// milestone M2; docs/design/phase2-core-design.md §4.3, §5.2).
//
// The operator-set state is stored (available, offline, maintenance). The
// derived "assigned" state is not: it comes from whether an open assignment
// exists in core.assignments (M3). An assigned vehicle reports
// effective_status "assigned" until its assignment is released.
package fleet

import (
	"context"
	"errors"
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

// Vehicle is the read model of a vehicle. Assigned and EffectiveStatus are
// derived facts, never stored columns.
type Vehicle struct {
	ID              string    `json:"id"`
	Plate           string    `json:"plate"`
	Kind            string    `json:"kind"`
	CapacityKg      int       `json:"capacity_kg"`
	OpStatus        string    `json:"op_status"`
	Assigned        bool      `json:"assigned"`
	EffectiveStatus string    `json:"effective_status"`
	CreatedAt       time.Time `json:"created_at"`
}

// Driver is a person record attached optionally to one vehicle. A driver has
// no login and no permissions in v1.
type Driver struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Phone     string    `json:"phone"`
	VehicleID *string   `json:"vehicle_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// DeviceCredential is returned only when a secret is issued. Secret is shown
// once; the database stores only its SHA-256 hash.
type DeviceCredential struct {
	ID        string    `json:"id"`
	VehicleID string    `json:"vehicle_id"`
	Secret    string    `json:"secret"`
	CreatedAt time.Time `json:"created_at"`
}

// CreateVehicleInput is the body of POST /v1/vehicles.
type CreateVehicleInput struct {
	Plate      string `json:"plate"`
	Kind       string `json:"kind"`
	CapacityKg int    `json:"capacity_kg"`
}

// UpdateVehicleInput is the body of PATCH /v1/vehicles/{vehicleID}.
type UpdateVehicleInput struct {
	OpStatus *string `json:"op_status"`
}

// CreateDriverInput is the body of POST /v1/drivers.
type CreateDriverInput struct {
	Name      string  `json:"name"`
	Phone     string  `json:"phone"`
	VehicleID *string `json:"vehicle_id"`
}

// Service holds the fleet operations. Every method opens its own transaction
// with the caller's tenant already applied.
type Service struct {
	Pool *pgxpool.Pool
	Auth *auth.Service
	Now  func() time.Time
}

// NewService wires a fleet service.
func NewService(pool *pgxpool.Pool, authSvc *auth.Service) *Service {
	return &Service{Pool: pool, Auth: authSvc, Now: time.Now}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// CreateVehicle registers a vehicle for the caller's tenant (UC-03, FR-06).
func (s *Service) CreateVehicle(ctx context.Context, actor auth.Principal, in CreateVehicleInput, rec *idem.Recorder) (Vehicle, error) {
	if err := requireAdmin(actor); err != nil {
		return Vehicle{}, err
	}
	plate := strings.TrimSpace(in.Plate)
	if plate == "" || len(plate) > 32 {
		return Vehicle{}, httpx.E(http.StatusBadRequest, "INVALID_PLATE", "plate is required and must be at most 32 characters")
	}
	kind := strings.TrimSpace(in.Kind)
	if kind == "" || len(kind) > 50 {
		return Vehicle{}, httpx.E(http.StatusBadRequest, "INVALID_KIND", "kind is required and must be at most 50 characters")
	}
	if in.CapacityKg <= 0 || in.CapacityKg > 1_000_000 {
		return Vehicle{}, httpx.E(http.StatusBadRequest, "INVALID_CAPACITY", "capacity_kg must be between 1 and 1000000")
	}

	var out Vehicle
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		err := tx.QueryRow(ctx, `
			INSERT INTO core.vehicles (tenant_id, plate, kind, capacity_kg)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text, plate, kind, capacity_kg, op_status, created_at`,
			actor.TenantID, plate, kind, in.CapacityKg,
		).Scan(&out.ID, &out.Plate, &out.Kind, &out.CapacityKg, &out.OpStatus, &out.CreatedAt)
		if isUniqueViolation(err) {
			return httpx.E(http.StatusConflict, "PLATE_TAKEN", "a vehicle with this plate already exists in the tenant")
		}
		if err != nil {
			return err
		}
		out.Assigned = false // a vehicle created in this transaction has no assignment yet
		out.EffectiveStatus = out.OpStatus

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "vehicle.created",
			SubjectType:   "vehicle",
			SubjectID:     out.ID,
			After:         map[string]any{"plate": out.Plate, "kind": out.Kind, "capacity_kg": out.CapacityKg, "op_status": out.OpStatus},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"vehicle": out})
	})
	if err != nil {
		return Vehicle{}, err
	}
	return out, nil
}

// ListVehicles returns the caller's tenant vehicles with the derived state.
func (s *Service) ListVehicles(ctx context.Context, actor auth.Principal) ([]Vehicle, error) {
	if err := requireUser(actor); err != nil {
		return nil, err
	}
	vehicles := make([]Vehicle, 0)
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT v.id::text, v.plate, v.kind, v.capacity_kg, v.op_status, v.created_at,
			       EXISTS (
			           SELECT 1 FROM core.assignments a
			            WHERE a.tenant_id = v.tenant_id
			              AND a.vehicle_id = v.id
			              AND a.released_at IS NULL
			       )
			  FROM core.vehicles v
			 WHERE v.tenant_id = $1
			 ORDER BY v.created_at, v.id`, actor.TenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v Vehicle
			if err := rows.Scan(&v.ID, &v.Plate, &v.Kind, &v.CapacityKg, &v.OpStatus, &v.CreatedAt, &v.Assigned); err != nil {
				return err
			}
			v.EffectiveStatus = effectiveStatus(v)
			vehicles = append(vehicles, v)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return vehicles, nil
}

// GetVehicle reads one vehicle in the caller's tenant.
func (s *Service) GetVehicle(ctx context.Context, actor auth.Principal, vehicleID string) (Vehicle, error) {
	if err := requireUser(actor); err != nil {
		return Vehicle{}, err
	}
	if !isUUID(vehicleID) {
		return Vehicle{}, httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
	}
	var out Vehicle
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			SELECT v.id::text, v.plate, v.kind, v.capacity_kg, v.op_status, v.created_at,
			       EXISTS (
			           SELECT 1 FROM core.assignments a
			            WHERE a.tenant_id = v.tenant_id
			              AND a.vehicle_id = v.id
			              AND a.released_at IS NULL
			       )
			  FROM core.vehicles v
			 WHERE v.tenant_id = $1 AND v.id = $2`, actor.TenantID, vehicleID,
		).Scan(&out.ID, &out.Plate, &out.Kind, &out.CapacityKg, &out.OpStatus, &out.CreatedAt, &out.Assigned)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}
		if err != nil {
			return err
		}
		out.EffectiveStatus = effectiveStatus(out)
		return nil
	})
	if err != nil {
		return Vehicle{}, err
	}
	return out, nil
}

// UpdateVehicle changes the operator-set status (FR-08). It never writes
// "assigned"; that is derived.
func (s *Service) UpdateVehicle(ctx context.Context, actor auth.Principal, vehicleID string, in UpdateVehicleInput, rec *idem.Recorder) (Vehicle, error) {
	if err := requireAdmin(actor); err != nil {
		return Vehicle{}, err
	}
	if !isUUID(vehicleID) {
		return Vehicle{}, httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
	}
	if in.OpStatus == nil {
		return Vehicle{}, httpx.E(http.StatusBadRequest, "VALIDATION", "op_status is required")
	}
	status := strings.TrimSpace(*in.OpStatus)
	if status != "available" && status != "offline" && status != "maintenance" {
		return Vehicle{}, httpx.E(http.StatusBadRequest, "INVALID_OP_STATUS",
			"op_status must be available, offline or maintenance")
	}

	var out Vehicle
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		err := tx.QueryRow(ctx, `
			SELECT id::text, plate, kind, capacity_kg, op_status, created_at
			  FROM core.vehicles
			 WHERE tenant_id = $1 AND id = $2
			   FOR UPDATE`, actor.TenantID, vehicleID,
		).Scan(&out.ID, &out.Plate, &out.Kind, &out.CapacityKg, &out.OpStatus, &out.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}
		if err != nil {
			return err
		}

		before := map[string]any{"op_status": out.OpStatus}
		if _, err := tx.Exec(ctx,
			`UPDATE core.vehicles SET op_status = $3 WHERE tenant_id = $1 AND id = $2`,
			actor.TenantID, vehicleID, status,
		); err != nil {
			return err
		}
		out.OpStatus = status
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
			    SELECT 1 FROM core.assignments a
			     WHERE a.tenant_id = $1 AND a.vehicle_id = $2 AND a.released_at IS NULL
			)`, actor.TenantID, vehicleID,
		).Scan(&out.Assigned); err != nil {
			return err
		}
		out.EffectiveStatus = effectiveStatus(out)

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "vehicle.updated",
			SubjectType:   "vehicle",
			SubjectID:     out.ID,
			Before:        before,
			After:         map[string]any{"op_status": out.OpStatus},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"vehicle": out})
	})
	if err != nil {
		return Vehicle{}, err
	}
	return out, nil
}

// IssueDeviceCredential creates one active secret for a vehicle (FR-05). The
// secret is returned once; only its hash is stored.
func (s *Service) IssueDeviceCredential(ctx context.Context, actor auth.Principal, vehicleID string) (DeviceCredential, error) {
	if err := requireAdmin(actor); err != nil {
		return DeviceCredential{}, err
	}
	if !isUUID(vehicleID) {
		return DeviceCredential{}, httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
	}

	secret, secretHash, err := auth.NewToken()
	if err != nil {
		return DeviceCredential{}, err
	}

	var out DeviceCredential
	err = store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		var exists bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM core.vehicles WHERE tenant_id = $1 AND id = $2)`,
			actor.TenantID, vehicleID,
		).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}

		err := tx.QueryRow(ctx, `
			INSERT INTO core.device_credentials (tenant_id, vehicle_id, secret_hash, created_at)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text, vehicle_id::text, created_at`,
			actor.TenantID, vehicleID, secretHash, s.now(),
		).Scan(&out.ID, &out.VehicleID, &out.CreatedAt)
		if isUniqueViolation(err) {
			return httpx.E(http.StatusConflict, "DEVICE_CREDENTIAL_EXISTS",
				"this vehicle already has an active device credential; revoke it first")
		}
		if err != nil {
			return err
		}
		out.Secret = secret

		return audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "vehicle.credential_issued",
			SubjectType:   "vehicle",
			SubjectID:     vehicleID,
			After:         map[string]any{"credential_id": out.ID},
			CorrelationID: reqctx.RequestID(ctx),
		})
	})
	if err != nil {
		return DeviceCredential{}, err
	}
	return out, nil
}

// RevokeDeviceCredential revokes the active secret for a vehicle. Revoking
// twice is not an error; the row stays as history.
func (s *Service) RevokeDeviceCredential(ctx context.Context, actor auth.Principal, vehicleID string) error {
	if err := requireAdmin(actor); err != nil {
		return err
	}
	if !isUUID(vehicleID) {
		return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
	}
	return store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		now := s.now()
		var credentialID string
		err := tx.QueryRow(ctx, `
			UPDATE core.device_credentials
			   SET revoked_at = $3
			 WHERE tenant_id = $1 AND vehicle_id = $2 AND revoked_at IS NULL
			 RETURNING id::text`, actor.TenantID, vehicleID, now,
		).Scan(&credentialID)
		if errors.Is(err, pgx.ErrNoRows) {
			var exists bool
			if qerr := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM core.vehicles WHERE tenant_id = $1 AND id = $2)`,
				actor.TenantID, vehicleID,
			).Scan(&exists); qerr != nil {
				return qerr
			}
			if !exists {
				return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
			}
			return nil // already revoked or never issued
		}
		if err != nil {
			return err
		}

		return audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "vehicle.credential_revoked",
			SubjectType:   "vehicle",
			SubjectID:     vehicleID,
			Before:        map[string]any{"credential_id": credentialID, "revoked_at": nil},
			After:         map[string]any{"credential_id": credentialID, "revoked_at": now},
			CorrelationID: reqctx.RequestID(ctx),
		})
	})
}

// CreateDriver registers a driver, optionally attached to one vehicle (FR-07).
func (s *Service) CreateDriver(ctx context.Context, actor auth.Principal, in CreateDriverInput, rec *idem.Recorder) (Driver, error) {
	if err := requireAdmin(actor); err != nil {
		return Driver{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 120 {
		return Driver{}, httpx.E(http.StatusBadRequest, "INVALID_NAME", "name is required and must be at most 120 characters")
	}
	phone := strings.TrimSpace(in.Phone)
	if phone == "" || len(phone) > 32 {
		return Driver{}, httpx.E(http.StatusBadRequest, "INVALID_PHONE", "phone is required and must be at most 32 characters")
	}
	var vehicleID *string
	if in.VehicleID != nil {
		id := strings.TrimSpace(*in.VehicleID)
		if !isUUID(id) {
			return Driver{}, httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}
		vehicleID = &id
	}

	var out Driver
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		if err := rec.Begin(ctx, tx, actor.TenantID); err != nil {
			return err
		}
		if rec.Replayed() {
			return nil
		}

		if vehicleID != nil {
			var exists bool
			if err := tx.QueryRow(ctx,
				`SELECT EXISTS (SELECT 1 FROM core.vehicles WHERE tenant_id = $1 AND id = $2)`,
				actor.TenantID, *vehicleID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
			}
		}

		err := tx.QueryRow(ctx, `
			INSERT INTO core.drivers (tenant_id, name, phone, vehicle_id)
			VALUES ($1, $2, $3, $4)
			RETURNING id::text, name, phone, vehicle_id::text, created_at`,
			actor.TenantID, name, phone, vehicleID,
		).Scan(&out.ID, &out.Name, &out.Phone, &out.VehicleID, &out.CreatedAt)
		if isForeignKeyViolation(err) {
			return httpx.E(http.StatusNotFound, "VEHICLE_NOT_FOUND", "vehicle not found")
		}
		if err != nil {
			return err
		}

		if err := audit.Write(ctx, tx, audit.Event{
			TenantID:      actor.TenantID,
			ActorType:     "user",
			ActorID:       actor.UserID,
			Action:        "driver.created",
			SubjectType:   "driver",
			SubjectID:     out.ID,
			After:         map[string]any{"name": out.Name, "phone": out.Phone, "vehicle_id": out.VehicleID},
			CorrelationID: reqctx.RequestID(ctx),
		}); err != nil {
			return err
		}
		return rec.Record(ctx, tx, actor.TenantID, map[string]any{"driver": out})
	})
	if err != nil {
		return Driver{}, err
	}
	return out, nil
}

// ListDrivers lists the caller's tenant drivers.
func (s *Service) ListDrivers(ctx context.Context, actor auth.Principal) ([]Driver, error) {
	if err := requireUser(actor); err != nil {
		return nil, err
	}
	drivers := make([]Driver, 0)
	err := store.WithTenant(ctx, s.Pool, actor.TenantID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id::text, name, phone, vehicle_id::text, created_at
			  FROM core.drivers
			 WHERE tenant_id = $1
			 ORDER BY created_at, id`, actor.TenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var d Driver
			if err := rows.Scan(&d.ID, &d.Name, &d.Phone, &d.VehicleID, &d.CreatedAt); err != nil {
				return err
			}
			drivers = append(drivers, d)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return drivers, nil
}

func effectiveStatus(v Vehicle) string {
	if v.Assigned {
		return "assigned"
	}
	return v.OpStatus
}

func requireUser(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant user only")
	}
	return nil
}

func requireAdmin(actor auth.Principal) error {
	if actor.Kind != auth.KindUser || actor.TenantID == "" || actor.Role != "tenant_admin" {
		return httpx.E(http.StatusForbidden, "FORBIDDEN", "tenant administrator only")
	}
	return nil
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func isForeignKeyViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23503"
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
