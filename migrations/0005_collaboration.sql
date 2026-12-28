-- 0005_collaboration: offers, grants, obligations and their event log
-- (Phase 2 milestone M4; docs/design/phase2-core-design.md §4.5, §5.4–5.5).
--
-- The cross-tenant rule is "(home-tenant user) + (grant)", never the user
-- alone. Application queries still filter tenants explicitly; the policies
-- below are the second wall. They deliberately have no platform-admin bypass:
-- a platform administrator may not read tenant business records (FR-04).
--
-- Two doors cross the tenant line, and only two:
--   * an OPEN, unexpired offer lets the invitee lock the delivery for accept
--     (D-27 needs both accept and cancel to lock the delivery first);
--   * a grant lets the grantee see/act on that one delivery until it reaches
--     a terminal state or its expiry (D-18, D-10). A revoked grant keeps read
--     access while draining, but blocks new work.
--
-- Obligations are created with the grant at acceptance (one transaction,
-- §7.3). Their events are append-only and carry no status column; the status
-- view arrives with M5.

-- Composite keys let the database itself refuse attaching an offer, grant or
-- obligation to a delivery owned by a different tenant.
ALTER TABLE core.deliveries
    ADD CONSTRAINT deliveries_id_tenant_key UNIQUE (id, tenant_id);

CREATE TABLE core.offers (
    id             uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    delivery_id    uuid NOT NULL,
    from_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    to_tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    price_minor    bigint NOT NULL CHECK (price_minor > 0),
    currency       char(3) NOT NULL,
    term_days      integer NOT NULL CHECK (term_days >= 0),
    status         text NOT NULL DEFAULT 'OPEN'
                   CHECK (status IN ('OPEN', 'ACCEPTED', 'DECLINED', 'WITHDRAWN', 'EXPIRED')),
    expires_at     timestamptz NOT NULL,
    created_by     uuid NOT NULL REFERENCES core.users(id),
    created_at     timestamptz NOT NULL DEFAULT now(),
    decided_at     timestamptz,
    CONSTRAINT offers_distinct_tenants CHECK (from_tenant_id <> to_tenant_id),
    CONSTRAINT offers_expiry_after_creation CHECK (expires_at > created_at),
    CONSTRAINT offers_currency_format CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT offers_delivery_owner_fk FOREIGN KEY (delivery_id, from_tenant_id)
        REFERENCES core.deliveries (id, tenant_id),
    -- Referenced by grants so the database refuses a grant whose parties or
    -- delivery differ from the offer it came from.
    CONSTRAINT offers_id_delivery_parties_key UNIQUE (id, delivery_id, from_tenant_id, to_tenant_id)
);
-- One live offer per delivery per invitee. Expired OPEN rows are lazily
-- marked EXPIRED before a new offer is inserted, because an index predicate
-- cannot call now().
CREATE UNIQUE INDEX offers_one_open_per_pair
    ON core.offers (delivery_id, to_tenant_id) WHERE status = 'OPEN';
CREATE INDEX offers_inbox ON core.offers (to_tenant_id, created_at DESC, id DESC);
CREATE INDEX offers_outbox ON core.offers (from_tenant_id, created_at DESC, id DESC);
CREATE INDEX offers_by_delivery ON core.offers (delivery_id, created_at DESC);

