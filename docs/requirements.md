# ORBIT — Requirements

> **Status: in progress.** §0–§4 are written. §5–§8 are decisions you made and limitations we
> accepted. Everything here is up for challenge — a requirement you can't defend is a requirement
> you shouldn't ship.

---

## 0. Locked inputs

These are settled. They are context for everything below, not open questions.

| ID | Decision | Source |
|---|---|---|
| D-01 | ORBIT is the first project; FORGE and PULSE follow after ORBIT is finished | Your call |
| D-02 | ORBIT is a **multi-tenant Logistics-as-a-Service** platform, not one company's fleet manager | Your call |
| D-03 | Strict tenant isolation by default, with **explicitly authorized** cross-tenant collaboration | Option B |
| D-04 | A subcontracted delivery **stays owned by the originating tenant**; the subcontractor gets scoped permission to fulfil it | Option A |
| D-05 | Money layer is **bookkeeping + disputes**. No custody, no escrow, no settlement engine, no ledger postings | Option B |
| D-06 | `PaymentObligation` is a first-class entity with an **append-only event log**; status is derived | Design consequence of D-05 |
| D-07 | `DUE` is triggered by the subcontractor's **proof of delivery**, not by the owner accepting it | Your call |
| D-08 | Disputes resolve **bilaterally**; platform admin may force-close only for abuse | Your call |
| D-09 | Time-dependent facts (`OVERDUE`, dispute-window expiry) are **derived at read time**, never stored states | Design principle |
| D-10 | Grant revocation is **soft-drain**: it blocks new work and shrinks in-flight access to the minimum, but does not abort accepted deliveries. **Cancellation is a separate operation** on the delivery | Your call |
| D-11 | A proof of delivery submitted while the grant is revoked **must still be accepted** if the work preceded the revocation | Race safety |
| D-12 | **Single currency**, modelled with a `Money` type (integer minor units) plus a `Currency` code. No switcher, no FX, no rate table in v1 | Your call |
| D-13 | Subcontracting is **not transitive**: Company B may not re-subcontract to Company C | Your call |
| D-14 | A bilaterally deadlocked dispute may remain `DISPUTED` indefinitely. Accepted and documented as a known limitation | Your call |
| D-15 | v1 currency is **NGN**. An obligation is denominated in exactly one currency and ORBIT never converts. Onboarding a USD/EUR tenant later is a config change plus a reporting decision, not a domain change | Your call |
| D-16 | Dispute window is **72 hours from POD**, configurable, derived from `pod_at` and independent of obligation state. Delivery disputes are A-only, payment disputes are B-only and never expire. **Silence is acceptance** | Your call |
| D-17 | Subcontract price is **fixed at acceptance and immutable**. ORBIT takes no platform fee. Cancelling after `ASSIGNED` and before POD creates a `CANCELLATION_FEE` obligation **only when the assigned vehicle came from B under a grant** (B committed a truck). Cancelling A's own assignment creates no fee - there is no counterparty | Your call - clarified 2026-12-15 |
| D-18 | A grant exposes a **fixed field allow-list** for one delivery, plus reciprocal fulfilment visibility for A. Authorization ends automatically at the delivery's terminal state | Your call |
| D-19 | Cross-tenant responses are built from an **explicit allow-list projection**, never by loading a full record and filtering. Deny by default | Your call |
| D-20 | v1 is **four containers** — API edge, Core, telemetry ingest, position projector — plus one PostgreSQL cluster and one broker. Not one service per domain | Your call - confirmed 2026-12-15 |
| D-21 | One **Kafka-API broker** (Redpanda locally). In v1 it carries telemetry only; domain events come later through an outbox in Core | Your call - confirmed 2026-12-15 |
| D-22 | **Humans only enter through the API edge.** Live positions reach a screen over an SSE connection held by the edge, fed by the broker. No other container talks to a browser | Consequence of D-21 - confirmed 2026-12-15 |
| D-23 | **One database, one writer per schema.** Core is the only writer of core tables, the projector the only writer of the position table, and those two are the only containers that touch the database - the edge reaches data through Core | Your call - confirmed 2026-12-15 |
| D-24 | A subcontract **offer** is its own entity (`OFFERED` → `ACCEPTED` / `EXPIRED` / `WITHDRAWN`), not a delivery status. Accepting it creates the grant and the obligation but **does not assign a vehicle** - the delivery stays `OPEN` until one is assigned | Your call - confirmed 2026-12-15 |
| D-25 | Delivery statuses are `OPEN`, `ASSIGNED`, `DELIVERED`, `COMPLETED`, `CANCELLED`. No pickup / in-transit state in v1 - POD is the only progress event ORBIT requires | Your call - confirmed 2026-12-15 |
| D-26 | `COMPLETED` means accepted. Default path: 72 h of silence after POD (D-16) with no delivery dispute open - **derived at read time** (D-09). Explicit acceptance by A (FR-42) reaches it earlier, is final, and closes the right to dispute the delivery | Your call - confirmed 2026-12-15 (extended by FR-42) |
| D-27 | Cancelling a delivery **withdraws any open offer on it in the same transaction**. Offer acceptance and delivery cancellation are decided against the delivery, so one wins and the other gets 409 - never an accepted offer on a cancelled delivery | Your call - confirmed 2026-12-15 |
| D-28 | A `CANCELLATION_FEE` obligation is **born `DUE`**, never `EXPECTED`: the event that makes it payable - cancellation after B committed a vehicle - has already happened. The delivery's original obligation, if one exists, moves to `CANCELLED` | Your call - confirmed 2026-12-15 |
| D-29 | A dispute resolved `RESOLVED_PAYABLE` does **not** settle the obligation: the payer still records a payment claim and the payee still confirms before `SETTLED`. `RESOLVED_WAIVED` is terminal | Your call - confirmed 2026-12-15 |
| D-30 | **Payment term fixed at birth, due date derived.** A subcontract obligation's term (days after POD) is agreed at acceptance and immutable; `due_at` = `pod_at` + term. A `CANCELLATION_FEE`'s trigger is the cancellation, term **0 days - due immediately**. `OVERDUE` = `DUE` with its derived due date passed, computed at read time (D-09) | Your call - confirmed 2026-12-15 |
| D-31 | A payment claim must cover the **full obligation amount**: `claim.amount` = obligation amount. Partial claims are rejected as a validation error, never stored as a state. Partial payments are out of scope for v1 | Your call - confirmed 2026-12-15 |
| D-32 | **Frontend lives in a separate repository (`orbit-fe`) built with Next.js**: landing page + three role-based dashboards - platform administrator (tenants, platform health), logistics-company tenant (fleet, drivers, deliveries, dispatch), operational user (tenant resources within assigned permissions). Built **after** the backend APIs, tests and documentation; not part of Phase 1 | Your call - confirmed 2026-12-15 |
| D-33 | **Messaging and cache roles (amends D-20/D-21).** RabbitMQ is the work queue for **asynchronous jobs**, consumed by a new **worker** container; first job is **notifications**. Synchronous commands (assign, accept, cancel) stay REST + Core transaction with immediate 409. Kafka (Redpanda) remains the event log for telemetry and, later, operational events through the Core outbox. Redis is a derived cache only: Phase 4 idempotency keys, rate-limit counters and Core read cache; Phase 5 latest-position projection. PostgreSQL remains the only source of truth (D-23 unchanged) | Your call - confirmed 2026-12-15 |
| D-34 | **Phase order.** Phase 1-2: Go, PostgreSQL, REST through the Go API edge, Compose, tests - no brokers/cache/NGINX. Phase 3: RabbitMQ + worker + Core outbox/relay (notifications, acks, retries, DLQ). Phase 4: Redis non-position roles + reliability hardening. Phase 5: Redpanda/Kafka telemetry firehose at 5k/s, telemetry ingest, position projector, Redis latest-position projection, SSE live streams, replay/ordering/backfill, PostGIS proximity, operational events via outbox. Phase 6: observability + performance. Phase 7: scale + deployment. Redpanda is not wired in Phase 1. Frontend `orbit-fe` comes after the backend (D-32) | Your call - confirmed 2026-12-15 |
| D-35 | **Deployment target (ADR-0003).** Two tiers from one codebase. **Tier 1 (canonical):** local/future-VM Compose — five containers + PostgreSQL + Redpanda + Redis + RabbitMQ; proves 5k/s, 10× bursts and replay. **Tier 2 (public demo):** `orbit-fe` on Vercel Hobby; one Render free Docker service running all five Go services in one demo container (`orbit-demo` composite binary; edge on `$PORT`, others loopback); Aiven free PostgreSQL + Valkey + Kafka; CloudAMQP free RabbitMQ for the Phase 3 worker only if card-free. Demo telemetry capped (~1–2 events/s continuous, short bursts on demand) to fit Render's 5 GB/month egress; Postgres pools total ≤ 20; migrations run at container start with expand/contract because Render's pre-deploy is paid-only. Fly.io (card required) is fallback only. A Phase 1 deployment spike must prove memory/CPU, SSE, keep-alive, migrations and egress before Phase 2; failure picks a recorded fallback. No host-specific logic in Go code | Your call - confirmed 2026-12-16 |

