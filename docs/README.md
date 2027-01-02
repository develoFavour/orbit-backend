# ORBIT — Engineering Notebook

**ORBIT** — a multi-tenant Logistics-as-a-Service platform for coordinating fleets, processing
location streams, managing deliveries and resolving operational disruptions.

Zero budget. The canonical stack runs locally; the public demo uses card-free free tiers (ADR-0003). Go for all services.

This folder holds the *thinking*: requirements, decisions, diagrams, and the record of what was
learned. The code comes after Phase 0, not before.

---

## How we work

These rules came out of the design conversation and they are the contract, not decoration.

| Rule | What it means in practice |
|---|---|
| **Guided, not generated** | The architecture is yours. I explain, question, and challenge. I do not hand you a finished design or a finished implementation. |
| **Deep pace** | We understand *why* before *how*. If a trade-off can't be articulated, the work isn't done. |
| **You draw the diagrams** | Every diagram is drawn by you in draw.io. I review screenshots and find the mistakes. *Exception agreed for Level 2: I drew the first draft — you own the corrections, the redraw, and the ADR.* |
| **Exercises before code** | Each concept starts with a problem, then options, then a decision, then an attempt by you, then review. |
| **Decisions get written down** | Every architectural decision becomes an ADR. If it isn't written, it didn't happen. |
| **Break it deliberately** | A feature isn't understood until you've killed the service, dropped the connection, or replayed the message. |
| **Plain words before codes** | No acronym, ID or piece of jargon is used before it is explained in one plain sentence. `FR-37` must arrive as "the obligation's status is replayed from its event log", not as a number to look up. |
| **Explain-back gate** | A step is not finished when the diagram is drawn or the doc is written. It is finished when you can restate it in your own words, unaided. Understanding is the deliverable. |

