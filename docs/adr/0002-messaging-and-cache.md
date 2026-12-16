# ADR-0002: Messaging, cache and phase order

- **Status:** Accepted — 2026-12-15
- **Date:** 2026-12-15
- **Deciders:** Favour Opia
- **Amends:** ADR-0001 (container count, broker count, phase order)

## Context

ADR-0001 fixed the command side as four containers — API edge, Core, telemetry ingest, position
projector — with one PostgreSQL cluster and one Kafka-API broker (Redpanda), telemetry only (D-20,
D-21). That decision is still sound for correctness, but two things forced an amendment before any
code was written:

1. **The learning goal requires more of the stack.** The project is meant to build distributed
   systems skills: a work queue with acks, retries and dead letters (RabbitMQ), a fast derived
   lookup layer (Redis), and the telemetry log (Kafka/Redpanda) beside PostgreSQL as the source of
   truth. Those tools are not decoration; each must have a concrete ORBIT job.
2. **The documents disagreed.** `docs/tech/the-stack.md` taught WebSockets, NGINX at the edge and
   gRPC between services, and put RabbitMQ before Kafka. `docs/README.md` put Redpanda in Phase 3
   and left RabbitMQ/Redis out. D-22 chose SSE, ADR-0001 chose a Go API edge, and no ADR chose gRPC.

Naively adopting every technology at the start would create a worse problem: two brokers before
the synchronous domain exists, a position cache before any positions stream, and an operational
tax in Phase 1 that hides whether tenants, isolation and ACID transactions actually work.

## Decision

We will keep PostgreSQL as the single source of truth (D-23 unchanged), keep synchronous commands
on REST + Core transactions, and add the remaining tools in the order their jobs become real:

- **RabbitMQ is the work queue** and a fifth container, the **worker**, consumes jobs. RabbitMQ
  carries **asynchronous jobs only** — starting with **notifications**. Synchronous commands
  (assign vehicle, accept offer, cancel delivery) stay REST calls into Core because the caller needs
  an immediate answer or `409`. Core writes a job to an **outbox table in the same database
  transaction** as the business change; a relay publishes it to RabbitMQ. The worker acknowledges
  only after the side effect succeeds, retries with backoff, and failures land in a dead-letter
  queue.
- **Redis is a derived cache only**, never a source of truth. In Phase 4 it holds idempotency keys,
  rate-limit counters and a read cache for Core; in Phase 5 it holds the latest-position projection
  written by the position projector. Losing Redis degrades latency, not correctness; durable
  guarantees stay in PostgreSQL constraints and records.
- **Kafka (Redpanda) stays the event log** for the telemetry firehose and, later, operational events
  published through the Core outbox. Its authoritative obligation log remains in PostgreSQL (D-06);
  Kafka carries a published copy for distribution and replay.
- **Phase order** (the roadmap in `docs/README.md` is the source of truth):

| Phase | What lands |
|---|---|
| 1 | Repo + Go module layout, Docker Compose with **PostgreSQL only**, migrations, config, logging, one Core skeleton with `/healthz` + tests |
| 2 | Core synchronous domain — tenants, fleet, deliveries, offers/grants, obligations, disputes, audit — behind the Go **API edge** over REST, Postgres ACID transactions, tests, docs |
| 3 | **RabbitMQ** + worker container; Core outbox + relay; notifications first; acks, retries, dead-letter queue |
| 4 | **Redis** for idempotency keys, rate-limit counters, Core read cache; reliability hardening (timeouts, graceful shutdown, retry policy) |
| 5 | **Redpanda/Kafka** telemetry firehose at 5k/s: telemetry ingest, position projector, Redis latest-position projection, SSE live streams, replay/ordering/backfill, PostGIS proximity, operational events via outbox |
| 6 | Observability and performance: Prometheus, Grafana, OpenTelemetry, k6 |
| 7 | Scale and deployment: multiple instances, load balancing, deployment hardening, Kubernetes question |

Redpanda is not wired into Phase 1 Compose; it joins in Phase 5 with the telemetry lane. NGINX is
not a Phase 1–2 component — the API edge is a Go container, and NGINX (or another reverse proxy) is
a deployment/scale concern. Redis's latest-position projection waits for the telemetry stream in
Phase 5. The Next.js frontend in the separate `orbit-fe` repository (D-32) comes after the backend.

## Consequences

- **Positive:**
  - Phase 1 stays lean enough to prove tenant isolation, domain rules and ACID transactions before
    any broker or cache is running.
  - Each technology enters when a real ORBIT requirement needs it: RabbitMQ for retried work,
    Redis when repeated lookups or duplicate submissions hurt, Redpanda when the telemetry firehose
    arrives. Every one can be defended with a concrete job.
  - The outbox pattern is introduced once (Phase 3) and reused for Kafka operational events later,
    instead of inventing two publish paths.
  - RabbitMQ carries only async jobs and Kafka only facts, so the queue-vs-log distinction stays
    clean for interviews and for operation.
- **Negative:**
  - The final v1 stack has five containers plus two brokers, Redis and PostgreSQL. The laptop must
    hold them all, and deployment is harder than four containers — accepted and to be planned
    before Phase 1 code.
  - Notifications now require an outbox table, a relay and a worker before the feature is useful;
    that is deliberate because it teaches reliable publishing and idempotent consumption.
  - Redis's read-cache role needs a tenant-authorization rule (who reads the cache — edge or Core)
    before it is built; it cannot bypass D-19/D-23.
  - The phase plan deliberately delays telemetry and live positions; until Phase 5 there is no
    live map, even though the API edge is present in Phase 2.
- **Revisit if:**
  - Notifications stop being enough to justify RabbitMQ's operational cost, or one broker proves
    sufficient once the telemetry lane exists.
  - Redis loses its last non-rebuildable role or a Postgres index makes the cache unnecessary.
  - Deployment constraints make a second broker impossible on the free host; then the affected
    phase order is revisited before Phase 3, not after.
  - The frontend needs live updates before Phase 5 and pulls the telemetry lane earlier.

## Alternatives rejected — and why

**Adding RabbitMQ, Redis and Kafka in Phase 1.** Rejected because Phase 1 is for proving the
foundation: Go, PostgreSQL, transactions, migrations and config. Two brokers and a cache before the
first endpoint exists hide domain bugs behind infrastructure and make the laptop footprint heavier
for no teaching gain.

**Using RabbitMQ for synchronous commands.** Rejected because assignment races need an immediate
authoritative `409` from Core's transaction (UC-07). Queuing the command would add latency and force
async error mapping for no benefit. RabbitMQ is for work the caller does not wait for.

**Building Redis latest-position projection in Phase 4.** Rejected because no telemetry stream exists
before Phase 5, so the cache would have nothing to project. Redis still arrives in Phase 4 with
idempotency keys, rate-limit counters and a Core read cache; its position role moves to Phase 5.

**Keeping the-stack.md's WebSockets/NGINX/gRPC.** Rejected because they contradict accepted
decisions: D-22 chose SSE, ADR-0001 chose a Go API edge, and gRPC never had an ADR. Those notes are
corrected in `docs/tech/the-stack.md` rather than silently ignored.
