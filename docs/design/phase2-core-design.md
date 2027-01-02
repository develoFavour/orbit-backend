# Phase 2 — Core domain and REST contract (design draft)

- **Status:** Draft for review — no code until you confirm the open questions in §12
- **Date:** 2026-12-17
- **Owner:** Favour Opia
- **Scope:** Phase 2 only (D-34): tenants, users, fleet, deliveries, offers, grants, obligations,
  disputes, audit — synchronous REST through the API edge, one PostgreSQL, no broker, no cache.
- **Related:** requirements.md (D-01–D-35, UC-01–UC-19, FR-01–FR-42, BR-01–BR-14), ADR-0001,
  ADR-0002, ADR-0003.

This document answers one question: **what exactly do we build in Phase 2, and in what order?**
It is deliberately a map, not an implementation. Every row should be traceable to a use case, a
requirement or a decision. If a row cannot be traced, it is either missing a decision or it does
not belong in Phase 2.

---

## 1. What Phase 2 is, in plain words

Phase 2 makes ORBIT do the **bookkeeping of a logistics business**: a company signs up, registers
trucks and drivers, creates a delivery, hands it to another company under a limited permission,
that company delivers it and proves it, and the two companies then record what is owed and whether
it was paid — with a paper trail nobody can quietly rewrite.

Two things Phase 2 deliberately does **not** do:

- It does not carry live vehicle positions. That is the telemetry firehose, and it arrives in
  Phase 5 (D-34). Phase 2 stores no position data at all.
- It does not move money. ORBIT records a claim and a confirmation; it never holds, routes or
  settles funds (D-05).

The interesting part of Phase 2 is not CRUD. It is four rules that must hold under concurrency,
and each one is a design decision with a specific mechanism:

| Rule | Why it is hard | Mechanism (see §7) |
|---|---|---|
| One vehicle, one active delivery | Two dispatchers can double-click at the same instant | Unique partial index, not read-then-write |
| Offer acceptance and cancellation cannot both win | They are decided against the same delivery, from different tenants | Row lock on the delivery inside one transaction |
| Accepting a subcontract writes a permission **and** a debt together | Half of it is worse than none of it | One PostgreSQL transaction |
| A proof of delivery still counts if the permission was revoked seconds later | Two services, two clocks, either order | Judge by *when the work finished*, not by processing time (D-11) |

---

## 2. Phase 2 boundary

### In scope

| Area | What ships | Traced to |
|---|---|---|
| Identity and tenancy | Self-service signup + email verification, progressive onboarding profile, users, roles, login, tenant context on every request, assisted back-office onboarding | UC-01, UC-02, UC-20, FR-01–FR-05, FR-43–FR-47, BR-01–BR-03, BR-15–BR-18 |
| Fleet | Vehicles, drivers, device credentials (issued here, used in Phase 5) | UC-03, FR-05–FR-09 |
| Deliveries | Create, list, read, timeline, cancel, explicit acceptance | UC-04, UC-17, UC-19, FR-10–FR-16, FR-42 |
| Collaboration | Offers, grants, revocation, cross-tenant projection | UC-05, UC-06, UC-16, FR-17–FR-21, D-18, D-19 |
| Dispatch | Exclusive assignment, reassignment with history | UC-07, FR-22, FR-23, FR-16 |
| Fulfilment | Proof of delivery, delivery status transitions | UC-11, FR-11, FR-32, D-07, D-11 |
| Money (bookkeeping) | Obligations as append-only logs, claims, payee confirmation, derived overdue | UC-12, UC-13, FR-31–FR-38, D-06, D-28–D-31 |
| Disputes | Raise, bilateral consent, resolution, derived windows | UC-14, UC-15, FR-35, FR-36, D-08, D-14, D-16 |
| Audit | Every state change with actor, time, correlation ID | FR-14, FR-21, FR-41, NFR-10 |

### Out of scope (and why)

| Not in Phase 2 | Reason |
|---|---|
| Live positions, SSE fleet view (UC-08–UC-10, FR-26–FR-30) | Phase 5. Needs the broker and the projector (D-34) |
| Notifications, worker, RabbitMQ, outbox relay | Phase 3 (D-33, D-34) |
| Redis and shared rate limiting, read cache | Phase 4 (D-34). Postgres is enough at 200 rps. Public onboarding routes have a small in-process fixed-window limiter per client IP; behind several instances each instance counts separately, so this is defense in depth, not a global quota and not an authorization control |
| Metrics/tracing exporters (FR-40) | Phase 6. Phase 2 keeps structured logs + correlation IDs (FR-41) |
| File uploads for dispute evidence | No object storage in v1 (§8 limitations) |
| Password reset by email, MFA | Still out of scope for v1. Brevo mail is wired only for signup verification; accepted limitation for the demo |

---

## 3. The domain in plain words

Each term below is used with exactly this meaning for the rest of the project. Where a term already
has a decision ID, the ID is given so the doc and the requirements cannot drift apart.

**Tenant** — one logistics company. It is the isolation boundary: every business row belongs to
exactly one tenant, and no query crosses that line except through a grant (D-02, BR-01, BR-02).
A tenant created by self-service signup starts as `pending_verification`; it cannot sign in or use
any tenant route until its first admin verifies the signup email. A tenant created through the
platform-admin assisted path starts `active`.

**Verification token** — a random one-time string sent only in the signup email. Only its SHA-256
hash is stored, in `core.email_verifications`. It expires after 24 h, is consumed by one successful
verification, and is superseded when a newer token is issued (BR-16).

**Onboarding profile** — the company and admin details collected progressively after verification
(admin full name, company type, business phone, operating city and state, timezone, optional legal
name and fleet size band). It is not part of the signup form.

**Getting-started checklist** — four suggested first steps (vehicle, driver, team member, delivery).
Nothing is stored: each `done` flag is derived live from the tenant's rows (BR-18).

**User** — a human login inside a tenant, with one role: `tenant_admin`, `dispatcher`, `read_only`
(FR-03). Users never exist outside a tenant.

**Platform administrator** — a human outside every tenant. Can onboard and suspend tenants and read
audit events, and nothing else: never delivery, vehicle, driver or amount data (FR-04).

**Vehicle** — a truck or van. Plate is unique per tenant. It has an *operator-set* state
(`available`, `offline`, `maintenance`) and a *derived* state (`assigned`) that comes from whether an
assignment is open. We never store "assigned" as a second fact.

**Driver** — a person who drives, optionally attached to one vehicle (FR-07).

**Device credential** — a secret bound to exactly one vehicle, used by the telemetry ingest service
in Phase 5. It can publish positions and read nothing else (FR-05). Phase 2 issues and revokes it;
Phase 2 does not accept positions yet.

**Delivery** — the work: pickup, dropoff, time window, consignee contact, declared value. It is
owned by exactly one tenant (the *originator*, called A below). Its status is one of `OPEN`,
`ASSIGNED`, `DELIVERED`, `CANCELLED`, or an explicit `COMPLETED` (D-25). "Completed by silence"
after 72 hours is *derived*, not stored (D-26).

**Offer** — a proposal from A to one other tenant B: "carry this delivery for this fixed price,
until this expiry". It is its own entity, not a delivery status (D-24). Accepting it creates a grant
and an obligation; it does **not** assign a vehicle.

**Grant** — the permission that lets B act on A's delivery. It is scoped to one delivery, carries an
explicit field allow-list, and ends at the delivery's terminal state or its expiry (D-18, BR-13).

**Assignment** — the fact that one vehicle is carrying one delivery right now. Open assignments are
exclusive per vehicle; closed ones are history (FR-16, FR-22, FR-23).

**Proof of delivery (POD)** — the subcontractor's statement that the work finished, with the time it
finished. It is the only progress event v1 requires, and it is what makes the debt `DUE` (D-07).

**Obligation** — a first-class record that one tenant owes another a fixed amount under a fixed term.
Its status is not a stored field: it is *replayed* from an append-only event log (D-06, FR-37).
Two kinds exist in v1: `SUBCONTRACT` and `CANCELLATION_FEE`.

**Payment claim** — the payer's statement "I have paid this, here is the reference". It must equal the
full amount; a short claim is rejected, not stored (D-31).

