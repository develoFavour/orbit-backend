-- 0006_self_service_onboarding: self-service workspace registration, email
-- verification tokens, progressive company profile and onboarding metadata
-- (docs/design/phase2-core-design.md §4.1, §5.1).
--
-- A self-service signup creates a pending_verification tenant and an invited
-- first tenant_admin whose password is already hashed. The workspace cannot be
-- used until the emailed single-use token is consumed and both rows become
-- active. Platform-admin assisted onboarding still inserts an active tenant
-- directly and keeps its one-time activation secret flow.
--
-- Only the SHA-256 hash of a verification token is stored. Tokens are
-- single-use (consumed_at), expire after 24 h and are invalidated when a newer
-- one is issued (superseded_at). Abandoned pending workspaces are deleted by
-- the cleanup sweep, releasing their slug.

ALTER TABLE core.tenants
    DROP CONSTRAINT tenants_status_check;
ALTER TABLE core.tenants
    ADD CONSTRAINT tenants_status_check
        CHECK (status IN ('pending_verification', 'active', 'suspended'));

ALTER TABLE core.tenants
    ADD COLUMN legal_name        text,
    ADD COLUMN company_type      text
        CHECK (company_type IN ('fleet_operator', 'freight_forwarder', 'shipper', 'other')),
    ADD COLUMN business_phone    text,
    ADD COLUMN city              text,
    ADD COLUMN state             text,
    ADD COLUMN timezone          text NOT NULL DEFAULT 'Africa/Lagos',
    ADD COLUMN fleet_size_band   text
        CHECK (fleet_size_band IN ('1-5', '6-20', '21-100', '100+')),
    ADD COLUMN terms_accepted_at timestamptz,
    ADD COLUMN terms_version     text,
    ADD COLUMN verified_at       timestamptz;

ALTER TABLE core.users
    ADD COLUMN full_name         text NOT NULL DEFAULT '',
    ADD COLUMN email_verified_at timestamptz;

CREATE TABLE core.email_verifications (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    user_id       uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    token_hash    bytea NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,
    consumed_at   timestamptz,
    superseded_at timestamptz,
    CONSTRAINT email_verifications_token_hash_key UNIQUE (token_hash),
    CONSTRAINT email_verifications_expiry_after_creation CHECK (expires_at > created_at),
    CONSTRAINT email_verifications_consume_after_creation
        CHECK (consumed_at IS NULL OR consumed_at >= created_at),
    CONSTRAINT email_verifications_supersede_after_creation
        CHECK (superseded_at IS NULL OR superseded_at >= created_at)
);
-- At most one usable token per user; issuing a new one supersedes the old row.
CREATE UNIQUE INDEX email_verifications_one_active_per_user
    ON core.email_verifications (user_id)
    WHERE consumed_at IS NULL AND superseded_at IS NULL;
CREATE INDEX email_verifications_by_user
    ON core.email_verifications (user_id, created_at DESC);
CREATE INDEX email_verifications_by_tenant
    ON core.email_verifications (tenant_id, created_at DESC);

-- RLS follows users/sessions: platform operations may read/write verification
-- rows, and a tenant context sees only its own. There is no business data here,
-- only hashes and timestamps. Public verification looks rows up by token hash
-- through the platform/system context and still filters explicitly.
ALTER TABLE core.email_verifications ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.email_verifications FORCE ROW LEVEL SECURITY;
CREATE POLICY email_verifications_isolation ON core.email_verifications
    USING (core.is_platform_admin() OR tenant_id = core.current_tenant_id())
    WITH CHECK (core.is_platform_admin() OR tenant_id = core.current_tenant_id());
