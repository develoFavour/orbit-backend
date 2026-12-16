# The ORBIT stack, explained

> This file exists because you said you have not used Kafka, RabbitMQ, OpenTelemetry or the rest.
> It is written so that you can defend every box in the architecture diagram — not recite what a
> tool is, but explain **what problem it removes, what it costs, and when you would not use it.**
>
> Read Part 1 first. The components only make sense once the distinctions are clear.
>
> *Aligned with ADR-0001 + ADR-0002 (2026-12-15) and ADR-0003 (2026-12-16): Go API edge, SSE not
> WebSockets, no gRPC or NGINX in the core, RabbitMQ in Phase 3, Redis in Phase 4, Redpanda/Kafka
> in Phase 5. The canonical five-container stack runs locally (Compose); the public demo runs on
> Render free + Aiven free + Vercel Hobby.*

---

## Part 1 — Six distinctions that carry the whole stack

Almost every interview question about these tools is secretly one of these six questions.

### 1. Queue vs Log — RabbitMQ vs Kafka

A **queue** is a to-do list. A message is handed to *one* worker, and when the worker acknowledges
it, the message is deleted. If the worker dies, the message is redelivered to someone else.
The queue's job is *work distribution*.

A **log** is an append-only record of facts. Messages are not handed out and deleted; they are
written to a partition and kept for days. Every consumer tracks its own position (an *offset*).
Ten different services can read the same event independently, and any of them can rewind and
replay history. The log's job is *event distribution and replay*.

That single difference explains the RabbitMQ/Kafka split in ORBIT:

- **RabbitMQ** for asynchronous jobs: "notify this tenant", "deliver this webhook", "generate this
  export". One worker must do it, retries must be per-message, and failures must land in a
  dead-letter queue. Synchronous commands such as "assign this delivery" stay in the
  request/response path because the caller needs an immediate answer or `409`.
- **Kafka** for a firehose of facts: "vehicle V1 was at (lat, lng) at time T". Thousands per
  second, many independent readers, and the ability to replay yesterday's stream to rebuild state.

*Interview sentence:* "RabbitMQ is a broker for work that must be done once and retried on failure;
Kafka is a durable log for facts that many consumers read and may need to replay."

### 2. Cache vs source of truth — Redis vs PostgreSQL

PostgreSQL is where the truth lives. If Postgres and Redis disagree, Postgres is right and Redis is
wrong. Redis holds copies that are fast to read and safe to lose.

The dangerous sentence is "we'll store it in Redis." Redis is in-memory; persistence is optional and
not the same guarantee as a transactional database. Use it for things you can rebuild: the latest
position of a vehicle, a rate-limit counter, a cached response.

*Interview sentence:* "Redis is a read-optimised projection; losing it costs latency, not correctness."

### 3. Push vs pull — SSE vs polling, Prometheus vs push

Two different directions of initiative:

- **Client pulls**: it asks every N seconds. Simple, stateless, wasteful, and always slightly stale.
- **Server pushes**: a connection stays open and the server sends updates. Fresh and efficient, but
  every open connection is state the server must hold, and scaling means routing the right update to
  the right connection.

ORBIT's live map is push — **SSE** (Server-Sent Events: one-way updates pushed from the API edge
to the browser over a long-lived HTTP connection) — because polling 5,000 vehicles is absurd.
Metrics are pull (Prometheus scrapes your `/metrics`) because it makes "is the target alive?" a
natural question and avoids the target having to know where the monitoring lives.

### 4. Metrics vs logs vs traces — three answers to three different questions

- **Metric**: *how much / how many / how fast*, aggregated over time. Cheap, numeric, great for
  alerts. "p99 latency is 800 ms."
- **Log**: *what happened in this one case*, with detail. Expensive at volume, essential for
  debugging a specific failure. "Payment claim 8f2c rejected: grant revoked at 14:02:03."
- **Trace**: *where did this one request spend its time, across services*. A tree of spans with a
  shared trace ID. "This request spent 12 ms in the gateway, 340 ms waiting on Postgres."

You need all three because they answer different questions. A metric tells you something is wrong; a
trace tells you where; a log tells you why.

### 5. Instrumentation vs storage — OpenTelemetry vs Jaeger/Grafana

**OpenTelemetry is not a monitoring system.** It is a *standard and a set of SDKs* for producing
telemetry in a vendor-neutral format, plus a collector that batches and routes it. It answers
"how do I emit this consistently from Go?"