---

## 1. Actors

An **actor** is something that *initiates work*. A thing that is acted upon — a delivery, an
obligation, a vehicle — is an entity, not an actor. Keeping that line clean is what stops a domain
model from turning into a bag of nouns with no permissions.

| Actor | Type | Home | Can | Cannot |
|---|---|---|---|---|
| **Platform administrator** | Human, outside tenancy | ORBIT | suspend tenants, run back-office / assisted onboarding (create a tenant and issue the first admin account), read audit events, force-close abuse, see platform health | read tenant business data — deliveries, vehicles, drivers, customers, obligation amounts |
| **Tenant administrator** | Human, in tenant | Tenant | sign up a new company (self-service), complete the company onboarding profile, manage users and roles, register vehicles/drivers, issue device credentials, create and revoke collaboration grants | act outside its own tenant |
| **Dispatcher** | Human, in tenant | Tenant | create and cancel deliveries, assign vehicles, offer and accept subcontracts, raise disputes | manage tenant users or credentials |
| **Collaborating dispatcher** | Human, in tenant, acting cross-tenant | Tenant B | within a grant: read grant-scoped delivery data, assign own vehicle, submit proof of delivery | see A's fleet, other deliveries, customers, or obligations beyond that one delivery |
| **Vehicle device** | Machine | Tenant | publish location and status events for its own vehicle only | read deliveries, read other vehicles, act on any other resource |
| **Vehicle simulator** | Machine, test harness | Tenant | impersonate N devices for load and failure testing | anything a device cannot do |