CREATE TABLE core.grants (
    id                uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    delivery_id       uuid NOT NULL,
    offer_id          uuid NOT NULL UNIQUE,
    grantor_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    grantee_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    allowed_fields    text[] NOT NULL,
    expires_at        timestamptz NOT NULL,
    revoked_at        timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT grants_distinct_tenants CHECK (grantor_tenant_id <> grantee_tenant_id),
    CONSTRAINT grants_revoked_after_creation CHECK (revoked_at IS NULL OR revoked_at >= created_at),
    CONSTRAINT grants_allowed_fields_known CHECK (allowed_fields <@ ARRAY[
        'pickup_address', 'dropoff_address', 'window_start', 'window_end',
        'consignee_name', 'consignee_phone', 'declared_value_minor', 'currency'
    ]::text[]),
    CONSTRAINT grants_delivery_owner_fk FOREIGN KEY (delivery_id, grantor_tenant_id)
        REFERENCES core.deliveries (id, tenant_id),
    CONSTRAINT grants_offer_matches_offer
        FOREIGN KEY (offer_id, delivery_id, grantor_tenant_id, grantee_tenant_id)
        REFERENCES core.offers (id, delivery_id, from_tenant_id, to_tenant_id),
    CONSTRAINT grants_id_delivery_key UNIQUE (id, delivery_id),
    CONSTRAINT grants_id_delivery_parties_key
        UNIQUE (id, delivery_id, grantor_tenant_id, grantee_tenant_id)
);
CREATE INDEX grants_by_grantee ON core.grants (grantee_tenant_id, delivery_id);
CREATE INDEX grants_by_grantor ON core.grants (grantor_tenant_id, created_at DESC);
CREATE INDEX grants_by_delivery ON core.grants (delivery_id);

CREATE TABLE core.obligations (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    kind            text NOT NULL CHECK (kind IN ('SUBCONTRACT', 'CANCELLATION_FEE')),
    delivery_id     uuid NOT NULL,
    payer_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    payee_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    amount_minor    bigint NOT NULL CHECK (amount_minor > 0),
    currency        char(3) NOT NULL,
    term_days       integer NOT NULL CHECK (term_days >= 0),
    created_at      timestamptz NOT NULL DEFAULT now(),
    -- The subcontract obligation created with a grant is one-to-one with it.
    -- Cancellation fees arrive in M6 and need no grant link.
    grant_id        uuid UNIQUE,
    CONSTRAINT obligations_distinct_tenants CHECK (payer_tenant_id <> payee_tenant_id),
    CONSTRAINT obligations_currency_format CHECK (currency ~ '^[A-Z]{3}$'),
    CONSTRAINT obligations_delivery_payer_fk FOREIGN KEY (delivery_id, payer_tenant_id)
        REFERENCES core.deliveries (id, tenant_id),
    CONSTRAINT obligations_subcontract_has_grant CHECK (kind <> 'SUBCONTRACT' OR grant_id IS NOT NULL),
    CONSTRAINT obligations_grant_matches
        FOREIGN KEY (grant_id, delivery_id, payer_tenant_id, payee_tenant_id)
        REFERENCES core.grants (id, delivery_id, grantor_tenant_id, grantee_tenant_id)
);
CREATE INDEX obligations_by_payer ON core.obligations (payer_tenant_id, created_at DESC, id DESC);
CREATE INDEX obligations_by_payee ON core.obligations (payee_tenant_id, created_at DESC, id DESC);
CREATE INDEX obligations_by_delivery ON core.obligations (delivery_id, created_at DESC);

-- Append-only. No UPDATE, no DELETE; enforced by trigger (and RLS has no
-- update/delete policies at all). Status is replayed from this log in M5.
CREATE TABLE core.obligation_events (
    id              uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    obligation_id   uuid NOT NULL REFERENCES core.obligations(id),
    seq             integer NOT NULL CHECK (seq >= 1),
    event_type      text NOT NULL CHECK (event_type IN (
                        'BORN', 'DUE', 'CLAIMED', 'SETTLED',
                        'DISPUTED', 'RESOLVED_PAYABLE', 'RESOLVED_WAIVED', 'CANCELLED')),
    actor_tenant_id uuid REFERENCES core.tenants(id),
    actor_user_id   uuid REFERENCES core.users(id),
    at              timestamptz NOT NULL DEFAULT now(),
    payload         jsonb NOT NULL DEFAULT '{}'::jsonb,
    CONSTRAINT obligation_events_seq_unique UNIQUE (obligation_id, seq)
);
CREATE INDEX obligation_events_by_obligation ON core.obligation_events (obligation_id, seq);

CREATE FUNCTION core.prevent_obligation_event_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'core.obligation_events is append-only' USING ERRCODE = 'restrict_violation';
END
$$;
CREATE TRIGGER obligation_events_append_only
    BEFORE UPDATE OR DELETE ON core.obligation_events
    FOR EACH ROW EXECUTE FUNCTION core.prevent_obligation_event_mutation();

