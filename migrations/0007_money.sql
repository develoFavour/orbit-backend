-- 0007_money: proof-of-delivery obligation transitions, payment claims and
-- the derived obligation status view (Phase 2 milestone M5;
-- docs/design/phase2-core-design.md §4.6, §5.5, §6.4, §7.4).
--
-- The obligation log stays append-only and status is never stored. The view
-- replays the latest event and derives due_at / overdue at read time, so a
-- clock tick cannot leave a stale row behind (D-09, D-30, FR-37, FR-38).
--
-- security_invoker keeps the view subject to the base tables' RLS policies:
-- a view owned by the migration role would otherwise bypass the tenant wall.

CREATE TABLE core.payment_claims (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    obligation_id uuid NOT NULL REFERENCES core.obligations(id),
    amount_minor  bigint NOT NULL CHECK (amount_minor > 0),
    reference     text NOT NULL,
    claimed_by    uuid NOT NULL REFERENCES core.users(id),
    claimed_at    timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT payment_claims_reference_not_blank CHECK (btrim(reference) <> ''),
    CONSTRAINT payment_claims_reference_length CHECK (char_length(reference) <= 255)
);
CREATE INDEX payment_claims_by_obligation
    ON core.payment_claims (obligation_id, claimed_at, id);

-- Claims are evidence, not mutable state: append-only like the event log.
CREATE FUNCTION core.prevent_payment_claim_mutation() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'core.payment_claims is append-only' USING ERRCODE = 'restrict_violation';
END
$$;
CREATE TRIGGER payment_claims_append_only
    BEFORE UPDATE OR DELETE ON core.payment_claims
    FOR EACH ROW EXECUTE FUNCTION core.prevent_payment_claim_mutation();

-- D-28 / D-30: a cancellation fee is born DUE and is due immediately (term 0).
ALTER TABLE core.obligations
    ADD CONSTRAINT obligations_cancellation_fee_term_zero
    CHECK (kind <> 'CANCELLATION_FEE' OR term_days = 0);

-- A terminal delivery is hidden from the subcontractor by the deliveries RLS
-- policy, but the subcontractor still has to read their own obligation after
-- POD. This narrow security-definer helper returns only the delivery trigger
-- timestamp, and only when the caller is already a party to the obligation.
CREATE FUNCTION core.obligation_trigger_at(p_obligation_id uuid) RETURNS timestamptz
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = core, pg_temp AS $$
    SELECT CASE o.kind
               WHEN 'SUBCONTRACT' THEN d.pod_at
               WHEN 'CANCELLATION_FEE' THEN d.cancelled_at
           END
      FROM core.obligations o
      JOIN core.deliveries d ON d.id = o.delivery_id
     WHERE o.id = p_obligation_id
       AND (
           o.payer_tenant_id = core.current_tenant_id()
           OR o.payee_tenant_id = core.current_tenant_id()
       )
$$;

-- A grantee keeps visibility of a non-terminal delivery with an open
-- assignment even after the grant passes expires_at, so a POD completed
-- before expiry can still be recorded (D-11). Security definer avoids RLS
-- recursion between the deliveries and assignments policies; it only answers
-- for the current tenant.
CREATE FUNCTION core.grantee_open_assignment(p_delivery_id uuid) RETURNS boolean
LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = core, pg_temp AS $$
    SELECT EXISTS (
        SELECT 1
          FROM core.assignments a
          JOIN core.deliveries d ON d.id = a.delivery_id
          JOIN core.grants g ON g.id = a.grant_id
         WHERE a.delivery_id = p_delivery_id
           AND a.tenant_id = core.current_tenant_id()
           AND a.released_at IS NULL
           AND g.delivery_id = a.delivery_id
           AND g.grantor_tenant_id = d.tenant_id
           AND g.grantee_tenant_id = core.current_tenant_id()
    )
$$;

CREATE VIEW core.obligation_current
WITH (security_invoker = true) AS
SELECT
    o.id,
    o.kind,
    o.delivery_id,
    o.grant_id,
    o.payer_tenant_id,
    o.payee_tenant_id,
    o.amount_minor,
    o.currency::text AS currency,
    o.term_days,
    o.created_at,
    CASE e.event_type
        WHEN 'BORN' THEN 'EXPECTED'
        WHEN 'CLAIMED' THEN 'PAYMENT_CLAIMED'
        ELSE e.event_type
    END AS status,
    e.at AS status_at,
    dd.due_at,
    (e.event_type = 'DUE' AND dd.due_at IS NOT NULL AND now() > dd.due_at) AS overdue
FROM core.obligations o
JOIN LATERAL (
    SELECT event_type, at
      FROM core.obligation_events
     WHERE obligation_id = o.id
     ORDER BY seq DESC
     LIMIT 1
) e ON true
CROSS JOIN LATERAL (
    SELECT CASE
               WHEN o.kind = 'SUBCONTRACT' THEN
                   core.obligation_trigger_at(o.id) + make_interval(days => o.term_days)
               WHEN o.kind = 'CANCELLATION_FEE' THEN
                   core.obligation_trigger_at(o.id)
           END AS due_at
) dd;

-- ---------------------------------------------------------------------------
-- Row-level security
-- ---------------------------------------------------------------------------