**Dispute** — a formal objection, either about the delivery (`delivery` class, A only, 72 h window) or
about payment (`payment` class, B only, never expires) (D-16). It closes only when both parties agree
(D-08).

**Audit event** — an append-only row saying who changed what, when, and under which request. It is
also the delivery timeline (FR-14), so we do not keep two histories of the same facts.

---

## 4. Use case → endpoint map

Conventions used below:

- All routes are under `/v1` and are reached through the **API edge**; the edge forwards to Core.
  The edge never touches PostgreSQL (ADR-0001, D-23).
- `A` = originator tenant, `B` = subcontractor tenant. The caller's tenant comes from the token, never
  from the URL or body.
- Every mutating call accepts an optional `Idempotency-Key` header (§8.4).
- Conflicts are `409` with a machine code (`VEHICLE_ALREADY_ASSIGNED`, `OFFER_NOT_OPEN`, …), never a
  generic error string.

### 4.1 Authentication and identity

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| POST | `/v1/auth/login` | anyone with a tenant account | tenant slug + email + password → bearer token | FR-02 |
| POST | `/v1/auth/activate` | anyone holding an activation secret | set the first tenant admin's password, activate, return bearer token (assisted onboarding) | UC-20, FR-02 |
| POST | `/v1/auth/logout` | any user | revoke the presented token | UC-18 support |
| GET | `/v1/me` | any user | caller's tenant, user id, role | FR-02, FR-03 |
| POST | `/v1/onboarding/signup` | public (rate limited per IP) | minimal signup: work email, password, company name, country, optional slug, terms acceptance → pending tenant + invited admin + verification email (`201`) | UC-01, FR-43 |
| POST | `/v1/onboarding/verify-email` | public (rate limited per IP) | consume the emailed token in the JSON body → activate tenant + admin (`200`) | UC-01, FR-44 |
| POST | `/v1/onboarding/resend-verification` | public (rate limited per IP) | reissue a verification email; always `202` for a valid request, never reveals whether the workspace exists | FR-45 |
| GET | `/v1/onboarding` | signed-in tenant user | onboarding profile, `profile_complete`, and the derived checklist | FR-47 |
| PATCH | `/v1/onboarding/profile` | tenant admin | progressive profile update; optional `Idempotency-Key` | FR-47 |

**Self-service onboarding (migration `0006_self_service_onboarding.sql`).** Public signup validates
email, password strength, company name, country (v1 accepts `NG`, currency fixed to `NGN`), optional
slug and required terms acceptance. A generated slug comes from the company name with numeric
suffixes on collision; the unique index on `lower(slug)` decides concurrent races and the loser
retries the next candidate. The tenant is `pending_verification`, the first admin is `invited` with
the password already hashed and `email_verified_at` null, and the token is stored only as SHA-256.
`Signup` returns the tenant metadata and a neutral message, never the token: the token exists only
in the email. Terms acceptance time and version are stored on the tenant. If the mail provider
fails during signup the transaction rolls back so the slug and email are not left stuck; the caller
gets `502 EMAIL_SEND_FAILED`.

`POST /v1/onboarding/verify-email` takes `{"token":"..."}` in the body (not a GET query link, so the
token is not written to access logs or browser history). It hashes the token, finds the pending
tenant, user and token row, and locks in the order tenant → user → token; the same order is used by
resend and cleanup, so a sweep cannot delete a workspace while it is being verified. A suspended
pending tenant returns `403 TENANT_SUSPENDED` without consuming the token. A valid token marks both
tenant and admin active, sets `verified_at` and `email_verified_at`, marks the token consumed, writes
`tenant.activated` and `user.email_verified` audit rows, and does **not** open a session: the client
signs in through the normal login route. Expired, consumed, superseded, malformed or already-active
tokens all return the same `400 INVALID_VERIFICATION`.

Resend enforces a 60 s per-user cooldown and a cap of 5 verification emails per user per 24 h
(including the signup email). Each resend supersedes the previous active token and inserts a new
one; only one active token per user is allowed by a partial unique index. Every valid resend request
returns `202` with a generic message whether or not the workspace exists, is still pending, or the
cap/cooldown suppressed sending. Invalid input still returns `400`. If delivery fails, the new token
is removed and the previous one restored, and the response stays `202` so failures cannot be used to
enumerate accounts. Signup and resend audit rows for a pending tenant are written with
`tenant_id` null (platform-level) because the tenant may later be deleted by cleanup and an audit
row must not block that deletion or vanish with it.

Unverified workspaces untouched for 7 days are removed by an hourly cleanup sweep (also run at
startup) which deletes the tenant's users, then the pending tenant, writes `tenant.signup_expired`
platform audit rows, and thereby releases the slug for reuse. Tokens and verification rows cascade
with the user/tenant. `password` reset and email change are out of scope; the existing assisted
onboarding path (`POST /v1/platform/tenants`, `POST /v1/auth/activate`) remains for back-office use.

After activation, `GET /v1/onboarding` returns the profile and four derived checklist items:
`add_vehicle`, `add_driver`, `invite_team_member`, `create_delivery`, each with label, done flag and
the existing method/path to run. `PATCH /v1/onboarding/profile` is tenant-admin only, partial
(omitted fields stay unchanged; empty `legal_name` or `fleet_size_band` clears them), records
`tenant.profile_updated` audit with before/after values, and replays through `Idempotency-Key`.
Required for `profile_complete`: admin `full_name`, `company_type` (`fleet_operator`,
`freight_forwarder`, `shipper`, `other`), `business_phone`, `city`, `state`, non-empty `timezone`
(prefilled `Africa/Lagos`, validated as an IANA zone). Optional: `legal_name`, `fleet_size_band`
(`1-5`, `6-20`, `21-100`, `100+`). Validation failures use `400` with explicit codes such as
`INVALID_FULL_NAME`, `INVALID_COMPANY_TYPE`, `INVALID_PHONE`, `INVALID_CITY`, `INVALID_STATE`,
`INVALID_TIMEZONE`, `INVALID_FLEET_SIZE_BAND`, `INVALID_LEGAL_NAME`; the public routes also return
`429 RATE_LIMITED` with `Retry-After` when the per-IP limiter trips.

### 4.2 Platform administration

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| POST | `/v1/platform/auth/login` | platform admin | email + password → bearer token (separate from tenant login) | FR-02, FR-04 |
| POST | `/v1/platform/tenants` | platform admin | assisted/back-office onboarding: create tenant + first `tenant_admin`; returns a one-time activation secret | UC-20 |
| GET | `/v1/platform/tenants` | platform admin | list tenants with status and metadata only | FR-04 |
| POST | `/v1/platform/tenants/{tenantID}/suspend` | platform admin | suspend: revoke all sessions, grants and credentials immediately | UC-18 |
| GET | `/v1/platform/audit-events` | platform admin | platform-level audit (no business data) | FR-04, NFR-10 |

### 4.3 Tenant administration and fleet

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| POST | `/v1/users` | tenant admin | create user with one role | UC-02 |
| GET | `/v1/users` | tenant admin | list users in tenant | FR-03 |
| PATCH | `/v1/users/{userID}` | tenant admin | change role or deactivate | UC-02 |
| POST | `/v1/vehicles` | tenant admin | register vehicle (plate unique per tenant) | UC-03, FR-06 |
| GET | `/v1/vehicles` | any tenant user | list with operator + derived state | FR-09 |
| GET | `/v1/vehicles/{vehicleID}` | any tenant user | read one | FR-09 |
| PATCH | `/v1/vehicles/{vehicleID}` | tenant admin | set `available` / `offline` / `maintenance` | FR-08 |
| POST | `/v1/vehicles/{vehicleID}/device-credential` | tenant admin | issue secret, returned **once** | FR-05 |
| DELETE | `/v1/vehicles/{vehicleID}/device-credential` | tenant admin | revoke secret | FR-05 |
| POST | `/v1/drivers` | tenant admin | register driver, optionally attach to a vehicle | FR-07 |
| GET | `/v1/drivers` | any tenant user | list drivers | FR-09 |

**Implemented in migration `0003_fleet.sql` (M2):** vehicles, drivers and device credentials with
RLS policies (no platform-admin bypass, per FR-04). `vehicle.assigned` is derived in the read model,
never stored. Since M3 it is computed from an open row in `core.assignments`, so an assigned vehicle
reports `effective_status = "assigned"` until that row is released. Device credentials are hashed at
rest and one active credential per vehicle is enforced by a partial unique index; suspension revokes
active credentials in the same transaction as sessions.