> **Gate log.** 2026-12-14 — Level 2 (containers) and the delivery lifecycle were accepted without an explain-back, at your instruction ("Proceed"). Recorded as an open gap: the two-lane argument, the "edge never touches the database" trade-off, and the lifecycle transitions have not been restated in your own words. The gap closes only by answering the drill. 2026-12-15 — decisions D-20 to D-31 are confirmed (D-30's cancellation-fee term is 0 days, due immediately) and the diagrams no longer say *proposal*. The explain-back was **deferred, not passed**: you asked to come back to it as long as it does not block building. It does not block code, but the gap stays open — it blocks the stated goal of defending the architecture unaided, so it must be closed before the portfolio write-up and interview practice. Still unrestated: why a fee is born `DUE`, the two-lane argument, the "edge never touches the database" trade-off, and the lifecycle transitions. 2026-12-16 — deployment target agreed in plain-language discussion and recorded as ADR-0003 (Render free single container for the public demo, Aiven free data services, Vercel Hobby for the frontend, canonical five-container Compose local, Phase 1 spike as the gate). Explain-back was **deferred, not passed** on the same condition: it closes only by restating unaided, before portfolio write-up and interview practice. Unrestated: why there are two tiers, why the demo runs all five services in one container, why Render's 5 GB egress caps public telemetry, and why Fly.io is not a card-free primary. 2026-12-20 — M1 (identity and tenancy) implemented with tests. **M1 explain-back drill passed 2026-12-20:** you restated that tenant id must come from the server-verified session, not the path or body, and that trusting the request would let Tenant A read or change Tenant B's records; I added the RLS consequence — the second wall would be fed the same forged value and enforce the attacker's tenant. The ADR-0004/Phase 2 design decisions (opaque vs JWT, RLS as a second wall, Postgres-authoritative idempotency, obligation status as a view, assignment history, derived 72 h completion) remain **deferred, not passed**. 2026-12-20 — M2 (fleet) implemented on `feature/fleet-management`: migration `0003_fleet.sql` (vehicles, drivers, device credentials with RLS and one-active-credential index), fleet endpoints, idempotency wired for vehicle/driver/user/suspend mutations and refused explicitly on one-time-secret routes, suspension revokes credentials. **M2 explain-back drill pending (not passed):** why is `assigned` derived and not stored? 2026-12-21 - M3 (deliveries and assignments) implemented on `feature/deliveries-and-assignments`, stacked on the unmerged fleet branch: migration `0004_deliveries.sql`, delivery create/list/read/timeline, exclusive assign/release with reassignment history, fleet `assigned` now derived from an open assignment, and a real 100-way concurrency test (1 × 201, 99 × 409). **M3 explain-back drill pending (not passed):** why does a unique index beat `SELECT` then `INSERT`? The M2 drill remains pending, so neither branch may be merged yet. 2026-12-28 - M4 (collaboration: offers, grants, obligations, shared projection) implemented on `feature/offers-and-grants`: migration `0005_collaboration.sql` (offers, grants, obligations, append-only obligation events, grant-aware RLS on deliveries and assignments, cross-tenant audit insert policy), offer create/list/accept/decline/withdraw, grant read and soft-drain revoke, `/v1/shared/deliveries/{id}` allow-listed projection, cross-tenant vehicle assignment under an active grant, tenant suspension now revokes grants too. **M4 explain-back drill passed 2026-12-28:** you restated that `/v1/shared/...` is a different authorization rule and response contract, not a flag on the ordinary delivery endpoint, and that deny-by-default starts from an empty projection and exposes only explicitly allow-listed fields, so new delivery fields stay hidden unless deliberately added (with `declared_value_minor` excluded by default). The M2 and M3 gates remain open. 2026-12-28 - self-service onboarding implemented on `feature/self-service-onboarding`, stacked on the unmerged collaboration branch: migration `0006_self_service_onboarding.sql`, minimal public signup creating a `pending_verification` workspace and invited admin, single-use hashed 24 h email verification via Brevo (dev log mailer fallback), resend with 60 s cooldown / 5-per-day cap / old-token invalidation and a non-enumerating `202`, progressive onboarding profile and derived getting-started checklist, and hourly cleanup of unverified signups that releases slugs. Filters and RLS are tested against a non-superuser role, including `core.email_verifications`. **M4b explain-back drill passed 2026-12-28:** you restated that a self-service workspace stays inactive and unusable until the user proves control of the email by consuming the single-use token, and that resend invalidates the previous token so only the newest link works; you also restated that resend must not reveal whether an account exists because that would let attackers probe who signed up, enabling phishing and spam. Real Brevo delivery was tested the same day (Brevo recorded a delivered event), then the emailed token was consumed, the workspace activated, login succeeded, and the onboarding profile was updated idempotently. M4 and M4b were merged to `main` by fast-forward at the user's request on 2026-12-28 while the M2 and M3 gates remain open. 2027-01-02 — M5 (fulfilment and money) implemented on `feature/fulfilment-and-money`: migration `0007_money.sql` (`payment_claims` append-only with RLS, cancellation-fee term-zero check, `core.obligation_current` security-invoker view mapping raw `BORN`/`CLAIMED` to `EXPECTED`/`PAYMENT_CLAIMED` and deriving `due_at`/`overdue` at read time, party-restricted `obligation_trigger_at`, `grantee_open_assignment`, D-11 POD-after-revoke/expiry delivery policies and grantee assignment release), `POST /v1/deliveries/{deliveryID}/pod`, `GET /v1/obligations`, `GET /v1/obligations/{obligationID}`, `POST /v1/obligations/{obligationID}/claims`, `POST /v1/obligations/{obligationID}/confirm`, and `internal/core/money`. Tests cover POD guards, revocation and expiry boundaries under non-superuser RLS, derived due/overdue, the full claim and confirmation lifecycle with idempotency, database second walls and concurrent claim serialization. **M5 explain-back drill pending (not passed):** why is obligation status replayed instead of stored, and why is a fee born `DUE`? The M2, M3 and M5 gates remain open.

### The loop for every concept

1. **Understand the problem** — why does this problem exist at all?
2. **Explore the solutions** — what are the options and their trade-offs?
3. **Decide** — choose, and justify the choice.
4. **Implement** — you write it.
5. **Test** — normal behaviour and edge cases.
6. **Break it** — inject the failure on purpose.
7. **Review** — what actually happened, and was the design right?

### Daily rhythm (6–7 hrs)

| Activity | Time |
|---|---|
| Architecture and learning | 1.5 hrs |
| Implementation | 3 hrs |
| Testing and experimentation | 1 hr |
| Documentation and review | 1 hr |

Work in **weekly milestones**, with a review day. Do not rush a fixed timetable.

---

## Engineering rules

1. No paid services. Everything runs locally.
2. No blind copying. You must be able to explain every line you keep.
3. No premature Kubernetes. Earn the complexity.
4. No unnecessary services. Every service needs a reason to exist.
5. Every important decision gets a justification.
6. Tests are part of the deliverable, not an afterthought.
7. ADRs for decisions; README for how to run and verify the system.

---

## Roadmap

| # | Phase | Deliverable |
|---|---|---|
| 0 | System design and architecture | Design document + diagrams |
| 1 | Environment and foundations | Go module layout, Docker Compose with **PostgreSQL only**, migrations, config, logging, Core skeleton with `/healthz` + tests; **deployment spike** on Render free + Aiven free (ADR-0003 gate) |
| 2 | Core services | Tenants, fleet, deliveries, offers/grants, obligations, disputes, audit — synchronous REST through the Go API edge, Postgres ACID transactions, tests, docs |
| 3 | Async work (RabbitMQ) | RabbitMQ + worker container, Core outbox + relay, **notifications** first; acks, retries, dead-letter queue |
| 4 | Cache and reliability (Redis) | Redis for idempotency keys, rate-limit counters, Core read cache; timeouts, graceful shutdown, retry policy |
| 5 | Telemetry and events (Redpanda/Kafka) | Redpanda telemetry firehose at 5k/s, telemetry ingest, position projector, Redis latest-position projection, SSE live streams, replay/ordering/backfill, PostGIS proximity, operational events via outbox |
| 6 | Observability and performance | Prometheus, Grafana, OpenTelemetry, k6 load tests |
| 7 | Scale and deployment | Multiple instances, load balancing, deployment hardening, Kubernetes question |

The Next.js frontend (`orbit-fe`, D-32) comes after the backend. Redpanda is not wired in Phase 1;
NGINX is a Phase 7 deployment/scale concern, not a core container. See ADR-0002.

ORBIT is finished to a documented, demonstrable standard **before** FORGE. Projects share lessons;
they do not run in parallel.

---

## Where we are

**Phase 0, Step 1 — product discovery.** Done.
**Phase 0, Step 2 — requirements.** Closed 2026-12-12, extended to 2026-12-16: 35 decisions, 19 use
cases, 42 functional requirements, 13 NFRs, 14 business rules, 9 limitations accepted on purpose.
**Phase 0, Step 3 — diagrams.** Level 1 system context, Level 2 containers, delivery + offer
lifecycle and payment-obligation lifecycle are drawn, exported and written up in
`docs/diagrams/README.md`.
**Phase 0, Step 4 — ADR-0001 (service decomposition for v1).** Accepted 2026-12-15; amended by
ADR-0002 (messaging, cache and phase order). **Phase 0 is closed.**
**Deployment plan — ADR-0003 (deployment target and public demo).** Accepted 2026-12-16: two tiers
from one codebase — canonical five-container Compose locally, public demo on one Render free
container + Aiven free Postgres/Valkey/Kafka + Vercel Hobby, with a Phase 1 deployment spike as
the pass/fail gate.
**Phase 1 — environment and foundations.** Complete 2026-12-20. Repository initialized, Go module,
Compose with PostgreSQL only (host port 54320 — native PostgreSQL 18 owns 5432 on this laptop),
environment config, structured logging, bounded PostgreSQL pool, embedded migration runner with
`0001_init.sql`, Core HTTP skeleton with `/healthz`, `/readyz`, JSON errors, request IDs, access logs,
panic recovery and graceful shutdown, unit + PostgreSQL integration tests, GitHub Actions CI, demo
packaging (`cmd/orbit-demo` + distroless image). **Deployment spike PASS 2026-12-20** (ADR-0003 gate):
live on Render free `orbit-demo` + Aiven free PostgreSQL/Valkey/Kafka; process ran 3 d 22 h 58 m with
11,397 Valkey and 11,397 Kafka heartbeat successes and 0 failures; 20 evt/s test used 0.59% of one
core and peaked at 24.6 MB RSS; redeploy during polling lost 0/76 `/readyz` probes; SSE cost
137–141 bytes/event → 0.36 GB/month at 1 evt/s against the 5 GB budget; the literal 24 h single SSE
connection was not achieved (stream EOF after 1 h 14 m on Render's proxy — recorded as a deviation and
a Phase 5 design input). Full log: `docs/spikes/phase1-deployment-spike.md`.

**Phase 2 — Core services.** Design merged to `main` (`48e67c7`). Draft in
`docs/design/phase2-core-design.md`: scope, plain-words domain model, use case → endpoint map, draft
`core` schema, state machines, the four concurrency invariants, milestones M1–M6, test plan.
**ADR-0004 accepted 2026-12-20:** opaque bearer sessions stored hashed in PostgreSQL (12 h sliding),
not JWT — revocation is immediate for suspension, logout and role changes, and the same lookup supplies
the tenant id for row-level security (Q-02, accepted). Also settled: Postgres-authoritative idempotency
keys (Q-03), obligation status as a view over the append-only log (Q-04), assignment history as a table
with a unique partial index (Q-05), 72 h completion derived at read time (Q-06). Level 2 containers
redrawn in `containers.drawio` with worker, RabbitMQ and Redis (Q-07); PNG re-export pending.
Phase 2 data-model diagram (18 tables + relations) in `docs/diagrams/data-model-phase2.drawio`
(PNG export pending; relationship notes in `docs/diagrams/README.md`).
**M1 (identity and tenancy) merged to `main` at `95d0637`** (branch `feature/identity-and-tenancy`):
migration `0002_identity.sql` (identity tables, append-only audit, idempotency keys, RLS policies),
argon2id passwords, opaque bearer sessions (12 h sliding, role read live), one-time activation secret
for the first tenant admin, platform login/onboard/suspend/audit, tenant user management, explicit
`tenant_id` filters plus RLS tests, bootstrap platform admin from env. **M1 explain-back drill
passed 2026-12-20.**
**M2 (fleet) merged to `main` at `397aab9`, explain-back pending:** migration
`0003_fleet.sql` (vehicles, drivers, device credentials, RLS with no platform bypass, plate unique
per tenant case-insensitively, one active credential per vehicle), fleet endpoints, derived vehicle
state, `Idempotency-Key` wired for vehicle/driver/user/suspend mutations and explicitly refused on
one-time-secret routes, suspension revokes credentials.
**M3 (deliveries and assignments) merged to `main` at `397aab9`, explain-back pending:** migration `0004_deliveries.sql` (deliveries, assignment
history, two partial unique indexes, RLS with no platform bypass), delivery create/list/read/timeline,
exclusive assign/release with reassignment history, fleet `assigned` and `effective_status` now
derived from an open assignment, `Idempotency-Key` on delivery create and assignment create/release,
and a real 100-way concurrency test (exactly 1 × 201, 99 × 409). The Postman collection includes the
new folder. Local runs now load `.env` automatically (real environment variables still win). Merged
at the user's instruction while the explain-back gates remain open (not passed):
- M2 gate: "Why is `assigned` derived and not stored?"
- M3 gate: "Why does a unique index beat `SELECT` then `INSERT`?"
**M4 (collaboration) merged to `main` by fast-forward at `3244484` on 2026-12-28, explain-back
passed 2026-12-28:** migration `0005_collaboration.sql` (offers, grants, obligations, append-only
`obligation_events`, immutable-column triggers, composite foreign keys tying offers, grants and
obligations to the delivery owner and parties, `assignments.grant_id`, grant-aware RLS on deliveries
and assignments, cross-tenant audit insert policy), offer create/list/accept/decline/withdraw with
`Idempotency-Key`, atomic accept creating grant + obligation + `BORN` event + audit rows (201 first
time, 200 repeat), grant read and soft-drain revoke, `/v1/shared/deliveries/{id}` projection built
from a fixed allow-list map with `declared_value_minor` excluded by default, cross-tenant vehicle
assignment under an active grant with owner visibility/reassignment/release, and tenant suspension
revoking grants as well as sessions and credentials. Collaboration tests cover lifecycle, 20-way
accept and accept-vs-withdraw races, projection allow-list/deny-by-default, revocation/expiry/
terminal delivery, assignment and revoke races, suspension, and negative non-superuser RLS checks.
- M4 gate (passed 2026-12-28): the shared projection is a separate route because it has its own
  authorization rule and response contract, not a flag on the delivery endpoint; deny-by-default
  means the projection starts empty and exposes only explicitly allow-listed fields, so new delivery
  fields stay hidden unless deliberately added, with `declared_value_minor` excluded by default.
**Self-service onboarding merged to `main` by fast-forward at `3244484` on 2026-12-28,
explain-back passed 2026-12-28:** migration `0006_self_service_onboarding.sql` (`pending_verification`
tenant status, profile/terms/verified columns, `users.full_name` and `email_verified_at`,
`core.email_verifications` with hashed single-use tokens, one-active-token partial unique index
and RLS), `internal/mail` (Brevo HTTP mailer + dev log mailer), `internal/ratelimit` (in-memory
per-IP fixed window), and onboarding routes in `internal/core/identity`: public signup,
verify-email (token in JSON body), resend-verification, and authenticated `GET /v1/onboarding`
plus idempotent tenant-admin `PATCH /v1/onboarding/profile`. Pending tenants cannot sign in
(`403 TENANT_PENDING_VERIFICATION`), verification activates tenant + admin without opening a
session, resend supersedes the old token, and a startup + hourly sweep deletes untouched pending
signups after 7 days and releases their slugs. Onboarding tests cover the lifecycle, slug
generation and concurrent races, resend cooldown/cap/mail-failure recovery, cleanup, rate limits,
suspension and non-superuser RLS. Brevo env names: `ORBIT_BREVO_API_KEY`,
`ORBIT_EMAIL_FROM_ADDRESS`, `ORBIT_EMAIL_FROM_NAME`, `ORBIT_APP_URL`; production requires the key
and app URL and a verified sender domain.
- M4b gate (passed 2026-12-28): a signup workspace stays unusable until its single-use hashed token
  is consumed (proving control of the email); resend invalidates the old token so only the newest
  link works, and its response never reveals whether an account or workspace exists because that
  would let attackers enumerate signups for phishing and spam. Real Brevo delivery, verification,
  login and profile completion were tested together the same day.
**M5 (fulfilment and money) implemented on `feature/fulfilment-and-money`, explain-back pending:**
migration `0007_money.sql` (`payment_claims` append-only with RLS, cancellation-fee term-zero check,
`core.obligation_current` view with `security_invoker = true` mapping raw `BORN`/`CLAIMED` events to
derived `EXPECTED`/`PAYMENT_CLAIMED` status and deriving `due_at`/`overdue` with `now()` at read
time, party-restricted `obligation_trigger_at`, `grantee_open_assignment`, D-11 delivery
visibility/update policies for POD after revoke or expiry, and grantee assignment release),
`POST /v1/deliveries/{deliveryID}/pod` (B or A for its own assignment, `completed_at` guards,
revocation cutoff `completed_at <= coalesce(revoked_at, expires_at)`, delivery → `DELIVERED` with
`pod_at` set once, assignment closed, obligation `EXPECTED` → `DUE`), `GET /v1/obligations?role=payer|payee`,
`GET /v1/obligations/{obligationID}`, `POST /v1/obligations/{obligationID}/claims` (payer-only,
full amount with reference, `DUE`/`RESOLVED_PAYABLE` → `PAYMENT_CLAIMED`), and
`POST /v1/obligations/{obligationID}/confirm` (payee-only, idempotent `SETTLED`). Obligation
mutations serialize on `LockObligation` because immutable obligations have no UPDATE policy under
RLS. Tests cover the lifecycle, guards, idempotency, audit rows, list/detail isolation,
revocation and expiry boundaries, derived overdue, database walls and concurrent claims under a
non-superuser role. The M2, M3 and M5 explain-back gates remain open (not passed):
- M5 gate: "Why is obligation status replayed instead of stored? Why is a fee born `DUE`?"

No open design questions (the M2, M3 and M5 explain-back gaps are recorded above as deferred/pending,
not passed). Phase 0 and Phase 1 are closed; Phase 2 design precedes Phase 2 code.