Something else has to *store and display* it: Prometheus for metrics, Jaeger or Grafana Tempo for
traces, Loki for logs. Confusing the emitter with the backend is the most common OpenTelemetry
mistake.

### 6. Request/response vs stream — REST vs gRPC vs SSE

- **REST/JSON**: universal, debuggable with curl, fine for CRUD. Costs bytes and lacks a contract.
- **gRPC**: HTTP/2 + protobuf, generated clients, typed contracts, deadlines, and real streaming.
  Excellent service-to-service; awkward in a browser.
- **SSE**: a one-way long-lived HTTP connection where the server pushes updates to a browser. Right
  for live maps and status feeds, wrong for ordinary requests. WebSockets add two-way traffic we do
  not need in ORBIT.

ORBIT uses REST at the public edge and SSE from the API edge to the dashboard. gRPC is not adopted
in v1; internal calls stay REST until a measured need appears.

---

## Part 2 — The components, one at a time

Each entry: **what it is → the problem it removes → how ORBIT uses it → when not to → phase.**

### Go — the language
Compiled, statically typed, with goroutines and channels for concurrency. A single binary, no
runtime to install, predictable latency.
**Problem it removes:** concurrency in other languages is either heavyweight (threads) or
single-threaded (Node). Go makes "10,000 concurrent connections" an ordinary thing.
**In ORBIT:** every service, the simulator, the load generator.
**When not to use:** heavy data-science or ML work; not a v1 concern.
**Phase:** 1.

### PostgreSQL — the source of truth
A relational database with ACID transactions, MVCC, real constraints, and row-level locking.
**Problem it removes:** correctness. Unique constraints, foreign keys and transactions are how you
guarantee "no duplicate obligation" without writing a distributed protocol yourself.
**In ORBIT:** tenants, users, vehicles, drivers, deliveries, grants, obligations, and the append-only
event tables. One cluster, two schemas (`core`, `positions`), one writer per schema — never a shared
table or two writers in one schema.
**When not to use:** as a high-rate event sink. 5,000 location writes/second into Postgres is
possible but wasteful; that stream belongs in Kafka with a batched projection into Postgres.
**Phase:** 1.

### PostGIS — geospatial queries in Postgres
An extension adding geometry/geography types, spatial indexes, and functions like `ST_DWithin`.
**Problem it removes:** "which vehicles are within 5 km of this pickup" as an index lookup instead
of a full scan with trigonometry.
**In ORBIT:** nearest-vehicle search, geofences, delivery-distance work. **Not needed on day one** —
it earns its place when dispatch has to pick a vehicle by proximity.
**Phase:** 5.

### Redis — the fast projection
In-memory key/value store with TTLs, atomic operations, and pub/sub.
**Problem it removes:** read amplification. The dashboard asks for 5,000 vehicle positions every
second; answering from Postgres would crush it.
**In ORBIT:** idempotency keys, rate-limit counters and a read cache for Core (Phase 4); the
latest-known vehicle position projection for the live map (Phase 5). Pub/sub fan-out for SSE updates
across edge instances only if Phase 7 needs it. Redis is never a source of truth.
**When not to use:** as a queue you care about, or as storage you cannot rebuild.
**Phase:** 4 (non-position roles), 5 (latest-position projection).

### RabbitMQ — the work queue
An AMQP broker: exchanges route messages to queues by key; consumers acknowledge; failures go to a
dead-letter queue.
**Problem it removes:** the need for service A to know where service B is, and the need for B to be
up when A publishes. It also gives per-message retry, ordering within a queue, and backpressure via
prefetch.
**In ORBIT:** asynchronous jobs, starting with **notifications** (offer received/accepted, POD
recorded, obligation due, dispute resolved); webhooks/exports later. Core writes the task to an
outbox in the same transaction as the business change; a relay publishes it; the worker acks after
the side effect, retries with backoff, and failed messages land in a dead-letter queue. Synchronous
commands stay REST + Core transaction.
**When not to use:** for replay, or for fan-out to many independent readers at high volume. That is
Kafka's job. Not for commands the caller waits on.
**Phase:** 3.

### Kafka — the event log
A partitioned, replicated, append-only log. Producers append; consumers read at their own offset;
retention is time- or size-based; replay is re-reading.
**Problem it removes:** coupling between a firehose of events and the many things that want to
consume them — and the need to keep everything in memory to reprocess it.
**In ORBIT:** the vehicle location stream (5,000 events/s, keyed by vehicle) and, later, operational
events published through the Core outbox. Kafka (Redpanda locally) is the durable event log; the
latest-state projection is derived from it, while PostgreSQL remains the source of truth.
**When not to use:** for command-style work where you need a per-message ack and retry, or when you
have 50 events per second — the operational cost is not worth it.
**Phase:** 5.