### 4.4 Deliveries

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| POST | `/v1/deliveries` | dispatcher (A) | create; status `OPEN` | UC-04, FR-10 |
| GET | `/v1/deliveries` | tenant user | filter by status, window, cursor | FR-15 |
| GET | `/v1/deliveries/{deliveryID}` | tenant user | full record incl. derived facts | FR-11 |
| GET | `/v1/deliveries/{deliveryID}/timeline` | tenant user | audit rows for this delivery | FR-14 |
| POST | `/v1/deliveries/{deliveryID}/assignments` | dispatcher | assign a vehicle exclusively | UC-07, FR-22, FR-23 |
| DELETE | `/v1/deliveries/{deliveryID}/assignments/{assignmentID}` | dispatcher | release / reassign, history preserved | FR-16 |
| POST | `/v1/deliveries/{deliveryID}/cancel` | dispatcher (A) | cancel, withdraw offers, cancel obligation, maybe fee | UC-17, FR-12, D-27, D-28 |
| POST | `/v1/deliveries/{deliveryID}/accept` | dispatcher (A) | accept early → `COMPLETED`, final | UC-19, FR-42 |
| POST | `/v1/deliveries/{deliveryID}/pod` | dispatcher (B) | proof of delivery; obligation → `DUE` | UC-11, D-07, D-11 |

**Implemented in migration `0004_deliveries.sql` (M3):** delivery create/list/read/timeline and
exclusive assign/release. `core.assignments` is history, not a column on the delivery: release sets
`released_at`, and reassignment releases the old row and inserts the new one in one transaction. Two
partial unique indexes make PostgreSQL the arbiter, so a unique violation maps to
`409 VEHICLE_ALREADY_ASSIGNED` (or `409 DELIVERY_ALREADY_ASSIGNED`). Cancel, accept and POD remain
later slices; assignment refuses deliveries that are already `CANCELLED`, `DELIVERED` or `COMPLETED`.
`GET /v1/deliveries` accepts `status`, `window_from`, `window_to` (a delivery matches when its window
overlaps the requested range), `limit` (1-100) and an opaque `cursor`; the response is
`{ "deliveries": [...], "next_cursor": "..." }`.

### 4.5 Offers, grants, cross-tenant access

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| POST | `/v1/deliveries/{deliveryID}/offers` | dispatcher (A) | offer at fixed price with expiry | UC-05, FR-24 |
| GET | `/v1/offers?box=inbox\|outbox` | dispatcher | offers received / sent | FR-24 |
| POST | `/v1/offers/{offerID}/accept` | dispatcher (B) | grant + obligation in one transaction; idempotent | UC-06, FR-25, D-24 |
| POST | `/v1/offers/{offerID}/decline` | dispatcher (B) | decline; offer terminal | FR-25 |
| POST | `/v1/offers/{offerID}/withdraw` | dispatcher (A) | withdraw while open | FR-24, D-27 |
| GET | `/v1/grants/{grantID}` | A or B | grant metadata and allow-list | FR-17 |
| POST | `/v1/grants/{grantID}/revoke` | dispatcher (A) | soft-drain revoke | UC-16, FR-19, D-10 |
| GET | `/v1/shared/deliveries/{deliveryID}` | dispatcher (B) | **grant-scoped projection** — only allow-listed fields | FR-18, D-19 |

`/v1/shared/...` is a separate route namespace on purpose. It is not "the delivery endpoint with a
flag"; it is a different read model whose SELECT list is built from the grant. Making it a different
path means a missing grant cannot silently fall through to the full record.

**M4 implementation notes (2026-12-28, branch `feature/offers-and-grants`):**
- Accept returns `201` the first time and `200` with the same grant + obligation on a repeat, with or
  without an `Idempotency-Key`; the accept transaction creates the offer decision, grant, subcontract
  obligation, `BORN` event and audit rows together.
- The default grant allow-list excludes `declared_value_minor`; a grant may only name fields in the
  fixed `projectionColumns` map, and the SELECT list and response map are both built from the same
  allow-list walk.
- Grant backstop expiry is `max(delivery.window_end, acceptance time) + 7 days`. Terminal delivery
  state or an explicit revoke ends access earlier.
- A revoked grant is soft-drain: it blocks new assignments immediately but keeps the grantee's
  `/shared` read until the delivery is terminal or the grant expires. Grant status is derived as
  `ACTIVE`, `REVOKED` (draining) or `ENDED`.
- Expired OPEN offers report `effective_status: EXPIRED` on read; creating a new offer for the same
  delivery + invitee lazily marks the old one `EXPIRED` (with an `offer.expired` audit row) because the
  one-OPEN-per-pair partial unique index cannot call `now()`.
- Ordinary `/v1/deliveries` routes stay owner-only; the grantee's only cross-tenant delivery read is
  `/v1/shared/deliveries/{deliveryID}`. A cross-tenant order is authorized by the user's home tenant
  plus the grant, and audits land in the delivery owner's timeline with the acting user's id.

### 4.6 Money and disputes

| Method | Path | Who | Purpose | UC/FR |
|---|---|---|---|---|
| GET | `/v1/obligations?role=payer\|payee` | dispatcher | list with derived status | FR-37, FR-38 |
| GET | `/v1/obligations/{obligationID}` | dispatcher (payer or payee) | record + full event log + claims | FR-37, NFR-10 |
| POST | `/v1/obligations/{obligationID}/claims` | dispatcher (payer only) | full-amount claim with reference | UC-12, FR-33, D-31 |
| POST | `/v1/obligations/{obligationID}/confirm` | dispatcher (payee only) | mark `SETTLED` | UC-13, FR-34, BR-08 |
| POST | `/v1/disputes` | A or B | raise with class and reason | UC-14, FR-35 |
| GET | `/v1/disputes/{disputeID}` | A or B | state + consents | FR-35 |
| POST | `/v1/disputes/{disputeID}/consents` | A and B | one consent each; both agreeing resolves | UC-15, FR-36, D-08 |