-- Offers fix price, term, parties and expiry at creation; only the decision
-- columns move. Grants fix scope and parties at issuance; only revoked_at
-- moves. These triggers are the database backstop behind the service rules
-- (FR-17, FR-20): delegation to a third tenant or scope widening is refused
-- even for a caller that can bypass application checks.
CREATE FUNCTION core.prevent_offer_immutable_columns() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.delivery_id IS DISTINCT FROM OLD.delivery_id
       OR NEW.from_tenant_id IS DISTINCT FROM OLD.from_tenant_id
       OR NEW.to_tenant_id IS DISTINCT FROM OLD.to_tenant_id
       OR NEW.price_minor IS DISTINCT FROM OLD.price_minor
       OR NEW.currency IS DISTINCT FROM OLD.currency
       OR NEW.term_days IS DISTINCT FROM OLD.term_days
       OR NEW.expires_at IS DISTINCT FROM OLD.expires_at
       OR NEW.created_by IS DISTINCT FROM OLD.created_by
       OR NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'core.offers immutable columns cannot be changed'
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER offers_immutable_columns
    BEFORE UPDATE ON core.offers
    FOR EACH ROW EXECUTE FUNCTION core.prevent_offer_immutable_columns();

CREATE FUNCTION core.prevent_grant_immutable_columns() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.delivery_id IS DISTINCT FROM OLD.delivery_id
       OR NEW.offer_id IS DISTINCT FROM OLD.offer_id
       OR NEW.grantor_tenant_id IS DISTINCT FROM OLD.grantor_tenant_id
       OR NEW.grantee_tenant_id IS DISTINCT FROM OLD.grantee_tenant_id
       OR NEW.allowed_fields IS DISTINCT FROM OLD.allowed_fields
       OR NEW.expires_at IS DISTINCT FROM OLD.expires_at
       OR NEW.created_at IS DISTINCT FROM OLD.created_at
       OR (OLD.revoked_at IS NOT NULL AND NEW.revoked_at IS DISTINCT FROM OLD.revoked_at) THEN
        RAISE EXCEPTION 'core.grants immutable columns cannot be changed'
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER grants_immutable_columns
    BEFORE UPDATE ON core.grants
    FOR EACH ROW EXECUTE FUNCTION core.prevent_grant_immutable_columns();

-- A subcontractor assignment points at the grant that authorized it, and the
-- composite FK requires that grant to belong to the same delivery.
ALTER TABLE core.assignments
    ADD CONSTRAINT assignments_grant_delivery_fk FOREIGN KEY (grant_id, delivery_id)
        REFERENCES core.grants (id, delivery_id);
CREATE INDEX assignments_by_grant ON core.assignments (grant_id)
    WHERE grant_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Row-level security
-- ---------------------------------------------------------------------------

-- Deliveries: owner policy from 0004 stays. The grantee sees a delivery while
-- a non-ended grant exists (including revoked grants while draining) or while
-- an open, unexpired offer addressed to them exists (so accept can lock the
-- delivery first, D-27). Terminal deliveries are hidden once the grant ends.
CREATE POLICY deliveries_grantee_select ON core.deliveries
    FOR SELECT
    USING (
        (
            deliveries.status NOT IN ('CANCELLED', 'DELIVERED', 'COMPLETED')
            AND EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.delivery_id = deliveries.id
                   AND g.grantor_tenant_id = deliveries.tenant_id
                   AND g.grantee_tenant_id = core.current_tenant_id()
                   AND g.expires_at > now()
            )
        )
        OR EXISTS (
            SELECT 1 FROM core.offers o
             WHERE o.delivery_id = deliveries.id
               AND o.from_tenant_id = deliveries.tenant_id
               AND o.to_tenant_id = core.current_tenant_id()
               AND o.status = 'OPEN'
               AND o.expires_at > now()
        )
    );