### gRPC — internal contracts
HTTP/2 + protobuf, generated clients, deadlines, streaming, typed errors.
**Problem it removes:** hand-written client code and ambiguous JSON contracts between services.
**In ORBIT:** not used in v1. Edge→Core and internal calls stay REST/JSON with deadlines; migrating
one internal call to gRPC later would be its own ADR.
**When not to use:** at the browser edge. Use REST/JSON for the public API.
**Phase:** not in v1.

### SSE — the live channel
Server-Sent Events: one long-lived HTTP connection per client, over which the server pushes one-way
updates; the browser reconnects automatically if the connection drops.
**Problem it removes:** the latency and waste of polling.
**In ORBIT:** live positions and operational updates from the API edge to the dashboard (D-22).
**When not to use:** for two-way interaction or ordinary requests. Each open connection is state the
edge holds; scaling means fan-out (every edge instance consuming from the broker, or Redis pub/sub
later) and a load balancer that respects long-lived connections.
**Phase:** 5.

### NGINX / API Gateway — the edge
Reverse proxy: TLS termination, routing, rate limiting, request size limits.
**Problem it removes:** every service having to implement edge concerns, and the public internet
reaching your services directly.
**In ORBIT:** the API edge is a Go container (ADR-0001) that handles REST, identity and SSE. NGINX is
an optional reverse proxy in front of it at deployment/scale time; it does not know about tenants.
**Phase:** 7 (deployment/scale); optional locally.

### Docker & Compose — the environment
Containers package a process with its dependencies. Compose runs the set locally with health checks
and dependency ordering.
**Problem it removes:** "works on my machine", and the manual ritual of starting six services.
**In ORBIT:** the entire local stack. Compose grows one service at a time as phases land — Postgres
in Phase 1, Redis in Phase 4, Redpanda in Phase 5. This is the only orchestration you need until
Phase 7.
**Phase:** 1.

### Kubernetes — orchestration at scale
A control loop that reconciles desired state: pods, services, probes, horizontal scaling, rolling
deployments.
**Problem it removes:** manual placement and restart of containers across many machines.
**In ORBIT:** Phase 7 only, and only if the deployment plan says so. On one laptop it adds cost and
hides the distributed-systems lessons you are here to learn.
**Phase:** 7.

### Prometheus — metrics collection
A time-series database that *scrapes* targets, stores samples, and queries them with PromQL.
**Problem it removes:** guessing. Red/Use metrics — rate, errors, duration, saturation — become
answerable and alertable.
**In ORBIT:** every service exposes `/metrics`; Prometheus scrapes them.
**Watch out:** cardinality. Never label a metric with a user ID or a delivery ID.
**Phase:** 6.

### Grafana — the dashboards
A visualisation layer over data sources.
**Problem it removes:** the gap between "the data exists" and "a human can see it".
**In ORBIT:** the ops dashboard and the demo's second screen.
**Phase:** 6.

### OpenTelemetry — instrumentation
SDKs and a collector that produce traces, metrics and logs in a standard format, propagating context
via `traceparent`.
**Problem it removes:** vendor lock-in and inconsistent instrumentation.
**In ORBIT:** every service emits spans; the gateway starts the trace; correlation IDs in logs match
trace IDs.
**Remember:** it emits; it does not store.
**Phase:** 6.

### Jaeger or Grafana Tempo — trace storage
**In ORBIT:** the backend that receives OTel traces and lets you open a waterfall. Pick one; do not
run both.
**Phase:** 6.

### k6 — load testing
Scriptable load generation with virtual users and pass/fail thresholds.
**Problem it removes:** the fantasy that "it feels fast" is a measurement.
**In ORBIT:** the 5,000-vehicle simulator at realistic rates, run as a repeatable scenario, with
results committed to the repo.
**Phase:** 6.

---

## Part 3 — The order you should actually adopt this

You do not need this stack to start, and pretending otherwise is how projects stall. Adoption order
mirrors the phases:

