# ADR-0001: Service decomposition for v1

- **Status:** Accepted — 2026-12-15; amended by ADR-0002 (2026-12-15)
- **Date:** 2026-12-15
- **Deciders:** Favour Opia

## Context

ORBIT is a multi-tenant logistics platform: a logistics company is an isolated tenant, and a
delivery owned by one company can be subcontracted to another through an explicitly granted,
field-limited permission (D-02, D-03, D-04, D-18). Version 1 keeps money as bookkeeping and
disputes only — no custody, no ledger (D-05) — with obligations whose status is replayed from an
append-only event log (D-06). Tenant isolation and auditability are requirements, not nice-to-haves
(NFR-06, NFR-10). The whole stack must run locally on one laptop under 16 GB of RAM with
`docker compose up`, at zero cost, built by one developer (NFR-12).

The system must serve two traffic shapes that behave nothing alike:

- **Commands from people.** Platform admins, tenant admins and dispatchers create deliveries,
  offer them, accept them, assign vehicles and move money obligations. Volume is modest (target
  200 requests per second, NFR-04), but every request needs identity, tenant scoping,
  authorisation and a direct answer. Some changes must be all-or-nothing: accepting a subcontract
  creates the grant and the payment obligation in one step (UC-06); cancelling a delivery after
  the subcontractor has assigned a truck cancels the original obligation and creates a
  cancellation fee (D-17, D-28).
- **Telemetry from vehicles.** Five thousand vehicles report position once a second, sustained,
  with 10× bursts for a minute (NFR-01, NFR-03), and events must not be lost on a consumer crash
  (NFR-07). Devices send and forget; they must never wait on a database, and their firehose
  must never make a dispatcher's request wait behind it. A late-arriving position must not
  overwrite a newer one.

The decision forced here is how many separately runnable processes to build, and where the
database and stream boundaries sit. Too few boundaries and the telemetry firehose competes with
human requests for the same process and the same failure domain. Too many and the invariants
that make ORBIT correct — grant and obligation, cancellation and fee — become distributed
transactions before the product works, and the operation count stops fitting one laptop.

## Options considered

| Option | Shape | Pros | Cons |
|---|---|---|---|
| **A** | Four containers — API edge, Core, telemetry ingest, position projector — plus one PostgreSQL and one broker (chosen) | Separates human commands from the device firehose; commands stay transactional in one place; telemetry gets a durable buffer and an independently restartable projector; fits one laptop | Four processes plus a broker and a database to run and observe; reads take an extra hop through Core; shared database is shared infrastructure |
| **B** | One deployable — a modular monolith containing the API, domain logic, telemetry handler and projector in a single binary, with one database and no broker | Simplest to start, debug and deploy; one transaction boundary everywhere; fewest moving parts | A telemetry burst and a user request share CPU, memory and blast radius; writing 5,000 events/s straight to Postgres makes the database the shock absorber; a projector bug or restart takes the whole system down; no replay boundary |
| **C** | One service per domain — tenants, fleet, deliveries, dispatch, obligations, disputes, telemetry, presence — each with its own database | Maximum independence and isolation; each domain can scale and ship on its own | Turns grant + obligation and cancellation + fee into sagas; multiplies databases, authorisation checks and containers far beyond one laptop and one developer; complexity arrives before any measured need |

## Decision

We will run version 1 as four containers — API edge, Core, telemetry ingest, and position
projector — backed by one PostgreSQL cluster and one Kafka-API broker (Redpanda locally). One
database holds two schemas, each with a single writer: Core writes the core tables, the position
projector writes the position table, and only those two containers touch the database. The API
edge never talks to the database directly; it reads and writes through Core. The broker carries
telemetry only in v1, partitioned by vehicle; domain events arrive later through an outbox in
Core (D-20 to D-23).

### What each container is for