-- New work by a grantee is allowed only under an active (not revoked,
-- unexpired) grant, and cannot set a terminal status such as CANCELLED.
-- An open, unexpired offer also satisfies USING so accept can lock the
-- delivery first and re-check the offer under that lock (D-27); WITH CHECK
-- still requires an active grant, so the offer alone cannot mutate rows.
CREATE POLICY deliveries_grantee_update ON core.deliveries
    FOR UPDATE
    USING (
        deliveries.status NOT IN ('CANCELLED', 'DELIVERED', 'COMPLETED')
        AND (
            EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.delivery_id = deliveries.id
                   AND g.grantor_tenant_id = deliveries.tenant_id
                   AND g.grantee_tenant_id = core.current_tenant_id()
                   AND g.revoked_at IS NULL
                   AND g.expires_at > now()
            )
            OR EXISTS (
                SELECT 1 FROM core.offers o
                 WHERE o.delivery_id = deliveries.id
                   AND o.from_tenant_id = deliveries.tenant_id
                   AND o.to_tenant_id = core.current_tenant_id()
                   AND o.status = 'OPEN'
                   AND o.expires_at > now()
            )
        )
    )
    WITH CHECK (
        deliveries.status IN ('OPEN', 'ASSIGNED', 'DELIVERED')
        AND EXISTS (
            SELECT 1 FROM core.grants g
             WHERE g.delivery_id = deliveries.id
               AND g.grantor_tenant_id = deliveries.tenant_id
               AND g.grantee_tenant_id = core.current_tenant_id()
               AND g.revoked_at IS NULL
               AND g.expires_at > now()
        )
    );

-- Assignments: replaced with explicit select/insert/update policies. The
-- delivery owner reads the full history, including a subcontractor's rows
-- whose tenant_id is the vehicle owner's tenant. Only the delivery owner may
-- release/update a row. The grantee may insert its vehicle only under a grant
-- for that exact delivery.
DROP POLICY assignments_isolation ON core.assignments;

CREATE POLICY assignments_select ON core.assignments
    FOR SELECT
    USING (
        tenant_id = core.current_tenant_id()
        OR EXISTS (
            SELECT 1 FROM core.deliveries d
             WHERE d.id = assignments.delivery_id
               AND d.tenant_id = core.current_tenant_id()
        )
    );

CREATE POLICY assignments_insert ON core.assignments
    FOR INSERT
    WITH CHECK (
        tenant_id = core.current_tenant_id()
        AND (
            (
                grant_id IS NULL
                AND EXISTS (
                    SELECT 1 FROM core.deliveries d
                     WHERE d.id = assignments.delivery_id
                       AND d.tenant_id = core.current_tenant_id()
                )
            )
            OR (
                grant_id IS NOT NULL
                AND EXISTS (
                    SELECT 1 FROM core.grants g
                     WHERE g.id = assignments.grant_id
                       AND g.delivery_id = assignments.delivery_id
                       AND g.grantee_tenant_id = core.current_tenant_id()
                       AND g.revoked_at IS NULL
                       AND g.expires_at > now()
                )
            )
        )
    );

CREATE POLICY assignments_owner_update ON core.assignments
    FOR UPDATE
    USING (
        EXISTS (
            SELECT 1 FROM core.deliveries d
             WHERE d.id = assignments.delivery_id
               AND d.tenant_id = core.current_tenant_id()
        )
    )
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM core.deliveries d
             WHERE d.id = assignments.delivery_id
               AND d.tenant_id = core.current_tenant_id()
        )
    );

-- Offers: both parties see them; only the sender creates; both may update
-- (sender withdraws, recipient accepts/declines).
ALTER TABLE core.offers ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.offers FORCE ROW LEVEL SECURITY;
CREATE POLICY offers_select ON core.offers
    FOR SELECT
    USING (
        from_tenant_id = core.current_tenant_id()
        OR to_tenant_id = core.current_tenant_id()
    );
CREATE POLICY offers_insert ON core.offers
    FOR INSERT
    WITH CHECK (from_tenant_id = core.current_tenant_id());
CREATE POLICY offers_update ON core.offers
    FOR UPDATE
    USING (
        from_tenant_id = core.current_tenant_id()
        OR to_tenant_id = core.current_tenant_id()
    )
    WITH CHECK (
        from_tenant_id = core.current_tenant_id()
        OR to_tenant_id = core.current_tenant_id()
    );