| Step | What you add | Why now |
|---|---|---|
| 1 | Go + Postgres + REST + Docker Compose | You cannot learn distributed systems without a working non-distributed system |
| 2 | Go API edge + synchronous Core domain | Tenant isolation, ACID transactions and tests before any broker |
| 3 | RabbitMQ + worker + outbox | Asynchronous jobs, retries, dead letters; notifications first |
| 4 | Redis | Fast reads, idempotency keys, rate-limit counters |
| 5 | Redpanda (Kafka API) + telemetry lane | The location firehose, replay, projector, latest-position projection, SSE, PostGIS |
| 6 | Prometheus + Grafana + OTel | You can no longer debug by printing |
| 7 | Reverse proxy, multiple instances, deployment/Kubernetes | Only once the above works |

**Rule:** a technology enters when a *requirement* cannot be met without it, and the ADR says which
requirement. "It looks impressive" is not a requirement.

---

## Where it runs — two tiers (ADR-0003)

The canonical system and the public demo are packaged differently on purpose.

| Tier | What runs | Why |
|---|---|---|
| **Tier 1 — canonical (local / future VM)** | Five containers (API edge, Core, telemetry ingest, position projector, worker) + PostgreSQL + Redpanda + Redis + RabbitMQ via Compose | The architecture of record. Only here are 5k/s telemetry, 10× bursts, replay and the full load tests proven |
| **Tier 2 — public demo** | `orbit-fe` on **Vercel Hobby**; one **Render free** Docker service running all five Go services in one container (composite `orbit-demo` binary; API edge on `$PORT`, the rest on loopback); **Aiven free** PostgreSQL + Valkey + Kafka; CloudAMQP free RabbitMQ for the worker if card-free at Phase 3 | No card-free always-on VM exists; free tiers cannot host five always-on services, but Aiven gives managed Postgres, Redis-compatible cache and Kafka for free |

The demo is a **packaging variant**, not a second architecture: same packages, same env-driven
config, same migrations. Numbers to keep in mind:

- **Render free:** 0.1 CPU, 512 MB RAM, 750 instance hours/month, 500 build minutes/month,
  **5 GB outbound bandwidth/month**, sleeps after 15 min without traffic. One always-on service
  uses ~730 of the 750 hours — no second free service.
- **Aiven free:** Postgres 1 GB disk / 20 connections / no pooling; Valkey 1 GB (500 MB usable);
  Kafka 250 KiB/s ingress and egress, 5 topics × 2 partitions. Idle services power off; no SLA.
- **Demo telemetry cap:** ~1–2 events/s continuous plus short on-demand bursts. Egress to Aiven
  counts against Render's 5 GB: 1 event/s ≈ 0.65 GB/month; 50 events/s ≈ 32 GB/month. 5k/s stays
  local.
- **Postgres pools total ≤ 20** across the five services plus migrator.
- **Migrations run at container start** in the demo (Render's pre-deploy is paid-only), written
  expand/contract because zero-downtime deploys overlap old and new containers.
- **Fly.io** needs a card for its $5/month free credit (without one, machines stop after 5
  minutes) and auto-upgrades to Pay As You Go above $5 — fallback only, not primary.
- **Gate:** a Phase 1 deployment spike must prove memory, CPU, SSE, keep-alive, migrations and
  egress on the real free tiers before Phase 2 domain work. If it fails, the recorded fallbacks
  are: slim demo (edge + Core only), Fly.io with a card, or no public demo until a VM exists.

---

## Part 4 — What we defer (not cut)

Not because they are wrong, but because they are not required on day one:

- **Neither broker in Phase 1.** Start with PostgreSQL and the synchronous Core. RabbitMQ arrives
  in Phase 3; Redpanda in Phase 5. Running both before there is a job or a telemetry stream is a tax
  you do not need in week 2.
- **Redis before it has a job.** No position cache before the telemetry stream exists (Phase 5);
  Phase 4 Redis serves idempotency, rate limits and Core reads.
- **gRPC from day one.** REST between services is fine until the contracts stop changing. Migrating
  one internal call to gRPC later is a good exercise and a good ADR.
- **PostGIS early.** Proximity search is a Phase 5 problem, not a Phase 2 one.
- **Kubernetes at all until Phase 7.** Compose plus multiple replicas teaches more per hour; the
  deployment plan decides whether Kubernetes appears at all.
- **A public deployment of the canonical five-container topology.** Until a free VM or a working
  card exists, the public demo runs the same five services in one free Render container; the
  five-container topology stays local and moves to a VM unchanged when one is available
  (ADR-0003).

The final architecture will contain all of it. The *order* is what keeps it finishable.
