-- 0004_deliveries: deliveries and assignments (Phase 2 milestone M3;
-- docs/design/phase2-core-design.md §4.4, §5.3).
--
-- Assignments are history rows, not columns on a delivery. Two partial unique
-- indexes enforce the concurrency rule in the database:
--   * at most one open assignment per vehicle  (the dispatch invariant)
--   * at most one open assignment per delivery (one current vehicle per job)
-- Released rows stay as history so reassignment is auditable (FR-16).
--
-- RLS follows the fleet tables: tenant rows only, with no platform-admin
-- bypass. The tenant id on an assignment is the tenant that owns the vehicle.
-- In M3 that is the same tenant as the delivery; M4 will use a grant for a
-- subcontractor's vehicle. Application queries still filter tenant_id
-- explicitly, because RLS is the second wall, not the only one.

CREATE TABLE core.deliveries (
    id                   uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id            uuid NOT NULL REFERENCES core.tenants(id),
    pickup_address       text NOT NULL,
    dropoff_address      text NOT NULL,
    window_start         timestamptz NOT NULL,
    window_end           timestamptz NOT NULL,
    consignee_name       text NOT NULL,
    consignee_phone      text NOT NULL,
    declared_value_minor bigint NOT NULL CHECK (declared_value_minor >= 0),
    currency             char(3) NOT NULL,
    status               text NOT NULL DEFAULT 'OPEN'
                         CHECK (status IN ('OPEN', 'ASSIGNED', 'DELIVERED', 'CANCELLED', 'COMPLETED')),
    pod_at               timestamptz,
    completed_at         timestamptz,
    cancelled_at         timestamptz,
    created_at           timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT deliveries_window_valid CHECK (window_end > window_start),
    CONSTRAINT deliveries_pod_window_valid CHECK (pod_at IS NULL OR pod_at >= window_start - interval '7 days'),
    CONSTRAINT deliveries_pickup_not_blank CHECK (btrim(pickup_address) <> ''),
    CONSTRAINT deliveries_dropoff_not_blank CHECK (btrim(dropoff_address) <> ''),
    CONSTRAINT deliveries_consignee_name_not_blank CHECK (btrim(consignee_name) <> ''),
    CONSTRAINT deliveries_consignee_phone_not_blank CHECK (btrim(consignee_phone) <> ''),
    CONSTRAINT deliveries_currency_format CHECK (currency ~ '^[A-Z]{3}$')
);
CREATE INDEX deliveries_by_tenant ON core.deliveries (tenant_id, created_at DESC, id DESC);
CREATE INDEX deliveries_by_tenant_status ON core.deliveries (tenant_id, status, created_at DESC, id DESC);
CREATE INDEX deliveries_by_tenant_window ON core.deliveries (tenant_id, window_start, window_end);

CREATE TABLE core.assignments (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),      -- owner of the vehicle
    delivery_id uuid NOT NULL REFERENCES core.deliveries(id),
    vehicle_id  uuid NOT NULL,
    grant_id    uuid,                                           -- used from M4 (subcontractor vehicle)
    assigned_at timestamptz NOT NULL DEFAULT now(),
    released_at timestamptz,
    assigned_by uuid NOT NULL REFERENCES core.users(id),
    CONSTRAINT assignments_release_after_assign CHECK (released_at IS NULL OR released_at >= assigned_at),
    -- The composite FK refuses attaching another tenant's vehicle even to a
    -- caller that can bypass RLS (the local superuser).
    FOREIGN KEY (vehicle_id, tenant_id) REFERENCES core.vehicles (id, tenant_id)
);
-- One open assignment per vehicle: the database decides who wins a race.
CREATE UNIQUE INDEX assignments_one_open_per_vehicle
    ON core.assignments (vehicle_id) WHERE released_at IS NULL;
-- One open assignment per delivery: reassignment releases the old row first.
CREATE UNIQUE INDEX assignments_one_open_per_delivery
    ON core.assignments (delivery_id) WHERE released_at IS NULL;
CREATE INDEX assignments_by_tenant ON core.assignments (tenant_id, assigned_at DESC, id DESC);
CREATE INDEX assignments_by_delivery_history ON core.assignments (delivery_id, assigned_at, id);

ALTER TABLE core.deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.deliveries FORCE ROW LEVEL SECURITY;
CREATE POLICY deliveries_isolation ON core.deliveries
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());

ALTER TABLE core.assignments ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.assignments FORCE ROW LEVEL SECURITY;
CREATE POLICY assignments_isolation ON core.assignments
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());
