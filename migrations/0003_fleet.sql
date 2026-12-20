-- 0003_fleet: vehicles, drivers and device credentials (Phase 2 milestone M2;
-- docs/design/phase2-core-design.md §4.3, §5.2).
--
-- Row-level security here deliberately has no platform-administrator bypass:
-- FR-04 says a platform admin may read tenant metadata and audit events, never
-- business records such as vehicles or drivers. Tenant users see only their own
-- tenant's rows; Core still filters tenant_id explicitly in every query.

CREATE TABLE core.vehicles (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    plate       text NOT NULL,
    kind        text NOT NULL,             -- free text in v1: truck, van, bike
    capacity_kg integer NOT NULL CHECK (capacity_kg > 0),
    op_status   text NOT NULL DEFAULT 'available'
                CHECK (op_status IN ('available', 'offline', 'maintenance')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT vehicles_plate_not_blank CHECK (btrim(plate) <> ''),
    CONSTRAINT vehicles_kind_not_blank CHECK (btrim(kind) <> '')
);
CREATE UNIQUE INDEX vehicles_tenant_plate_key ON core.vehicles (tenant_id, upper(plate));
-- The composite unique index lets drivers/credentials reference a vehicle and
-- its tenant together, so the database itself refuses a cross-tenant attachment.
CREATE UNIQUE INDEX vehicles_id_tenant_key ON core.vehicles (id, tenant_id);
CREATE INDEX vehicles_by_tenant ON core.vehicles (tenant_id, created_at, id);

CREATE TABLE core.drivers (
    id          uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    name        text NOT NULL,
    phone       text NOT NULL,
    vehicle_id  uuid,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT drivers_name_not_blank CHECK (btrim(name) <> ''),
    CONSTRAINT drivers_phone_not_blank CHECK (btrim(phone) <> ''),
    FOREIGN KEY (vehicle_id, tenant_id) REFERENCES core.vehicles (id, tenant_id)
);
CREATE INDEX drivers_by_tenant ON core.drivers (tenant_id, created_at, id);

-- Secret shown once; bound to exactly one vehicle (FR-05). Only the SHA-256
-- hash is stored. One active credential per vehicle, enforced by a partial
-- unique index; revoking keeps the row as history.
CREATE TABLE core.device_credentials (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id    uuid NOT NULL REFERENCES core.tenants(id),
    vehicle_id   uuid NOT NULL,
    secret_hash  bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz,
    FOREIGN KEY (vehicle_id, tenant_id) REFERENCES core.vehicles (id, tenant_id)
);
CREATE UNIQUE INDEX device_credentials_one_active
    ON core.device_credentials (vehicle_id) WHERE revoked_at IS NULL;
CREATE INDEX device_credentials_by_tenant ON core.device_credentials (tenant_id, created_at DESC);

ALTER TABLE core.vehicles ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.vehicles FORCE ROW LEVEL SECURITY;
CREATE POLICY vehicles_isolation ON core.vehicles
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());

ALTER TABLE core.drivers ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.drivers FORCE ROW LEVEL SECURITY;
CREATE POLICY drivers_isolation ON core.drivers
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());

ALTER TABLE core.device_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.device_credentials FORCE ROW LEVEL SECURITY;
CREATE POLICY device_credentials_isolation ON core.device_credentials
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());