**Not actors, deliberately:**

- **Driver** — in v1 a driver is a *record* (name, licence, phone) attached to a vehicle, not a
  principal. No login, no permissions, no session. A driver app is out of scope; if it arrives later
  it becomes an actor with its own credential and its own scoped permissions.
- **End customer** — Company A's customer, invisible to ORBIT. Their details exist only as delivery
  attributes, visible inside a grant.
- **Schedulers and workers** — internal. They act as `system` in the audit log.

**The cross-tenant rule, stated once:** *identity* and *authorization* are separate. A collaborating
dispatcher's identity is a user in tenant B. Their authorization for a specific delivery comes from
an active grant issued by A. So every cross-tenant request is authorized by **(home-tenant user) +
(grant)** — never by the user alone. Revoking the grant removes the authorization and leaves the
identity intact. Getting this wrong is how tenant isolation silently breaks.

### Grant scope — the field allow-list (D-18, D-19)

| Field / action | B gets | Note |
|---|---|---|
| Delivery ID, agreed price, time window | yes | |
| Pickup address, dropoff address | yes | |
| Pickup and dropoff contact name + phone | yes | real number in v1; proxy masking is v2 |
| Package description, weight, volume, count, handling notes | yes | B must plan a vehicle |
| Declared value | **no** | commercial information, not needed to carry |
| A's price to its customer, A's margin | **no** | the thing that must never leak |
| A's customer record, other deliveries, fleet, drivers | **no** | |
| A's obligations, disputes, users, billing | **no** | except this delivery's single obligation |
| Actions: assign own vehicle, mark picked up, submit POD | yes | only these transitions |
| Actions: edit the delivery, reassign, cancel | **no** | B performs transitions; it does not edit the record |
| A's view of B: company, contact, vehicle identity, live location for this delivery | yes | scoping is bidirectional |