-- Grants: both parties read; the grantee creates one by accepting; either
-- party's tenant context may mark revoked_at (A revokes; platform suspension
-- runs in the suspended tenant's context and may be either side).
ALTER TABLE core.grants ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.grants FORCE ROW LEVEL SECURITY;
CREATE POLICY grants_select ON core.grants
    FOR SELECT
    USING (
        grantor_tenant_id = core.current_tenant_id()
        OR grantee_tenant_id = core.current_tenant_id()
    );
CREATE POLICY grants_insert ON core.grants
    FOR INSERT
    WITH CHECK (
        grantee_tenant_id = core.current_tenant_id()
        AND revoked_at IS NULL
        AND EXISTS (
            SELECT 1 FROM core.offers o
             WHERE o.id = grants.offer_id
               AND o.delivery_id = grants.delivery_id
               AND o.from_tenant_id = grants.grantor_tenant_id
               AND o.to_tenant_id = core.current_tenant_id()
               AND o.status = 'ACCEPTED'
        )
    );
CREATE POLICY grants_update ON core.grants
    FOR UPDATE
    USING (
        grantor_tenant_id = core.current_tenant_id()
        OR grantee_tenant_id = core.current_tenant_id()
    )
    WITH CHECK (
        grantor_tenant_id = core.current_tenant_id()
        OR grantee_tenant_id = core.current_tenant_id()
    );

-- Obligations: both parties read; acceptance inserts the subcontract
-- obligation (payer A, payee B) from B's context. Amounts and terms are
-- immutable: no update policy exists.
ALTER TABLE core.obligations ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.obligations FORCE ROW LEVEL SECURITY;
CREATE POLICY obligations_select ON core.obligations
    FOR SELECT
    USING (
        payer_tenant_id = core.current_tenant_id()
        OR payee_tenant_id = core.current_tenant_id()
    );
CREATE POLICY obligations_insert ON core.obligations
    FOR INSERT
    WITH CHECK (
        (
            payer_tenant_id = core.current_tenant_id()
            OR payee_tenant_id = core.current_tenant_id()
        )
        AND (
            kind <> 'SUBCONTRACT'
            OR EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.id = obligations.grant_id
                   AND g.delivery_id = obligations.delivery_id
                   AND g.grantor_tenant_id = obligations.payer_tenant_id
                   AND g.grantee_tenant_id = obligations.payee_tenant_id
            )
        )
    );

-- Obligation events inherit visibility from the obligation. No update or
-- delete policies exist, and the trigger refuses them even for a superuser.
ALTER TABLE core.obligation_events ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.obligation_events FORCE ROW LEVEL SECURITY;
CREATE POLICY obligation_events_select ON core.obligation_events
    FOR SELECT
    USING (
        EXISTS (
            SELECT 1 FROM core.obligations o
             WHERE o.id = obligation_events.obligation_id
               AND (
                   o.payer_tenant_id = core.current_tenant_id()
                   OR o.payee_tenant_id = core.current_tenant_id()
               )
        )
    );
CREATE POLICY obligation_events_insert ON core.obligation_events
    FOR INSERT
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM core.obligations o
             WHERE o.id = obligation_events.obligation_id
               AND (
                   o.payer_tenant_id = core.current_tenant_id()
                   OR o.payee_tenant_id = core.current_tenant_id()
               )
        )
    );

-- Audit: cross-tenant transitions are written into the delivery owner's
-- timeline (so A sees offer.* / grant.*), with the acting user kept as actor.
-- The insert policy allows that only for a delivery/organisation pair that
-- actually has an offer or grant linking the caller's tenant to the owner.
CREATE POLICY audit_cross_tenant_insert ON core.audit_events
    FOR INSERT
    WITH CHECK (
        audit_events.subject_type = 'delivery'
        AND (
            EXISTS (
                SELECT 1 FROM core.offers o
                 WHERE o.delivery_id = audit_events.subject_id
                   AND o.from_tenant_id = audit_events.tenant_id
                   AND o.to_tenant_id = core.current_tenant_id()
            )
            OR EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.delivery_id = audit_events.subject_id
                   AND g.grantor_tenant_id = audit_events.tenant_id
                   AND g.grantee_tenant_id = core.current_tenant_id()
            )
        )
    );