**M5 implementation notes (migration `0007_money.sql`, branch `feature/fulfilment-and-money`):**
`POST /v1/deliveries/{deliveryID}/pod` is submitted by the assigned tenant (B under a grant, or A
for A's own assignment) with `completed_at`. It refuses future timestamps, timestamps before the
assignment, and work completed after the grant cutoff; D-11 accepts `completed_at <=
coalesce(revoked_at, expires_at)`. In one transaction the delivery becomes `DELIVERED` with
`pod_at` set once, the open assignment closes with `released_at`, and a subcontract obligation
moves `EXPECTED` → `DUE` with a raw `DUE` event. The deliveries RLS policies keep a non-terminal
delivery visible to a grantee through an open assignment even after grant expiry, allow the POD
update and then hide the terminal delivery; `core.grantee_open_assignment` answers that visibility
question without recursive RLS.
- `core.obligation_current` is a `security_invoker` view: it reads the latest raw event, maps
  `BORN` → `EXPECTED` and `CLAIMED` → `PAYMENT_CLAIMED`, exposes the other event types unchanged,
  and derives `due_at` (`pod_at + term_days` for a subcontract, `cancelled_at` for a term-zero fee)
  and `overdue` (`status = 'DUE'` and `now() > due_at`) at read time. A party-restricted security
  definer helper supplies the delivery trigger timestamp without exposing the delivery itself.
- `POST /v1/obligations/{obligationID}/claims` accepts only the payer, only the full obligation
  amount, with a reference and currency matching NGN, from `DUE` or `RESOLVED_PAYABLE`. It inserts
  an append-only `payment_claims` row and a raw `CLAIMED` event; the database repeats the payer and
  full-amount rule in RLS and refuses updates/deletes by trigger. `POST .../confirm` accepts only
  the payee and moves `PAYMENT_CLAIMED` → `SETTLED`; confirming an already `SETTLED` obligation is
  idempotent (200) without writing another event or audit row. Both mutations take
  `core.LockObligation` (a transaction advisory lock), because immutable obligations have no UPDATE
  policy so `SELECT ... FOR UPDATE` would return no rows under RLS.
- `GET /v1/obligations?role=payer|payee` and `GET /v1/obligations/{obligationID}` return the
  derived record (plus the full raw event log and claims on detail) only to the obligation's
  parties. Cancellation, cancellation fees, disputes and consents remain M6.

### 4.7 Operations

| Method | Path | Purpose |
|---|---|---|
| GET | `/healthz` | process alive (no dependency checks) |
| GET | `/readyz` | can serve: DB reachable, migrations applied |

---

## 5. Database design (draft)

One schema, `core`, one writer (Core). All tables carry `tenant_id` where a row belongs to a tenant;
platform-level rows (`tenants`, `platform_admins`, `platform_audit`) do not.

### 5.1 Identity

```sql
-- A company. The isolation boundary.
CREATE TABLE core.tenants (
    id          uuid PRIMARY KEY,
    slug        text NOT NULL,             -- URL-safe handle; unique on lower(slug)
    name        text NOT NULL,
    country     char(2) NOT NULL,          -- ISO 3166-1 alpha-2
    currency    char(3) NOT NULL,          -- ISO 4217; 'NGN' in v1 (D-15)
    status      text NOT NULL DEFAULT 'active'
                CHECK (status IN ('pending_verification', 'active', 'suspended')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    suspended_at timestamptz,
    -- added by migration 0006 (self-service onboarding)
    legal_name        text,
    company_type      text CHECK (company_type IN ('fleet_operator','freight_forwarder','shipper','other')),
    business_phone    text,
    city              text,
    state             text,
    timezone          text NOT NULL DEFAULT 'Africa/Lagos',
    fleet_size_band   text CHECK (fleet_size_band IN ('1-5','6-20','21-100','100+')),
    terms_accepted_at timestamptz,
    terms_version     text,
    verified_at       timestamptz
);

CREATE TABLE core.users (
    id            uuid PRIMARY KEY,
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id),
    email         text NOT NULL,
    password_hash text NOT NULL DEFAULT '', -- empty until an invited user activates; set at signup for self-service
    role          text NOT NULL CHECK (role IN ('tenant_admin','dispatcher','read_only')),
    status        text NOT NULL DEFAULT 'active'
                  CHECK (status IN ('invited','active','deactivated')),
    activation_token_hash bytea,            -- SHA-256 of the one-time onboarding secret
    activation_expires_at timestamptz,      -- 72 h
    created_at    timestamptz NOT NULL DEFAULT now(),
    full_name         text NOT NULL DEFAULT '', -- added by 0006
    email_verified_at timestamptz,              -- added by 0006
    UNIQUE (tenant_id, lower(email))       -- same email may exist in two tenants
);

-- Self-service signup email verification (migration 0006). Only SHA-256 hashes are stored.
CREATE TABLE core.email_verifications (
    id            uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id) ON DELETE CASCADE,
    user_id       uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    token_hash    bytea NOT NULL UNIQUE,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz NOT NULL,      -- created_at + 24 h
    consumed_at   timestamptz,
    superseded_at timestamptz
);
-- At most one usable token per user; issuing a new one supersedes the old row.
CREATE UNIQUE INDEX email_verifications_one_active_per_user
    ON core.email_verifications (user_id) WHERE consumed_at IS NULL AND superseded_at IS NULL;
-- RLS: platform admin or own tenant only, like sessions.

-- Bearer tokens (ADR-0004). Only the hash is stored; the plaintext is shown once at login.
-- Lifetime is 12 h, slid forward on use when less than 6 h remain.
CREATE TABLE core.sessions (
    token_hash  bytea PRIMARY KEY,         -- SHA-256 of 32 random bytes
    user_id     uuid NOT NULL REFERENCES core.users(id) ON DELETE CASCADE,
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    created_at  timestamptz NOT NULL DEFAULT now(),
    last_seen_at timestamptz NOT NULL DEFAULT now(),
    expires_at  timestamptz NOT NULL,
    revoked_at  timestamptz
);
CREATE INDEX sessions_by_user ON core.sessions (user_id) WHERE revoked_at IS NULL;

CREATE TABLE core.platform_admins (
    id            uuid PRIMARY KEY,
    email         text NOT NULL,           -- unique on lower(email)
    password_hash text NOT NULL,           -- argon2id
    status        text NOT NULL DEFAULT 'active'
                  CHECK (status IN ('active','deactivated')),
    created_at    timestamptz NOT NULL DEFAULT now()
);

-- Platform sessions are separate from tenant sessions: a platform admin has no tenant.
CREATE TABLE core.platform_sessions (
    token_hash        bytea PRIMARY KEY,
    platform_admin_id uuid NOT NULL REFERENCES core.platform_admins(id) ON DELETE CASCADE,
    created_at        timestamptz NOT NULL DEFAULT now(),
    last_seen_at      timestamptz NOT NULL DEFAULT now(),
    expires_at        timestamptz NOT NULL,
    revoked_at        timestamptz
);
```

Assisted onboarding creates the first `tenant_admin` with status `invited` and no password, and returns
a one-time activation secret (only its SHA-256 hash is stored). `POST /v1/auth/activate` consumes
that secret, sets the password, activates the account and opens a session. Platform administrators
sign in through their own login route; their sessions live in `platform_sessions` and never name a
tenant. **Implemented in migration `0002_identity.sql` (M1)**: every tenant-owned query also filters
`tenant_id` explicitly, because RLS is a second wall, not the only one. **Self-service onboarding is
implemented in migration `0006_self_service_onboarding.sql`** (§4.1): pending tenants, extra
profile/terms columns, and `core.email_verifications` with `ON DELETE CASCADE`, one-active-token
partial unique index and an RLS policy that allows platform admin or the row's own tenant only.

**Why a session table instead of a JWT** — decided in **ADR-0004**: the session row is the authority,
because suspension (UC-18), logout-everywhere and role changes must take effect on the next request,
and a signed claim cannot be recalled. The same lookup joins `users` and `tenants` and produces the
`app.tenant_id` that row-level security needs, so it is the first step of every transaction rather
than an extra hop. The measured cost at the 200 rps target is roughly 2% of one core.

### 5.2 Fleet

```sql
CREATE TABLE core.vehicles (
    id          uuid PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    plate       text NOT NULL,
    kind        text NOT NULL,             -- free text in v1: truck, van, bike
    capacity_kg integer NOT NULL CHECK (capacity_kg > 0),
    op_status   text NOT NULL DEFAULT 'available'
                CHECK (op_status IN ('available','offline','maintenance')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (tenant_id, upper(plate))
);

CREATE TABLE core.drivers (
    id          uuid PRIMARY KEY,
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    name        text NOT NULL,
    phone       text NOT NULL,
    vehicle_id  uuid REFERENCES core.vehicles(id),
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- Secret shown once; bound to exactly one vehicle (FR-05).
CREATE TABLE core.device_credentials (
    id           uuid PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES core.tenants(id),
    vehicle_id   uuid NOT NULL REFERENCES core.vehicles(id),
    secret_hash  bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    revoked_at   timestamptz
);
CREATE UNIQUE INDEX device_credentials_one_active
    ON core.device_credentials (vehicle_id) WHERE revoked_at IS NULL;
```

Note there is no `assigned` value in `op_status`. "Assigned" is derived from an open assignment, so a
vehicle cannot be `available` and assigned at the same time. **Implemented in migration
`0003_fleet.sql` (M2):** the three fleet tables plus RLS policies and case-insensitive plate
uniqueness per tenant; `assigned` is computed in the read model, not a column.

### 5.3 Deliveries and assignments

```sql
CREATE TABLE core.deliveries (
    id                 uuid PRIMARY KEY,
    tenant_id          uuid NOT NULL REFERENCES core.tenants(id),   -- owner A
    pickup_address     text NOT NULL,
    dropoff_address    text NOT NULL,
    window_start       timestamptz NOT NULL,
    window_end         timestamptz NOT NULL,
    consignee_name     text NOT NULL,
    consignee_phone    text NOT NULL,
    declared_value_minor bigint NOT NULL CHECK (declared_value_minor >= 0),
    currency           char(3) NOT NULL,
    status             text NOT NULL DEFAULT 'OPEN'
                       CHECK (status IN ('OPEN','ASSIGNED','DELIVERED','CANCELLED','COMPLETED')),
    pod_at             timestamptz,        -- when the work finished, set once
    completed_at       timestamptz,        -- set only by explicit early acceptance (FR-42)
    cancelled_at       timestamptz,
    created_at         timestamptz NOT NULL DEFAULT now(),
    CHECK (window_end > window_start),
    CHECK (pod_at IS NULL OR pod_at >= window_start - interval '7 days')
);

-- One open assignment per vehicle: this index is the concurrency answer (NFR-05).
CREATE TABLE core.assignments (
    id           uuid PRIMARY KEY,
    tenant_id    uuid NOT NULL REFERENCES core.tenants(id),   -- tenant of the vehicle
    delivery_id  uuid NOT NULL REFERENCES core.deliveries(id),
    vehicle_id   uuid NOT NULL REFERENCES core.vehicles(id),
    grant_id     uuid,                     -- set when the vehicle belongs to B under a grant
    assigned_at  timestamptz NOT NULL DEFAULT now(),
    released_at  timestamptz,
    assigned_by  uuid NOT NULL REFERENCES core.users(id)
);
CREATE UNIQUE INDEX assignments_one_open_per_vehicle
    ON core.assignments (vehicle_id) WHERE released_at IS NULL;
CREATE UNIQUE INDEX assignments_one_open_per_delivery
    ON core.assignments (delivery_id) WHERE released_at IS NULL;
```

`tenant_id` on an assignment is the tenant that owns the **vehicle**, not the delivery. That is what
makes the cancellation-fee rule checkable: "did B commit a truck?" is `EXISTS (assignment where
delivery = d and grant_id is not null and released_at is null)`.

**Implemented in migration `0004_deliveries.sql` (M3):** both tables, RLS with no platform-admin
bypass, the two partial unique indexes above, a composite FK from `(vehicle_id, tenant_id)` to
`core.vehicles`, and indexes for tenant listing and delivery history. Assignment create locks the
delivery row, checks the vehicle belongs to the caller's tenant and is `available`, then lets the
insert decide the race. Release returns the delivery to `OPEN` and keeps the row as history. Timeline
rows are the existing `core.audit_events` rows with `subject_type = 'delivery'`.

### 5.4 Offers and grants

```sql
CREATE TABLE core.offers (
    id             uuid PRIMARY KEY,
    delivery_id    uuid NOT NULL REFERENCES core.deliveries(id),
    from_tenant_id uuid NOT NULL REFERENCES core.tenants(id),      -- A
    to_tenant_id   uuid NOT NULL REFERENCES core.tenants(id),      -- B
    price_minor    bigint NOT NULL CHECK (price_minor > 0),
    currency       char(3) NOT NULL,
    term_days      integer NOT NULL CHECK (term_days >= 0),        -- payment term, fixed at birth (D-30)
    status         text NOT NULL DEFAULT 'OPEN'
                   CHECK (status IN ('OPEN','ACCEPTED','DECLINED','WITHDRAWN','EXPIRED')),
    expires_at     timestamptz NOT NULL,
    created_by     uuid NOT NULL REFERENCES core.users(id),
    created_at     timestamptz NOT NULL DEFAULT now(),
    decided_at     timestamptz,
    CHECK (from_tenant_id <> to_tenant_id),
    CHECK (expires_at > created_at)
);
-- One live offer per delivery per invitee.
CREATE UNIQUE INDEX offers_one_open_per_pair
    ON core.offers (delivery_id, to_tenant_id) WHERE status = 'OPEN';

CREATE TABLE core.grants (
    id                uuid PRIMARY KEY,
    delivery_id       uuid NOT NULL REFERENCES core.deliveries(id),
    offer_id          uuid NOT NULL UNIQUE REFERENCES core.offers(id),  -- makes accept idempotent
    grantor_tenant_id uuid NOT NULL REFERENCES core.tenants(id),        -- A
    grantee_tenant_id uuid NOT NULL REFERENCES core.tenants(id),        -- B
    allowed_fields    text[] NOT NULL,   -- explicit allow-list (D-18)
    expires_at        timestamptz NOT NULL,
    revoked_at        timestamptz,
    created_at        timestamptz NOT NULL DEFAULT now(),
    CHECK (grantor_tenant_id <> grantee_tenant_id),
    CHECK (allowed_fields <@ ARRAY[
        'pickup_address','dropoff_address','window_start','window_end',
        'consignee_name','consignee_phone','declared_value_minor','currency'
    ])
);
```

`offer_id UNIQUE` is doing two jobs: it prevents two grants for one offer, and it is what makes a
retried acceptance return the same grant instead of creating a second one (FR-25, NFR-08).

**M4 implementation notes (migration `0005_collaboration.sql`):** the draft tables above are kept,
plus composite foreign keys that refuse attaching an offer, grant or obligation to a delivery,
offer or parties that do not match (`offers_delivery_owner_fk`, `grants_offer_matches_offer`,
`obligations_grant_matches`), a `grants_revoked_after_creation` check, currency-format and
known-allow-list checks, immutable-column triggers on offers and grants (only the decision columns
and `revoked_at` may move), an append-only trigger on `obligation_events`, and `assignments.grant_id`
with `assignments_grant_delivery_fk`. RLS on offers, grants, obligations and obligation events lets
either party read; grants are insertable only by the grantee while the matching offer is `ACCEPTED`;
obligations are immutable; and a cross-tenant audit insert is allowed only for a delivery with an
offer or grant linking the caller's tenant to the owner. Suspending a tenant revokes every non-revoked
grant where it is grantor or grantee and records `grants_revoked` in the `tenant.suspended` audit.

### 5.5 Obligations: append-only log, status replayed

```sql
CREATE TABLE core.obligations (
    id             uuid PRIMARY KEY,
    kind           text NOT NULL CHECK (kind IN ('SUBCONTRACT','CANCELLATION_FEE')),
    delivery_id    uuid NOT NULL REFERENCES core.deliveries(id),
    payer_tenant_id  uuid NOT NULL REFERENCES core.tenants(id),   -- A pays
    payee_tenant_id  uuid NOT NULL REFERENCES core.tenants(id),   -- B receives
    amount_minor   bigint NOT NULL CHECK (amount_minor > 0),
    currency       char(3) NOT NULL,
    term_days      integer NOT NULL CHECK (term_days >= 0),       -- immutable (D-30)
    created_at     timestamptz NOT NULL DEFAULT now(),
    CHECK (payer_tenant_id <> payee_tenant_id)
);

-- Append-only. No UPDATE, no DELETE; enforced by trigger + revoked privileges.
CREATE TABLE core.obligation_events (
    id            uuid PRIMARY KEY,
    obligation_id uuid NOT NULL REFERENCES core.obligations(id),
    seq           integer NOT NULL,
    event_type    text NOT NULL CHECK (event_type IN (
                      'BORN','DUE','CLAIMED','SETTLED',
                      'DISPUTED','RESOLVED_PAYABLE','RESOLVED_WAIVED','CANCELLED')),
    actor_tenant_id uuid REFERENCES core.tenants(id),
    actor_user_id   uuid REFERENCES core.users(id),
    at            timestamptz NOT NULL DEFAULT now(),
    payload       jsonb NOT NULL DEFAULT '{}'::jsonb,   -- reference, reason, dispute id, ...
    UNIQUE (obligation_id, seq)
);

CREATE TABLE core.payment_claims (
    id             uuid PRIMARY KEY,
    obligation_id  uuid NOT NULL REFERENCES core.obligations(id),
    amount_minor   bigint NOT NULL,
    reference      text NOT NULL,
    claimed_by     uuid NOT NULL REFERENCES core.users(id),
    claimed_at     timestamptz NOT NULL DEFAULT now()
);
```

Status is a **view**, not a column:

```sql
CREATE VIEW core.obligation_current AS
SELECT o.*,
       e.event_type AS status,
       e.at         AS status_at
FROM core.obligations o
JOIN LATERAL (
    SELECT event_type, at FROM core.obligation_events
    WHERE obligation_id = o.id ORDER BY seq DESC LIMIT 1
) e ON true;
```

Two derived facts are computed at read time and never stored (D-09):

- `due_at` = `pod_at + term_days` for a subcontract, or `cancelled_at` for a fee (term 0).
- `overdue` = status is `DUE` and `now() > due_at`.

Storing `status` would mean two sources of truth that can disagree after a bug or a partial write.
Bookkeeping volume is tiny, so replaying is cheap. If a read ever gets hot, the cache goes in front
(Phase 4), not in place of, the log.

### 5.6 Disputes

```sql
CREATE TABLE core.disputes (
    id             uuid PRIMARY KEY,
    delivery_id    uuid NOT NULL REFERENCES core.deliveries(id),
    obligation_id  uuid REFERENCES core.obligations(id),   -- null for delivery class
    class          text NOT NULL CHECK (class IN ('delivery','payment')),
    raised_by_tenant_id uuid NOT NULL REFERENCES core.tenants(id),
    reason         text NOT NULL,
    status         text NOT NULL DEFAULT 'OPEN'
                   CHECK (status IN ('OPEN','RESOLVED_PAYABLE','RESOLVED_WAIVED')),
    created_at     timestamptz NOT NULL DEFAULT now(),
    resolved_at    timestamptz,
    CHECK ((class = 'delivery' AND obligation_id IS NULL)
        OR (class = 'payment'  AND obligation_id IS NOT NULL))
);

CREATE TABLE core.dispute_consents (
    dispute_id  uuid NOT NULL REFERENCES core.disputes(id),
    tenant_id   uuid NOT NULL REFERENCES core.tenants(id),
    decision    text NOT NULL CHECK (decision IN ('RESOLVED_PAYABLE','RESOLVED_WAIVED')),
    consented_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (dispute_id, tenant_id)
);
```

Resolution is a query, not a flag: both parties have consented to the **same** decision. One consent
in isolation changes nothing (D-08). This is also why a deadlock can sit forever (D-14) — there is no
row that says "one side gave up", because there is no such concept.

### 5.7 Audit and idempotency

```sql
CREATE TABLE core.audit_events (
    id            bigserial PRIMARY KEY,       -- append-only, ordered
    tenant_id     uuid REFERENCES core.tenants(id),  -- null = platform action
    actor_type    text NOT NULL CHECK (actor_type IN ('user','platform_admin','device','system')),
    actor_id      uuid,
    action        text NOT NULL,               -- 'delivery.cancelled', 'offer.accepted', ...
    subject_type  text NOT NULL,               -- 'delivery', 'offer', 'obligation', ...
    subject_id    uuid NOT NULL,
    before        jsonb,
    after         jsonb,
    correlation_id text NOT NULL,
    at            timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX audit_by_subject ON core.audit_events (subject_type, subject_id, id);
CREATE INDEX audit_by_tenant  ON core.audit_events (tenant_id, id DESC);

CREATE TABLE core.idempotency_keys (
    tenant_id     uuid NOT NULL REFERENCES core.tenants(id),
    key           text NOT NULL,
    request_hash  bytea NOT NULL,              -- sha256(method + path + body)
    status_code   integer,
    response_body jsonb,
    created_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, key)
);
```

`idempotency_keys` lives in Postgres in Phase 2 because a cache cannot promise "exactly one delivery".
Phase 4 may add Redis in front of it as an optimisation; the table stays authoritative (see Q-03).

---

## 6. State machines

### 6.1 Delivery

```
            assign vehicle                POD
  OPEN ───────────────────► ASSIGNED ──────────────► DELIVERED
   │  ▲                        │                        │
   │  └── release assignment ──┘                        │ 72 h silence, no
   │                                                    │ delivery dispute
   ├──────────── cancel ───────────────► CANCELLED       │   (derived)
   │                                                    ▼
   └──────────── explicit accept (FR-42) ─────────► COMPLETED
```

- `CANCELLED` is refused once `pod_at` is set (FR-13). It is allowed from `OPEN` and `ASSIGNED`.
- `COMPLETED` reached by explicit acceptance is stored and final; it is refused while a delivery
  dispute is open (FR-42).
- "Completed by silence" is **not** a stored status: reads report
  `effective_status = COMPLETED` when `status = DELIVERED` and `pod_at + 72 h <= now()` and no
  delivery dispute is open. Storing it would need a scheduler and would drift (D-09, D-26).
- Every transition writes one audit row with `before`/`after`, so the timeline (FR-14) is a query over
  audit, not a second table.

### 6.2 Offer

```
  OPEN ──accept──► ACCEPTED   (creates grant + obligation in the same transaction)
   │
   ├──decline───► DECLINED
   ├──withdraw──► WITHDRAWN
   └──expiry────► EXPIRED      (derived: expires_at <= now(); no scheduler)
```

`EXPIRED` is derived, so an offer past its expiry is treated as terminal by the accept statement even
if no one has written the row yet. The `UPDATE ... WHERE status = 'OPEN' AND expires_at > now()`
makes that atomic.

### 6.3 Grant

```
  ACTIVE ──revoke──► REVOKED (draining) ──delivery terminal──► ENDED
     └──────────────delivery terminal──────────────────────► ENDED
```

"Revoked" and "ended" are derived from `revoked_at`, `expires_at` and the delivery's terminal state
(BR-13). There is no stored grant status to forget to update. While `REVOKED` (draining), the grant
blocks new assignments but still permits the shared read; it becomes `ENDED` when the delivery
reaches a terminal state or the grant passes `expires_at` (the backstop
`max(window_end, acceptance time) + 7 days`).

### 6.4 Obligation

```
  EXPECTED ──POD──► DUE ──claim──► PAYMENT_CLAIMED ──payee confirms──► SETTLED
     │               │                │
     │               ├──dispute───────┴──► DISPUTED ──both consent──► RESOLVED_PAYABLE
     │               │                                                 └─► (claim flow continues)
     │               │                        └──both consent──► RESOLVED_WAIVED (terminal)
     │               └──(read time) OVERDUE is DUE + due_at passed, not an event
     └──cancel delivery──► CANCELLED
```

The raw event log keeps its own event names: `BORN`, `DUE`, `CLAIMED`, `SETTLED`, `DISPUTED`,
`RESOLVED_PAYABLE`, `RESOLVED_WAIVED`, `CANCELLED`. The derived status view and API map `BORN` to
`EXPECTED` and `CLAIMED` to `PAYMENT_CLAIMED`; every other event type is already the derived state
name.

A `CANCELLATION_FEE` is created with its **first event already `DUE`**, never `EXPECTED` (D-28): the
trigger has already happened. `OVERDUE` never appears in the log because it is a fact about the clock,
not an event (D-09, D-30).

---

## 7. The four hard invariants, and exactly where they are enforced

### 7.1 Exclusive assignment (UC-07, NFR-05)

**Wrong:** `SELECT ... WHERE vehicle free` then `INSERT`. Two requests can both read "free".

**Right:** one statement, let the database decide:

```sql
INSERT INTO core.assignments (id, tenant_id, delivery_id, vehicle_id, grant_id, assigned_by)
VALUES ($1, $2, $3, $4, $5, $6);
-- unique violation on assignments_one_open_per_vehicle → 409 VEHICLE_ALREADY_ASSIGNED
```

The partial unique index means "at most one row per vehicle where `released_at IS NULL`". The loser
gets a unique-violation error, which we map to `409` and the client re-reads. 100 concurrent requests
for one vehicle therefore produce exactly one 201 and 99 conflicts — that is the test for NFR-05.

The same statement must also check, inside the same transaction, that the vehicle belongs to the
caller's tenant and is `available` (not `offline`/`maintenance`), and that the delivery is `OPEN` or
`ASSIGNED` (reassignment releases the old row first).

### 7.2 Offer acceptance and cancellation cannot both win (D-27)

Both are decided against the delivery, so both take the same lock first:

```sql
SELECT status, pod_at FROM core.deliveries WHERE id = $1 FOR UPDATE;
```

- Accept: delivery must be `OPEN`/`ASSIGNED` and not cancelled; offer must be `OPEN` and unexpired;
  then `UPDATE offers SET status='ACCEPTED'`, insert grant, insert obligation, append `BORN` event,
  write audit — all one transaction.
- Cancel: delivery must not be cancelled or past POD; `UPDATE deliveries SET status='CANCELLED'`,
  `UPDATE offers SET status='WITHDRAWN' WHERE delivery_id=$1 AND status='OPEN'`, append `CANCELLED`
  to the live obligation, maybe create the fee, write audit — all one transaction.

Whichever transaction takes the row lock first commits; the other sees the new state and returns
`409 DELIVERY_CANCELLED` or `409 OFFER_NOT_OPEN`. No accepted offer can exist on a cancelled
delivery, by construction.

### 7.3 Grant + obligation are one write (UC-06)

They are two `INSERT`s in one transaction. If the obligation insert fails, the grant does not exist.
There is no saga, no compensation, no "eventually consistent permission" (ADR-0001 option C rejected
precisely to keep this true).

### 7.4 POD after revocation still counts (D-11)

The POD request carries `completed_at` (when the work actually finished, reported by B). The check is:

```
accept if completed_at <= coalesce(grant.revoked_at, grant.expires_at)
```

not "is the grant active right now". So a revoke at 10:00:05 and a POD for work finished at 09:59:58
is accepted even though it is processed after the revoke. If `completed_at` is after `revoked_at`, the
POD is refused with `409 GRANT_REVOKED_BEFORE_COMPLETION` — the work was not authorised.

The rule needs one guard: `completed_at` cannot be in the future, and cannot precede the assignment.
Otherwise a client could backdate its way into a debt.

In `0007_money.sql` the same boundary is enforced twice: the service checks the cutoff and returns
`409 GRANT_REVOKED_BEFORE_COMPLETION`, while the deliveries RLS update policy only allows a grantee
to write `DELIVERED` when `pod_at <= coalesce(revoked_at, expires_at)`. Because a grant may already
be expired when the POD arrives, the grantee keeps visibility of the delivery through its still-open
assignment (`core.grantee_open_assignment`) until the POD transaction updates the delivery and then
closes the assignment. The terminal delivery disappears from the grantee's view afterwards.

---

## 8. Cross-cutting rules

### 8.1 Tenant context

Every authenticated request resolves to exactly one of: a platform admin (no tenant) or a user in a
tenant. The tenant id is attached to the request context by the auth middleware and is the only
source used by queries. A handler that reads `tenant_id` from the path or body is a bug.

Reads that legitimately cross tenants go through exactly two doors: `/v1/shared/...` (grant projection)
and `/v1/platform/...` (metadata only).

### 8.2 Field-level projection (D-18, D-19)

The cross-tenant read builds its SQL column list from the grant's `allowed_fields`, through a
fixed Go map from field name to SQL expression. Unknown field names are impossible (the array is
constrained by a CHECK), and there is no string concatenation of client input. Deny by default: a
field not in the list is not selected, so it cannot leak by serialisation mistake.

### 8.3 Money

`Money` is `{ amount_minor int64, currency string }`, with `amount_minor` in kobo for NGN (D-12).
No floats anywhere, in Go or SQL. Parsing and formatting live in one package; arithmetic beyond
comparison is out of scope because ORBIT never splits or converts an amount.

### 8.4 Idempotency

Mutating endpoints accept `Idempotency-Key`. Semantics: same tenant + same key + same request hash →
return the stored response; same key + different hash → `409 IDEMPOTENCY_KEY_REUSED`. The row is
written in the same transaction as the effect, so a crash cannot leave "effect without key" or
"key without effect".

Some operations are idempotent without a key because of a unique constraint: accepting an already
accepted offer returns the existing grant (200), and confirming an already settled obligation returns
200 with the same state.

Post-validation, the key is claimed and the stored response written in the same transaction as the
effect; replay returns the same JSON value (the `jsonb` column may reorder object keys). User
creation, user updates, suspension and fleet mutations are wired in M1/M2; delivery creation and
assignment create/release are wired in M3; offer create/accept/decline/withdraw and grant revoke are
wired in M4; onboarding profile update is wired with self-service onboarding; later milestones wire
their domain mutations as they land.
**One-time-secret / public-flow exception:** routes whose response contains a
one-time secret or session token, or that run before a tenant exists — signup, verify-email,
resend-verification, login, activation, platform login, platform onboarding and device-credential
issuance — refuse a supplied key with `400 IDEMPOTENCY_NOT_SUPPORTED`, because storing that
response would persist plaintext secrets, tokens or pre-tenant data in a key table scoped to a
tenant. Signup is protected by the unique slug and email constraints instead; resend is protected
by the cooldown, daily cap and one-active-token index.
Revoking a device credential is naturally idempotent (`204` on repeat).

### 8.5 Errors

```json
{ "error": { "code": "VEHICLE_ALREADY_ASSIGNED",
             "message": "Vehicle is assigned to another delivery.",
             "request_id": "..." } }
```

Codes are stable and documented; messages are for humans and may change. `409` is a real outcome, not
a failure: the client is expected to re-read and decide. Onboarding adds `400` validation and
verification codes (`TERMS_NOT_ACCEPTED`, `INVALID_EMAIL`, `WEAK_PASSWORD`, `INVALID_NAME`,
`INVALID_COUNTRY`, `INVALID_SLUG`, `INVALID_VERIFICATION`, and the profile codes listed in §4.1),
`403 TENANT_PENDING_VERIFICATION` / `TENANT_SUSPENDED` on login or verification, `409
TENANT_SLUG_TAKEN`, `429 RATE_LIMITED` with `Retry-After`, `502 EMAIL_SEND_FAILED` on signup when
the mail provider is unavailable, and `503 EMAIL_NOT_CONFIGURED` when no mailer is wired.

### 8.6 Time

All timestamps are `timestamptz`, stored in UTC, serialised as RFC 3339. Business facts that depend on
the clock (`OVERDUE`, offer expiry, 72 h acceptance, dispute window) are computed from stored
timestamps at read time (D-09). No cron job decides a business fact in v1. The self-service cleanup
sweep is housekeeping, not a business fact: token expiry is already decided from `expires_at` at
verification time; the hourly sweep only deletes pending workspaces that have been untouched for 7
days so their slugs can be reused.

---

## 9. Package layout for Phase 2

Following the existing layout (one module, `internal/` packages, `cmd/` binaries):

```
cmd/core                     # already exists: HTTP server for Core
cmd/edge                     # new: the API edge (TLS termination, auth pass-through, proxy)

internal/
  core/
    server.go                # routing, middleware (exists)
    auth/                    # login, sessions, password hashing, tenant context
    identity/                # tenants, users, roles, suspension, onboarding
    fleet/                   # vehicles, drivers, device credentials
    delivery/                # delivery lifecycle, timeline, cancellation, acceptance
    dispatch/                # assignments (the concurrency core)
    collab/                  # offers, grants, projection
    money/                   # Money type, obligations, claims, derived status
    dispute/                 # disputes, consents
    audit/                   # append-only writer + timeline queries
    idem/                    # idempotency keys
    store/                   # pgx helpers, transaction runner, error mapping
```

Each domain package owns its SQL and its invariants; nothing reaches into another package's tables.
`store.Tx(ctx, fn)` is the only way to get a transaction, so "one logical step = one transaction" is
visible in the code shape.

The edge is thin on purpose: it parses the request, forwards to Core with the caller's token and a
correlation ID, and streams the response back. It has no domain SQL and no domain rules (ADR-0001).

---

## 10. Build order and explain-back checkpoints

Each milestone ends with tests and a short explain-back before the next one starts. The gate is a
restatement in your own words, not a green test run.

| # | Milestone | Ships | Explain-back drill |
|---|---|---|---|
| M1 | Identity and tenancy | tenants, users, sessions, login, tenant context, platform suspend, audit writer, idempotency table | Why is tenant id taken from the token and never from the body? What breaks if it is not? |
| M2 | Fleet | vehicles, drivers, device credentials, derived vehicle state | Why is `assigned` derived and not stored? |
| M3 | Deliveries and assignments | create/list/read/timeline, assign/release, 100-way concurrency test | Why does a unique index beat `SELECT` then `INSERT`? |
| M4 | Collaboration | offers, accept/decline/withdraw, grants, revoke, `/shared` projection | Why is the grant projection a separate route? What does "deny by default" mean here? |
| M4b | Self-service onboarding | signup, hashed single-use email verification, resend/cooldown/cap, progressive profile, derived checklist, pending-signup cleanup | Why must a signup workspace stay unusable until the single-use hashed token is consumed? Why does resend invalidate the old token and never reveal whether an account exists? |
| M5 | Fulfilment and money | POD, obligation log + view, claims, payee confirmation, derived overdue | Why is obligation status replayed instead of stored? Why is a fee born `DUE`? |
| M6 | Cancellation, disputes, docs | cancel + fee + offer withdrawal, disputes + bilateral consent, README/API docs | Walk the cancel-vs-accept race and say which lock decides it |

M3 and M6 are the two milestones worth demonstrating live: they are where the design either holds or
does not.

**Status 2026-12-27:** M2 and M3 are merged to `main` at `397aab9` (branch
`feature/deliveries-and-assignments`, stacked on the fleet work, fast-forwarded at the user's
instruction). The 100-way concurrency test runs against real PostgreSQL and yields exactly 1 × 201
and 99 × 409. The explain-back drills remain open (not passed): M2 ("Why is `assigned` derived from
an open assignment rather than stored?") and M3 ("Why does a unique index beat `SELECT` then
`INSERT`?").

**Status 2026-12-28:** M4 (collaboration) was merged to `main` by fast-forward at `3244484`
(originally developed on `feature/offers-and-grants`): migration `0005_collaboration.sql`,
`internal/core/collab` (offers, grants,
`/v1/shared/deliveries/{deliveryID}`), grant-aware assignment paths and suspension grant revocation.
Integration tests cover offer lifecycle, accept and accept-vs-withdraw races, allow-list projection,
revocation/expiry/terminal state, assignment and revoke races, suspension and non-superuser RLS.
The M4 explain-back drill passed 2026-12-28: `/v1/shared/...` is a separate route because it has
its own authorization rule and response contract; deny-by-default means the projection starts empty
and exposes only explicitly allow-listed fields, so new delivery fields stay hidden unless
deliberately added (`declared_value_minor` is excluded by default).

**Status 2026-12-28:** self-service onboarding was merged to `main` by fast-forward at `3244484`
(developed on `feature/self-service-onboarding`, stacked on the collaboration branch): migration
`0006_self_service_onboarding.sql`, `internal/mail` (Brevo + dev log mailer), `internal/ratelimit`
(per-IP fixed window), onboarding routes in `internal/core/identity`, `TENANT_PENDING_VERIFICATION`
login handling, and hourly cleanup wired in `cmd/core`. Integration tests cover the full signup →
email → verify → login → profile → checklist lifecycle, slug generation and concurrent races,
resend cooldown/daily cap/invalidation/mail-failure recovery, cleanup releasing slugs, edge rate
limits, suspension and non-superuser RLS on `email_verifications`. **M4b explain-back drill passed
2026-12-28:** you restated that a self-service workspace stays unusable until its single-use hashed
token is consumed, and that resend invalidates the old token so only the newest link works; you
also restated that resend must not reveal whether an account exists because that would let
attackers enumerate signups for phishing and spam. Real Brevo delivery was tested together the same
day (delivered event recorded), followed by token consumption, workspace activation, login and
idempotent profile completion.

**Status 2027-01-02:** M5 (fulfilment and money) implemented on `feature/fulfilment-and-money`:
migration `0007_money.sql` (`payment_claims` with append-only trigger and party RLS,
cancellation-fee term-zero check, `core.obligation_current` security-invoker view mapping
`BORN`/`CLAIMED` to `EXPECTED`/`PAYMENT_CLAIMED` and deriving `due_at`/`overdue` at read time,
party-restricted `core.obligation_trigger_at`, `core.grantee_open_assignment`, D-11 delivery
visibility/update policies and grantee assignment release), `POST /v1/deliveries/{deliveryID}/pod`
in `internal/core/delivery`, and `internal/core/money` (list, detail, claims, confirm).
Integration tests cover the fulfilment lifecycle, POD guards, revocation and expiry boundaries
under a non-superuser role, derived overdue at read time, idempotency, audit rows, database second
walls and concurrent claim serialization. **The M5 explain-back drill is pending (not passed):**
"Why is obligation status replayed instead of stored? Why is a fee born `DUE`?" The M2 and M3
gates also remain open.

---

## 11. Test plan mapped to the NFRs

| NFR | Test | Where |
|---|---|---|
| NFR-05 (dispatch correctness) | 100 goroutines assign one vehicle; exactly 1 × 201, 99 × 409 | `dispatch` integration, real Postgres |
| NFR-06 (isolation) | table-driven negative suite: every route × every other tenant's ids; expired and revoked grants included | `internal/core/...` integration |
| NFR-08 (idempotency) | replay every mutating request twice with the same key; assert one row and identical response | integration |
| NFR-10 (auditability) | every state transition has exactly one audit row with actor + correlation id; obligation replay equals expected sequence | integration + property test |
| NFR-13 (security) | no secrets in repo (CI scan); every route has an authz test; unauthenticated → 401, wrong role → 403 | CI |
| FR-11 (state machine) | exhaustive transition matrix: legal transitions succeed, every illegal pair returns 409 | unit table test |
| D-11 (POD vs revoke) | revoke then POD with earlier `completed_at` → accepted; later `completed_at` → 409 | integration |
| D-27 (cancel vs accept) | two transactions racing on the same delivery; exactly one wins | integration |
| D-31 (full claim) | short claim → 400 validation, no row; full claim → 201 | integration |

The concurrency tests run against real PostgreSQL in Compose (port 54320), not a mock, because the
invariant *is* a database constraint.

---

## 12. Open questions — decisions I need from you

Each one has a recommendation, but these are architecture choices and you own them. Nothing below is
built until you answer.

**Q-01 — Session tokens: opaque or JWT?**
**Decided 2026-12-20: opaque token stored hashed in Postgres, recorded in ADR-0004.** Revocation is
immediate, which UC-18 (suspend), logout-everywhere and role changes need; the cost is one indexed
lookup per request, on a database Core already uses and inside the transaction it was already opening.
A JWT would let the edge verify locally but cannot be revoked before expiry without a deny-list — which
is a database lookup anyway. The stateless property is real, but in this topology it saves a query, not
a network hop.

**Q-02 — Postgres row-level security as a second wall?**
**Decided 2026-12-17: yes.** Every transaction sets `app.tenant_id`; policies on tenant tables filter
on it. Application code still filters explicitly. It costs one `SET LOCAL` per transaction and catches
the one forgotten `WHERE tenant_id = $1` that NFR-06 says must never happen. Tests run as a role that
bypasses RLS so fixtures can be created. Note the consequence for Q-01: the tenant id that drives RLS
must come from a record the database can check, not from a claim the client could outlive.

**Q-03 — Idempotency keys: Postgres or Redis?**
**Decided 2026-12-17: Postgres authoritative, Redis (Phase 4) only as a front cache.** The roadmap
line "Redis for idempotency keys" (Phase 4) and D-33's "Redis is a derived cache only" pull in
opposite directions; the table in §5.7 resolves it in favour of correctness. This is worth an
amendment note in ADR-0002 when Phase 4 starts.

**Q-04 — Obligation status: view or cached column?**
**Decided 2026-12-17: view** (§5.5). It removes a whole class of drift bugs and matches D-06/D-09. If a
list query ever gets slow, cache in front, do not store in place of the log.

**Q-05 — Assignment history: table or columns on the delivery?**
**Decided 2026-12-17: table** (§5.3), because FR-16 requires reassignment with preserved history and
because the unique partial index is what makes NFR-05 true. Columns would force us back to
read-then-write.

**Q-06 — "Completed by silence": derived or stored?**
**Decided 2026-12-17: derived** (§6.1), consistent with D-09/D-26. Explicit acceptance (FR-42) is the
only path that stores `COMPLETED`. The consequence: reports must use `effective_status`, not the
column. If you prefer a stored status, it needs a scheduler, and D-09 has to be amended.

**Q-07 — Diagram debt.**
**Decided 2026-12-17: I draw both.** Level 2 redraw (worker + RabbitMQ + Redis) and the Phase 2
data-model diagram; you review and own the corrections, as with the first Level 2 draft.

---

## 13. What I deliberately did not decide

- HTTP framework details, JSON naming, pagination cursor format — implementation detail, settled when
  the first handler is written.
- Password policy numbers, session lifetime numbers — config with sane defaults, tuned later.
- Whether `/v1/shared/...` should also expose the delivery timeline to B — a real question, but it
  depends on Q-02/Q-04 answers and on what the demo needs to show. Flagged, not decided.
- Anything about telemetry, brokers or caches: Phase 3–5 (D-34).