-- Payment claims: both parties read; the payer records one and the database
-- repeats the full-amount rule (D-31) as a second wall. No update/delete
-- policies exist and the trigger above refuses both even for a superuser.
ALTER TABLE core.payment_claims ENABLE ROW LEVEL SECURITY;
ALTER TABLE core.payment_claims FORCE ROW LEVEL SECURITY;
CREATE POLICY payment_claims_select ON core.payment_claims
    FOR SELECT
    USING (
        EXISTS (
            SELECT 1 FROM core.obligations o
             WHERE o.id = payment_claims.obligation_id
               AND (
                   o.payer_tenant_id = core.current_tenant_id()
                   OR o.payee_tenant_id = core.current_tenant_id()
               )
        )
    );
CREATE POLICY payment_claims_insert ON core.payment_claims
    FOR INSERT
    WITH CHECK (
        EXISTS (
            SELECT 1 FROM core.obligations o
             WHERE o.id = payment_claims.obligation_id
               AND o.payer_tenant_id = core.current_tenant_id()
               AND payment_claims.amount_minor = o.amount_minor
        )
        AND EXISTS (
            SELECT 1 FROM core.users u
             WHERE u.id = payment_claims.claimed_by
               AND u.tenant_id = core.current_tenant_id()
        )
    );

-- Deliveries: a grantee sees a non-terminal delivery while a grant is
-- unexpired (revoked grants drain), while an open unexpired offer exists for
-- accept, or while the grantee has an open assignment on it. The open
-- assignment branch also covers an expired grant (D-11) and the transient
-- DELIVERED row inside the POD transaction before the assignment closes;
-- PostgreSQL re-checks the new row against this SELECT policy during UPDATE.
-- Once POD closes the assignment, a terminal delivery is hidden from the
-- grantee.
DROP POLICY deliveries_grantee_select ON core.deliveries;
CREATE POLICY deliveries_grantee_select ON core.deliveries
    FOR SELECT
    USING (
        core.grantee_open_assignment(deliveries.id)
        OR (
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

-- Deliveries: POD is allowed after the grant was revoked or expired (D-11),
-- judged by pod_at against coalesce(revoked_at, expires_at). Other grantee
-- writes still require an active (unrevoked, unexpired) grant and can never
-- set a terminal status other than DELIVERED.
DROP POLICY deliveries_grantee_update ON core.deliveries;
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
                   AND g.expires_at > now()
            )
            OR core.grantee_open_assignment(deliveries.id)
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
        (
            deliveries.status IN ('OPEN', 'ASSIGNED')
            AND EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.delivery_id = deliveries.id
                   AND g.grantor_tenant_id = deliveries.tenant_id
                   AND g.grantee_tenant_id = core.current_tenant_id()
                   AND g.revoked_at IS NULL
                   AND g.expires_at > now()
            )
        )
        OR (
            deliveries.status = 'DELIVERED'
            AND deliveries.pod_at IS NOT NULL
            AND core.grantee_open_assignment(deliveries.id)
            AND EXISTS (
                SELECT 1 FROM core.grants g
                 WHERE g.delivery_id = deliveries.id
                   AND g.grantor_tenant_id = deliveries.tenant_id
                   AND g.grantee_tenant_id = core.current_tenant_id()
                   AND deliveries.pod_at <= coalesce(g.revoked_at, g.expires_at)
            )
        )
    );

-- Assignments: history rows only ever move released_at, once. This keeps the
-- grantee release policy below from being used to rewrite a row's history.
CREATE FUNCTION core.prevent_assignment_immutable_columns() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
       OR NEW.tenant_id IS DISTINCT FROM OLD.tenant_id
       OR NEW.delivery_id IS DISTINCT FROM OLD.delivery_id
       OR NEW.vehicle_id IS DISTINCT FROM OLD.vehicle_id
       OR NEW.grant_id IS DISTINCT FROM OLD.grant_id
       OR NEW.assigned_by IS DISTINCT FROM OLD.assigned_by
       OR NEW.assigned_at IS DISTINCT FROM OLD.assigned_at
       OR (OLD.released_at IS NOT NULL AND NEW.released_at IS DISTINCT FROM OLD.released_at) THEN
        RAISE EXCEPTION 'core.assignments immutable columns cannot be changed'
            USING ERRCODE = 'restrict_violation';
    END IF;
    RETURN NEW;
END
$$;
CREATE TRIGGER assignments_immutable_columns
    BEFORE UPDATE ON core.assignments
    FOR EACH ROW EXECUTE FUNCTION core.prevent_assignment_immutable_columns();

-- Assignments: POD closes the open assignment so the vehicle is free again.
-- A grantee owns its row (tenant_id) and may release it; the WITH CHECK only
-- permits a populated released_at, not reopening or re-pointing the row.
CREATE POLICY assignments_grantee_release ON core.assignments
    FOR UPDATE
    USING (
        tenant_id = core.current_tenant_id()
        AND grant_id IS NOT NULL
        AND EXISTS (
            SELECT 1 FROM core.grants g
             WHERE g.id = assignments.grant_id
               AND g.delivery_id = assignments.delivery_id
               AND g.grantee_tenant_id = core.current_tenant_id()
        )
    )
    WITH CHECK (
        tenant_id = core.current_tenant_id()
        AND released_at IS NOT NULL
    );