| Container | Responsibility | Why this boundary |
|---|---|---|
| **API edge** | The only door for humans (D-22): terminates HTTPS/REST, establishes identity and tenant context, holds live SSE connections to screens, and forwards commands/queries to Core | The only part that faces the browser. It scales with connected users, not with vehicles. It holds no business rules and no database access, so tenant scoping cannot drift into a second implementation |
| **Core** | Tenants, users, vehicles, deliveries, offers, grants, obligations, disputes and audit — and every read that needs authorisation. The only writer of core tables | The place where invariants must hold together. Grant + obligation on offer acceptance, cancellation + fee, offer withdrawal and delivery cancellation are each one PostgreSQL transaction. Splitting this earlier would buy independence at the cost of correctness |
| **Telemetry ingest** | The only door for vehicle devices: checks the device credential, attributes each event to its tenant and vehicle, durably accepts it and publishes it to the broker | Absorbs 5,000 events per second and bursts without a human request waiting. It writes no application tables, so the firehose meets the database only through the broker and the projector |
| **Position projector** | Consumes telemetry from the broker and maintains the last known position per vehicle in the position table. The only writer of that table | Turns a stream into a read model. Keeping it separate lets late events be dropped by event timestamp instead of overwriting newer state, and lets the projector crash and resume from its broker position without losing accepted events |
| **PostgreSQL** | One cluster, two schemas: Core-owned tables and the projector-owned position table | One backup, one transaction boundary for Core, one thing to run. Two writers across two schemas — never two writers in one schema (D-23) |
| **Broker (Redpanda)** | Durable, partitioned telemetry stream keyed by vehicle | A shock absorber between devices and the database, and the ordering and replay boundary for telemetry. Carries no domain events in v1 (D-21) |

## Consequences

- **Positive:**
  - Human requests and the telemetry firehose fail and scale independently. A stuck projector or a
    10× burst on ingest does not put dispatch requests behind it.
  - Command-side invariants stay simple: Core's all-or-nothing changes are ordinary database
    transactions, with no saga needed in v1.
  - Telemetry is durable before it reaches the database. The projector is rebuildable from the
    broker, and late or out-of-order positions are handled by timestamp, not luck.
  - Tenant authorisation has one enforcement point on the data path (Core). The edge handles
    identity and the connection; it cannot bypass Core to query data.
  - The footprint fits the stated constraint: four Go processes, PostgreSQL and one broker on
    one laptop (NFR-12).
- **Negative:**
  - Four deployables, a broker and a database are more to configure, log, monitor and health
    check than one binary. Compose files and runbooks are now part of the deliverable.
  - Every edge read costs a network hop through Core. That is the deliberate price for having
    one implementation of tenant scoping and authorisation.
  - One database is a shared dependency even though schemas are not shared. Schema ownership is
    enforced by discipline and database permissions, not by physical separation.
  - Redpanda is operationally heavier than a plain database table for one stream. We accept it
    for buffering, per-vehicle ordering and replay.
  - The edge subscribes to the broker for live positions while reading history through Core, so
    screens stitch two paths together. Reconnect and backpressure logic belong to the edge.
  - No domain events travel on the broker in v1 (D-21); notifications that later want to cross
    containers wait for the outbox phase. The broker's partition and retention settings must be
    tuned for telemetry now, not for an event catalogue later.
  - This is deliberately not a service per domain. The decomposition boundary follows traffic
    shape and transaction needs, not the domain model.
- **Revisit if:**
  - Telemetry ingest or the projector saturates a single host and needs to scale independently,
    or the broker's partition count must grow beyond what one laptop can run.
  - Core's single write schema becomes a measured bottleneck, or one domain (for example
    obligations or disputes) needs its own release cadence, data store or compliance boundary.
  - A second developer or team takes ownership of part of the system and independent deploys
    start to matter more than shared transactions.
  - The one-laptop constraint is dropped and the system moves to a hosted, multi-tenant
    deployment where per-tenant databases or regional isolation become required.
  - The broker or projector proves unnecessary once real measurements exist — for example if
    ingest volume never approaches NFR-01 and the single-deployable option meets NFR-12 with
    simpler operation.

## Alternatives rejected — and why

**Option B — one deployable, modular monolith.** Rejected because the two traffic shapes have
opposite failure and scaling profiles and we want a measured boundary between them before
optimising for fewer processes. A single binary forces a device burst and a dispatcher request
to share the same process budget and the same crash domain, and without a broker a consumer
restart has nowhere to resume from. We still kept the command side monolithic on purpose: Core
holds grants, obligations, disputes and audit together because their invariants belong in one
transaction. The four containers pay for separation only where the workload differs, not for
every noun in the domain.

**Option C — one service per domain, each with its own database.** Rejected because ORBIT's
strongest rules cross domain nouns inside a single transaction: accepting a subcontract writes
the grant and the obligation together (UC-06), and cancelling after the subcontractor commits a
truck cancels the original obligation while creating a fee (D-17, D-28). A service per domain
would turn those into sagas, compensating actions and eventual consistency on day one, and it
would multiply databases and auth checks far past what one developer can operate on one laptop
under NFR-12. The domain boundaries still exist as modules inside Core; they earn their own
containers only when a measured reason appears — the trigger recorded under Revisit if.