Access ends when the delivery reaches a terminal state — not on a timer.

---

## 2. Top use cases

Every use case below ends in an **observable state change**. If a flow has no state change, it is a
read, not a use case.

| ID | Use case | Primary actor | Ends when / notable rule |
|---|---|---|---|
| UC-01 | Sign up a tenant (self-service) | Founder (first tenant admin) | Pending workspace and invited admin created with a short signup form; email verification activates both and the admin can sign in; audited |
| UC-02 | Manage users and roles | Tenant admin | Role assigned: `tenant_admin`, `dispatcher`, `read_only` |
| UC-03 | Register vehicle, driver, device credential | Tenant admin | Plate unique per tenant; credential bound to exactly one vehicle |
| UC-04 | Create a delivery | Dispatcher (A) | Delivery is `OPEN`; pickup, dropoff, window, consignee contact recorded |
| UC-05 | Offer a delivery to another tenant | Dispatcher (A) | Offer exists with fixed price and expiry. **No money, no obligation yet** |
| UC-06 | Accept a subcontract | Dispatcher (B) | Grant issued **and** `PaymentObligation` created in `EXPECTED`; both audited in one logical step |
| UC-07 | Assign a vehicle | Dispatcher (B) | Vehicle is exclusively `ASSIGNED`. The loser of a race gets `409` and must re-read |
| UC-08 | Track the fleet live | Dispatcher | Client is receiving state updates over a stream, not polling |
| UC-09 | Publish location events | Vehicle device | Event is durably accepted. Latest state is a *fold* over events, never a mutation |
| UC-10 | Reconnect and backfill | Vehicle device | Backlog accepted; latest state reflects highest event time, not arrival order |
| UC-11 | Submit proof of delivery | Dispatcher (B) | Obligation → `DUE`. Accepted even if the grant was revoked *after* completion (D-11) |
| UC-12 | Claim payment | Dispatcher (A) | `PAYMENT_CLAIMED` for the full obligation amount, with reference; a short claim is rejected. ORBIT asserts nothing about money moving |
| UC-13 | Confirm receipt | Dispatcher (B) | `SETTLED`. Only the payee may do this (BR-08) |
| UC-14 | Raise a dispute | Either party | `DISPUTED`. Delivery class only inside the window; payment class any time (BR-09) |
| UC-15 | Resolve a dispute | Either party, both must consent | `RESOLVED_PAYABLE` or `RESOLVED_WAIVED`; one-sided agreement is not enough (D-08) |
| UC-16 | Revoke a grant mid-flight | Dispatcher (A) | New work blocked; in-flight delivery keeps minimum scopes until terminal (D-10) |
| UC-17 | Cancel a delivery | Dispatcher (A) | Before POD → obligation `CANCELLED`, plus a `CANCELLATION_FEE` if B had already assigned a vehicle under a grant (no fee for A's own vehicle). After POD → refused (D-07, D-17) |
| UC-18 | Suspend a tenant | Platform admin | All credentials and grants revoked immediately; data retained, not deleted |
| UC-19 | Accept a delivery early | Dispatcher (A) | `COMPLETED` before 72 h. Final; closes the delivery-dispute right; refused while one is open (FR-42) |
| UC-20 | Onboard a tenant (assisted / back-office) | Platform admin | Tenant exists with country + currency; first tenant-admin account issued with a one-time activation secret; audited |

Two flows deserve a note because they are where the design earns its keep:

- **UC-11 vs UC-16.** A revoke and a POD can arrive seconds apart, in either order, on different
  services. The rule that makes this safe: POD is judged by *when the work completed*, not by the
  grant's state at processing time.
- **UC-07** is the only place where two humans can destroy each other's work with a double click.
  It needs a real concurrency answer, not a `SELECT` followed by an `UPDATE`.

---

## 3. Functional requirements

Format: `FR-nn | requirement | actor | priority (M/S/C)` — Must / Should / Could.

Two examples of the right level of detail (replace or keep):

| ID | Requirement | Actor | Priority |
|---|---|---|---|
| FR-01 | A tenant can register vehicles with a unique plate per tenant | Tenant admin | M |
| FR-02 | A delivery can be offered to another tenant with a fixed price; acceptance creates a `PaymentObligation` in `EXPECTED` | Tenant admin | M |

Priority: **M** = must ship in v1 · **S** = should · **C** = could (only if v1 lands early).

**Identity and tenancy**

| ID | Requirement | Priority |
|---|---|---|
| FR-01 | Platform admin can suspend tenants and run the assisted/back-office onboarding path | M |
| FR-02 | Every request is authenticated and evaluated in exactly one tenant context | M |
| FR-03 | Role-based authorization: `tenant_admin`, `dispatcher`, `read_only` | M |
| FR-04 | Platform admin can read tenant metadata and audit events, never business records | M |
| FR-05 | Device credentials are scoped to one vehicle and cannot read business data | M |
| FR-43 | Self-service signup collects work email, password, company name, country (NGN fixed), optional editable workspace slug and terms acceptance; creates a `pending_verification` tenant and invited admin, and records terms acceptance time and version | M |
| FR-44 | A single-use, hashed, 24 h email verification token is sent through the configured mail provider; verifying it activates the tenant and first admin, and the admin signs in normally | M |
| FR-45 | Verification email can be resent after a 60 s cooldown, at most 5 times per user per 24 h; a new token invalidates the previous one; responses do not reveal whether an account exists | M |
| FR-46 | Unverified signups untouched for 7 days expire and release their workspace slug; signup/resend endpoints are rate limited per client IP | M |
| FR-47 | After activation the tenant admin completes company and admin profile progressively (required fields plus optional fleet size band and legal name) and reads a derived getting-started checklist | M |

**Fleet**

| ID | Requirement | Priority |
|---|---|---|
| FR-06 | Register vehicles — plate unique per tenant, type, capacity | M |
| FR-07 | Register drivers and attach them to a vehicle | M |
| FR-08 | Vehicle status: `available`, `assigned`, `offline`, `maintenance` | M |
| FR-09 | List and view vehicles and drivers within the tenant only | M |

**Deliveries**

| ID | Requirement | Priority |
|---|---|---|
| FR-10 | Create a delivery with pickup, dropoff, window, consignee contact, declared value | M |
| FR-11 | Enforce the delivery state machine; reject illegal transitions | M |
| FR-12 | Cancel before POD, moving the obligation to `CANCELLED`; create a `CANCELLATION_FEE` obligation if B had already assigned a vehicle under the grant (never for A's own vehicle); withdraw any open offer on it in the same transaction | M |
| FR-13 | Refuse cancellation after POD | M |
| FR-14 | Record a full delivery timeline: every state change, by whom, when | M |
| FR-15 | Query deliveries by status, window and tenant | S |
| FR-16 | Reassign a delivery to another vehicle, preserving history | S |

**Collaboration**

| ID | Requirement | Priority |
|---|---|---|
| FR-17 | Issue a grant A→B scoped to one delivery, with an expiry | M |
| FR-18 | Enforce field-level scoping — B reads only the grant allow-list, built as an explicit projection | M |
| FR-19 | Revoke a grant: block new work, shrink in-flight access (drain); access always ends at the delivery's terminal state | M |
| FR-20 | Reject any attempt to delegate a grant to a third tenant | M |
| FR-21 | Audit every grant lifecycle transition | M |

**Dispatch**

| ID | Requirement | Priority |
|---|---|---|
| FR-22 | Assign an available vehicle exclusively; reject if already assigned | M |
| FR-23 | Guarantee exactly one winner under concurrent assignment of one vehicle | M |
| FR-24 | Offer a delivery at a fixed price with an expiry | M |
| FR-25 | Accept or decline an offer; acceptance is idempotent | M |

**Location**

| ID | Requirement | Priority |
|---|---|---|
| FR-26 | Ingest location events at up to 1 Hz per vehicle | M |
| FR-27 | Maintain latest-known state per vehicle, derived from events | M |
| FR-28 | Accept late and out-of-order events without regressing latest state | M |
| FR-29 | Backfill after a reconnect, without double-counting | S |
| FR-30 | Serve current fleet state to clients as a stream | S |

**Money (bookkeeping + disputes)**

| ID | Requirement | Priority |
|---|---|---|
| FR-31 | Acceptance creates an obligation in `EXPECTED` with a `Money` amount and currency | M |
| FR-32 | Proof of delivery moves the obligation to `DUE` | M |
| FR-33 | Payer records a payment claim for the **full obligation amount**, with reference; a short claim is rejected (D-31) | M |
| FR-34 | Only the payee may mark an obligation `SETTLED` | M |
| FR-35 | Raise a dispute with a class (`delivery` / `payment`) and a reason | M |
| FR-36 | Close a dispute only on bilateral agreement | M |
| FR-37 | Derive obligation status from an append-only event log | M |
| FR-38 | Compute `OVERDUE` at read time | S |

**Operations**

| ID | Requirement | Priority |
|---|---|---|
| FR-39 | Health and readiness endpoints on every service | M |
| FR-40 | Emit metrics and traces from every service | M |
| FR-41 | Structured logs carrying a correlation ID across services | M |

**Delivery acceptance** (added after the lifecycle drawing)

| ID | Requirement | Priority |
|---|---|---|
| FR-42 | Dispatcher (A) may **accept the delivery explicitly** before the window closes: reaches `COMPLETED`, is final, and closes the right to dispute the delivery. Refused while a delivery dispute is open | M |

---

## 4. Non-functional requirements

Format: `NFR-nn | quality attribute | measurable target | how we would verify it`.

Anything not measurable is a slogan, not a requirement. Example:

| ID | Attribute | Target | Verification |
|---|---|---|---|
| NFR-01 | Location ingest throughput | 5,000 vehicles @ 1 Hz sustained, p99 ingest latency < 200 ms | k6 simulator + Grafana |
| NFR-02 | Tenant isolation | zero cross-tenant reads under a negative test suite | automated authz tests |

Every NFR has a number and a way to check it. An NFR without a verification method is a slogan.

| ID | Quality attribute | Target | Verification |
|---|---|---|---|
| NFR-01 | Location ingest throughput | 5,000 vehicles at 1 Hz sustained for 30 min, no accepted event dropped | k6 simulator + broker lag metrics |
| NFR-02 | Ingest freshness | p99 from accepted event to visible in latest state < 500 ms at 5k evt/s | trace timings |
| NFR-03 | Burst tolerance | 10× steady rate for 60 s absorbed by backpressure, not dropped | k6 burst profile |
| NFR-04 | API latency | reads p95 < 300 ms, p99 < 800 ms at 200 rps | k6 |
| NFR-05 | Dispatch correctness | 100 concurrent dispatchers, 1 vehicle → exactly 1 success, 99 clean `409`s | integration test |
| NFR-06 | Tenant isolation | 0 cross-tenant reads or writes across ≥50 negative tests, including expired grants | automated authz suite |
| NFR-07 | Durability of accepted events | a single broker or consumer crash loses no accepted event | chaos test |
| NFR-08 | Idempotency | duplicate submissions produce exactly 1 delivery / obligation / assignment | property test |
| NFR-09 | Recovery time | kill one service instance → traffic served by a survivor in < 30 s, no data loss | chaos test |
| NFR-10 | Auditability | 100% of grant and obligation transitions recoverable with actor and timestamp | audit query |
| NFR-11 | Observability | any request traceable end-to-end by correlation ID | trace check in Grafana |
| NFR-12 | Footprint and cost | whole stack runs on one laptop, `docker compose up`, < 16 GB RAM | measured |
| NFR-13 | Security | no secrets in the repo; authorization enforced server-side on every route | CI secret scan + route test |

NFR-01 and NFR-03 are the ones that will decide your architecture. 5,000 events per second is not
"five thousand requests" — it is a firehose that must never block a user request and must survive a
consumer restart. If you design for 50 vehicles, you will not discover the real problems. Design for
5,000, and test with the simulator.

---

## 5. Scope and non-goals

`TODO` — be ruthless. Every item here is a thing you are choosing *not* to build, and each needs a
one-line reason.

Out by decision:

- custody, escrow, wallets, ledger postings, payouts, PSP integration, KYC, tax (D-05)
- multi-currency and FX — one configured currency behind a `Money` seam (D-12)
- transitive subcontracting — B may not delegate to C (D-13)
- hard revocation that aborts work already accepted (D-10)
- dispute evidence file uploads (needs object storage; v2)
- a customer-facing frontend in v1

Not decided yet — leave open, do not build: cross-region deployment, driver mobile app,
route optimisation, real-time ETA prediction.

---

## 6. Open questions

**None.** Requirements closed on 2026-12-12. Every question raised during discovery is now either a
numbered decision in §0 or a limitation accepted on purpose in §8.

New questions get an ID and an owner. They do not get to live in a chat thread.

---

## 7. Business rules — proposed, confirm or refine

| ID | Rule |
|---|---|
| BR-01 | Every logistics company is an independent tenant |
| BR-02 | Tenant resources are private by default |
| BR-03 | Every request is authorized within a tenant context |
| BR-04 | Cross-tenant collaboration requires explicit authorization |
| BR-05 | Collaboration permissions can be revoked |
| BR-06 | Collaboration activities are auditable |
| BR-07 | One tenant's failure must not compromise another tenant's data isolation |
| BR-08 | Only the payee may mark an obligation `SETTLED` — a payer's claim is a claim, not a fact |
| BR-09 | A delivery dispute expires with the dispute window; a non-payment dispute never expires |
| BR-10 | Revocation never retroactively invalidates work already performed |
| BR-11 | A collaboration grant cannot be delegated to a third tenant |
| BR-12 | Silence within the dispute window is acceptance of the delivery |
| BR-13 | A grant's authorization ends automatically when the delivery reaches a terminal state |
| BR-14 | A tenant never sees another tenant's pricing, margin or customer records |
| BR-15 | A self-service workspace stays `pending_verification` and cannot sign in until its first admin verifies the email; terms acceptance time and version are recorded |
| BR-16 | Only one verification token is usable per user at a time; issuing a new one invalidates the old one; a token is single-use and expires after 24 h |
| BR-17 | An unverified self-service workspace expires after 7 days without a resend and releases its slug |
| BR-18 | The getting-started checklist is derived from the tenant's real rows, never stored as a checklist form |

`TODO` — challenge these. Add the ones the money layer needs that are still missing, and delete any
you don't believe.

---

## 8. Known limitations (v1)

Accepted deliberately. Each one goes in the README and at least one gets demonstrated live — a
limitation you understood and showed is more credible than a system pretending to have none.

| Limitation | Why we accept it |
|---|---|
| A bilaterally deadlocked obligation stays `DISPUTED` forever (D-14) | Arbitration would make ORBIT an adjudicator, with the liability and workflow that implies |
| `OVERDUE` and the dispute-window close are computed at read time (D-09) | No scheduler, no missed ticks, no stale rows; revisit only if automatic reminders are needed |
| Revocation is eventually consistent across services (D-10) | Atomic revocation is impossible; sensitive writes re-check at write time |
| No FX, one currency (D-12) | With no rail there is no authoritative rate, so conversion would be unfalsifiable |
| Consignee phone numbers are real, not proxied | Proxy masking needs a telephony provider; v2 |
| A payer who never inspects the delivery loses the right to dispute quality after 72 h (D-16) | The window is what gives the subcontractor certainty: it is an acceptance window, not a complaint window |
| Public demo runs all five Go services in one Render free container with Aiven free data services (D-35) | No card-free always-on VM or five-service PaaS exists; 512 MB / 0.1 CPU / 5 GB egress cannot host the canonical topology. The five-container Compose setup stays the architecture of record and is demonstrated locally |
| Public demo telemetry is capped (~1–2 events/s; short bursts on demand); 5k/s, 10× bursts and replay are proven locally only (D-35) | Render free gives 0.1 CPU, 512 MB and a 5 GB/month outbound budget; Aiven free Kafka allows 250 KiB/s. NFR-01/02/03 are verified in the local Compose environment |
| Free-tier demo has no SLA: Render sleeps without traffic and caps at 750 h/month; Aiven gives 1 GB Postgres / 20 connections and powers off idle services | Zero budget and no card accepted as a hard constraint; uptime pings, a connection-pool budget and a power-on runbook are accepted operational costs (ADR-0003) |
