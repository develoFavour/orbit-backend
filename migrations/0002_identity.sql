-- 0002_identity: tenants, users, sessions, platform administrators, audit and
-- idempotency keys (Phase 2 milestone M1; docs/design/phase2-core-design.md §5.1, §5.7).
--
-- Row-level security (Q-02) is enabled and forced on every tenant-owned table.
-- The tenant id comes from `app.tenant_id`, set per transaction by Core from the
-- session lookup (ADR-0004); `app.platform_admin` is set only for the operations
-- a platform administrator is allowed to perform. Both are transaction-local.
--
-- Note: a PostgreSQL superuser always bypasses RLS. Locally the Compose role is
-- a superuser, so the policies are a second wall on hosted environments and in
-- the tests that switch to the non-superuser role.

CREATE TABLE core.tenants (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    slug         text NOT NULL,
    name         text NOT NULL,
    country      char(2) NOT NULL,
    currency     char(3) NOT NULL,
    status       text NOT NULL DEFAULT 'active'
                 CHECK (status IN ('active', 'suspended')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    suspended_at timestamptz,
    CONSTRAINT tenants_slug_format CHECK (slug ~ '^[a-z0-9][a-z0-9-]{1,38}[a-z0-9]$'),
    CONSTRAINT tenants_country_format CHECK (country ~ '^[A-Z]{2}$'),
    CONSTRAINT tenants_currency_format CHECK (currency ~ '^[A-Z]{3}$')
);
CREATE UNIQUE INDEX tenants_slug_key ON core.tenants (lower(slug));

CREATE TABLE core.users (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id),
    email         text NOT NULL,
    password_hash text NOT NULL DEFAULT '',          -- empty until an invited user activates
    role          text NOT NULL
                  CHECK (role IN ('tenant_admin', 'dispatcher', 'read_only')),
    status        text NOT NULL DEFAULT 'active'
                  CHECK (status IN ('invited', 'active', 'deactivated')),
    -- One-time activation secret for the first tenant administrator (UC-01).
    -- Only its SHA-256 hash is stored; the plaintext is shown once at onboarding.
    activation_token_hash bytea,
    activation_expires_at timestamptz,
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX users_tenant_email_key ON core.users (tenant_id, lower(email));

-- Bearer sessions (ADR-0004). Only the SHA-256 hash of the token is stored.
CREATE TABLE core.sessions (
    token_hash   bytea PRIMARY KEY,
    user_id      uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    tenant_id    uuid NOT NULL REFERENCES core.tenants(id),
    created_at   timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL,
    revoked_at   timestamptz
);
CREATE INDEX sessions_by_user ON core.sessions (user_id) WHERE revoked_at IS NULL;
CREATE INDEX sessions_by_tenant ON core.sessions (tenant_id) WHERE revoked_at IS NULL;

CREATE TABLE core.platform_admins (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    email         text NOT NULL,
    password_hash text NOT NULL,
    status        text NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active', 'deactivated')),
    created_at    timestamptz NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX platform_admins_email_key ON core.platform_admins (lower(email));

CREATE TABLE core.platform_sessions (
    token_hash        bytea PRIMARY KEY,
    platform_admin_id uuid NOT NULL REFERENCES core.platform_admins(id) ON DELETE CASCADE,
    created_at        timestamptz NOT NULL DEFAULT now(),
    last_seen_at      timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    revoked_at        timestamptz
);
CREATE INDEX platform_sessions_by_admin
    ON core.platform_sessions (platform_admin_id) WHERE revoked_at IS NULL;

-- Append-only operational history. Also the delivery timeline (FR-14).
CREATE TABLE core.audit_events (
    id             bigserial PRIMARY KEY,
    tenant_id      uuid REFERENCES core.tenants(id),
    actor_type     text NOT NULL
                   CHECK (actor_type IN ('user', 'platform_admin', 'device', 'system')),
    actor_id       uuid,
    action         text NOT NULL,
    subject_type   text NOT NULL,
    subject_id     uuid NOT NULL,
    before         jsonb,
    after          jsonb,
    correlation_id text NOT NULL DEFAULT '',
    at             timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_by_subject ON core.audit_events (subject_type, subject_id, id);
CREATE INDEX audit_by_tenant ON core.audit_events (tenant_id, id DESC);

-- Postgres-authoritative idempotency keys (Q-03); Redis may cache, never replace.
CREATE TABLE core.idempotency_keys (
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id),
    key           text NOT NULL,
    request_hash  bytea NOT NULL,
    status_code   integer,
    response_body jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, key)
);

-- ---------------------------------------------------------------------------
-- Row-level security helpers and policies
-- ---------------------------------------------------------------------------

CREATE FUNCTION core.current_tenant_id() RETURNS uuid
LANGUAGE sql STABLE AS $$
    SELECT NULLIF(current_setting('app.tenant_id', true), '')::uuid
$$;

CREATE FUNCTION core.is_platform_admin() RETURNS boolean
LANGUAGE sql STABLE AS $$
    SELECT coalesce(current_setting('app.platform_admin', true), '') = 'true'
$$;

ALTER TABLE core.users ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.users FORCE ROW LEVEL SECURITY;
CREATE POLICY users_isolation ON core.users
    USING (core.is_platform_admin() OR tenant_id = core.current_tenant_id())
    WITH CHECK (core.is_platform_admin() OR tenant_id = core.current_tenant_id());

ALTER TABLE core.sessions ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.sessions FORCE ROW LEVEL SECURITY;
CREATE POLICY sessions_isolation ON core.sessions
    USING (core.is_platform_admin() OR tenant_id = core.current_tenant_id())
    WITH CHECK (core.is_platform_admin() OR tenant_id = core.current_tenant_id());

ALTER TABLE core.audit_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.audit_events FORCE ROW LEVEL SECURITY;
CREATE POLICY audit_isolation ON core.audit_events
    USING (core.is_platform_admin() OR tenant_id = core.current_tenant_id())
    WITH CHECK (core.is_platform_admin() OR tenant_id = core.current_tenant_id());

ALTER TABLE core.idempotency_keys ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.idempotency_keys FORCE ROW LEVEL SECURITY;
CREATE POLICY idempotency_isolation ON core.idempotency_keys
    USING (tenant_id = core.current_tenant_id())
    WITH CHECK (tenant_id = core.current_tenant_id());
