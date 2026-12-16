# ADR-0003: Deployment target and public demo

- **Status:** Accepted — 2026-12-16
- **Date:** 2026-12-16
- **Deciders:** Favour Opia
- **Related:** ADR-0001, ADR-0002, D-35

## Context

ORBIT has a zero-budget constraint and must run locally on one laptop under 16 GB of RAM with
`docker compose up` (NFR-12). It also needs a public, always-on demo on a free subdomain for the
portfolio. Deployment was deliberately left open until the stack was settled; ADR-0002 completed
it — five containers (API edge, Core, telemetry ingest, position projector, worker) plus
PostgreSQL, RabbitMQ, Redis and Redpanda/Kafka.

The constraints that decide where it runs:

- **No paid services and no credit card that passes verification.** Oracle Cloud Always Free would
  host the whole Compose stack on an always-free VM, but its card verification declined the
  available virtual cards. Northflank's free Sandbox requires a payment method; Koyeb no longer
  lists a free plan.
- **No machine under the owner's control can stay on 24/7.** Home hosting with a tunnel is out.
- **The owner is in Nigeria.** Free provider subdomains (`*.onrender.com`, `*.vercel.app`) are
  acceptable; no domain purchase is required for the demo.
- **The public demo and the full load test are different jobs.** NFR-01/NFR-03 (5,000 events/s,
  10× bursts, replay) are proven locally; the public demo only needs to show the real system
  working with real managed services.
- **The decision must come before Phase 1 code.** Config, health checks, migrations, container
  images and CI must be shaped for the target from the first commit so a later move is a host
  change, not an architecture change.

The question is whether a card-free, always-on host can run all five Go services, and where the
data layer should live.

### Provider facts checked 2026-12-16

| Provider | What the free tier actually gives | Consequence for ORBIT |
|---|---|---|
| **Render** — Hobby workspace + Free web service | No card needed for free instances. Docker builds. Custom multi-command start (`/bin/sh -c` or `/bin/bash -c`). One public HTTP port via `PORT` (default `10000`). 0.1 CPU, 512 MB RAM. 750 instance hours/month. 500 build minutes/month. **5 GB outbound bandwidth/month.** Sleeps after 15 min without inbound traffic (~1 min to wake). Ephemeral disk. Zero-downtime deploys, health-check path, 5 builds retained for rollback. **Pre-deploy command is paid-only.** Free services can be suspended for excessive service-initiated traffic. | The only card-free host where one always-on service fits: a month is ~730 h. One service only; a second always-on free service would blow 750 h. Five services must share one container. Migrations run at container start. 5 GB egress is a real budget. |
| **Aiven** — free tier | No card; no expiry. One service of each type per organisation. **PostgreSQL:** 1 CPU, 1 GB RAM, **1 GB disk**, **20 connections**, no pooling, backups included. **Valkey** (Redis-compatible): 1 GB RAM, `maxmemory` 50%. **Kafka:** **250 KiB/s ingress and egress**, 5 topics × 2 partitions, fixed retention, Karapace schema registry. Free services can be **powered off after inactivity**; console or API power-on (service update exposes `powered`). No SLA; Aiven may change cloud/region/config. | Real managed Postgres, Redis-compatible cache and Kafka — card-free. Small enough for the demo; 5k/s is far beyond the Kafka allowance. Connection pools must total ≤ 20. Idle services need a heartbeat or an API power-on runbook. |
| **Fly.io** — Free plan | **No card:** $1 credit that expires after 7 days, and Machines are stopped after **5 minutes** of continuous runtime. **With a card:** $5 usage credit per month; 512 MB `shared-cpu-1x` is $3.69/month in the cheapest regions (more elsewhere). Crossing $5 **automatically moves to Pay As You Go** and bills the whole month from the first cent. All organisations require a card on file. Process groups create **separate Machines**, not one machine. | Unusable without a card. With a card it is a better runtime (no 15-min sleep) but carries a card wall and an uncapped overage risk. Fallback only. |
| **Vercel** — Hobby | Card-free. Next.js hosting, `*.vercel.app` subdomain, Git deploys, instant rollback. Personal/non-commercial. | Hosts `orbit-fe` (D-32). |
| **CloudAMQP** — Little Lemur | Free shared RabbitMQ: 1M messages/month, 20 connections. | Phase 3 candidate for the demo work queue; card-freeness to be confirmed when Phase 3 starts. |

No card-free, always-on VM or five-service PaaS was found.

## Options considered

| Option | Pros | Cons |
|---|---|---|
| **A — Two tiers:** local Compose stays canonical; public demo on Render free (all five services in one container) + Aiven free data + Vercel Hobby **(chosen)** | Zero cost, no card; keeps Kafka, Redis and RabbitMQ in design; real managed data layer; public live demo; exercises real deployment practices; canonical five-container setup untouched | Demo is not the canonical topology; tiny 0.1 CPU / 512 MB; free-tier limits, sleep, bandwidth cap and no SLA; extra demo packaging to keep in sync |
| **B — Local only for now:** Aiven free for data during development; no public URL until a VM or card exists | Simplest; no fragile demo; no packaging compromise | No public demo for the portfolio; delays the deployment learning the project is for |
| **C — Redesign to fit free tiers:** drop Kafka/RabbitMQ/Redis or collapse to one service | Easiest hosting | Deletes the event-log, queue and projection learning goals and contradicts ADR-0001/0002; trades the portfolio's core value for a hosting constraint |
| **D — Fly.io as primary** | No 15-min sleep; always-on 512 MB machine fits inside $5/month; Johannesburg region exists | Card required for the monthly credit; without a card machines stop after 5 min; auto-PAYG overage bills the whole month; card verification may fail like Oracle |
| **E — Home host + free tunnel** | Full stack, full control | No always-on machine; power/internet fragility; moot |

## Decision

We will deploy ORBIT as **two tiers from one codebase**.

**Tier 1 — canonical (local and future VM).** Five containers (API edge, Core, telemetry ingest,
position projector, worker) plus PostgreSQL, Redpanda, Redis and RabbitMQ, run by Compose. This is
the architecture of record and the only environment where NFR-01/NFR-02/NFR-03 (5k/s telemetry,
freshness, 10× bursts, replay) are proven. It is also the target shape if a card-free VM or
working card appears later.

**Tier 2 — public demo.** `orbit-fe` on **Vercel Hobby**; one **Render free** Docker web service;
**Aiven free** PostgreSQL, Valkey and Kafka; and **CloudAMQP free** RabbitMQ for the Phase 3
worker if its signup remains card-free at that phase (otherwise the demo worker runs with the
queue disabled and notifications are shown locally only).

The Render service runs a **demo image** that starts all five Go services in **one container**.
The preferred packaging is a single `orbit-demo` binary that composes the five service packages in
one process: the API edge binds `0.0.0.0:$PORT` (the only public port), the other four bind
`127.0.0.1` on internal ports, and one shutdown handler drains them together. A launcher running
five separate binaries is the fallback if process isolation proves necessary. The five normal
binaries, images and Compose services are unchanged.

### Demo profile and guardrails

- **No host-specific code.** The five services use the same packages, environment-driven config
  and migrations everywhere. The demo differs only by its composition entrypoint and explicit
  demo settings (internal ports, telemetry rate cap). No `if demo` branches in domain logic.
- **Migrations run at container start** in the demo, before any service opens a listener —
  Render's pre-deploy command is paid-only. Because Render does zero-downtime deploys, the old
  and new container overlap briefly, so migrations use **expand/contract** (backward compatible
  with the previous image). Locally and on a VM, migrations stay a separate one-shot job.
- **PostgreSQL connection budget ≤ 20.** Pool sizes are configuration, not hard-coded. Starting
  budget: edge 2, Core 6, ingest 3, projector 3, worker 2, migrator 1 = 17, leaving 3 spare. The
  spike measures actual usage.
- **Telemetry is rate-capped in public.** Default simulator runs at **1–2 events/s**; a visitor
  can trigger a short burst (e.g. 100 events/s for 30 s). Reason: Render includes **5 GB outbound
  bandwidth** per month, and traffic to Aiven counts. At ~250 bytes per event, 1 event/s
  continuous is ~0.65 GB/month; 50 events/s continuous is ~32 GB/month. Bursts are cheap. The
  5k/s and 10× burst proofs stay local.
- **One free Render service only.** One always-on service consumes ~730 of the 750 monthly hours;
  no second free service can be kept awake. If hours run out, all free services in the
  workspace are suspended until the next month.
- **Keep-alive and data-layer activity.** A free uptime monitor pings the demo's `/healthz`
  every 5–10 minutes, which keeps Render awake and exercises Postgres/Valkey; a small internal
  Kafka heartbeat keeps the free Kafka service active. If Aiven powers a service off anyway, a
  scheduled GitHub Action calls Aiven's service-update API with `powered: true`. The spike tests
  both paths; this is a runbook, not a guarantee (no SLA).
- **CI/CD.** Public GitHub repo (free Actions minutes): tests, lint and build on every push/PR.
  Render auto-deploys `main` "After CI Checks Pass", building the demo Dockerfile; Vercel deploys
  `orbit-fe` from Git. Every deploy is tied to a commit SHA.
- **Rollback.** Render retains 5 builds for instant rollback; Vercel has instant rollback.
  Expand/contract migrations keep the previous image valid during rollback.
- **Secrets and TLS.** Render/Vercel environment variables and GitHub Actions secrets only;
  nothing in the repo (NFR-13). Managed TLS on the free `*.onrender.com` and `*.vercel.app`
  subdomains.
- **Backups.** Aiven's free Postgres includes backups; additionally a nightly logical dump
  encrypted (age) and kept as a private workflow artifact. Restore is rehearsed in Phase 7.
- **Observability.** Render logs/metrics and Aiven metrics for the demo; Prometheus, Grafana and
  OpenTelemetry remain local/Phase 6.

### Phase 1 gate: deployment spike before domain work

The free-tier behaviour that docs cannot settle — real memory/CPU use, SSE through Render's
proxy, keep-alive, Aiven idle policy, and measured egress — is tested in a **Phase 1 deployment
spike**, before any Phase 2 domain code. The spike deploys a skeleton demo image (five dummy Go
services, `/healthz`, an SSE stub, a boot migration) to Render free and Aiven free.

Pass criteria:

- idle memory < 250 MB and stable under a 20 events/s test for 10 minutes inside 512 MB / 0.1 CPU;
- `/healthz` passes Render's health check; an SSE stream stays open for 15 minutes with heartbeats;
- migration runs before services start and old/new container overlap does not break;
- uptime pings keep Render awake and the Aiven services active over 24 hours;
- measured outbound stays inside budget at 1 event/s baseline plus a 30 s burst;
- total Postgres connections stay ≤ 20.

The measured numbers are written into the repo. If a criterion fails, the fallback is chosen
**before Phase 2**, with no code rewrite: (1) slim demo — only API edge + Core in the Render
container, telemetry/projector/worker local; (2) Fly.io with a working card and monitored $5
budget; or (3) no public demo until a VM exists.

## Consequences

- **Positive:**
  - Zero cost and no card, while the full architecture (Kafka, RabbitMQ, Redis, five containers)
    stays in the design and in the local system.
  - A real public URL with managed Postgres, Valkey and Kafka — a much stronger portfolio demo
    than a static mock or a database-less slice.
  - Deployment practices are exercised from Phase 1: env config, health checks, migrations,
    non-root images, CI gating, commit-SHA deploys, rollback, secrets, backups.
  - The decision is made before code, and the spike retires the risky assumptions before domain
    work instead of discovering them at Phase 7.
  - Moving to a VM later changes only packaging and host config, not the Go services.
- **Negative:**
  - The public demo is not the canonical topology: all five services share one process/container,
    so one crash or CPU spike affects all of them; they cannot scale independently. The
    five-container deployment is demonstrated locally with Compose, not publicly.
  - Free-tier fragility is accepted: Render spin-down, 750 h cap, 5 GB egress, restarts and no
    SLA; Aiven 1 GB Postgres, 20 connections, 250 KiB/s Kafka, idle power-off and no SLA;
    providers may change limits or regions.
  - Public telemetry is capped; 5k/s, 10× bursts and long replay windows are local-only proofs.
  - Extra operational work: keep-alive ping, Aiven power-on job, connection-pool budget,
    expand/contract migrations from day one, encrypted nightly dump, demo image kept in sync with
    the five services.
  - Vercel Hobby is for non-commercial personal projects; commercial launch needs a paid plan or
    a move.
  - Phase 3's public notifications depend on a card-free RabbitMQ host (CloudAMQP candidate).
- **Revisit if:**
  - A card-free VM, a working card for Oracle, or an always-on machine becomes available — move
    Tier 2 to the canonical Compose stack; the public demo packaging can be deleted.
  - Render or Aiven changes its free tier, the Phase 1 spike fails, or the demo needs sustained
    telemetry above the egress budget.
  - NFR-01/NFR-02/NFR-03 (or any NFR) must be demonstrated publicly rather than locally.
  - CloudAMQP is not card-free at Phase 3 or notifications are required in the public demo.
  - The demo needs more than 20 Postgres connections or more than 1 GB of database storage.
  - `orbit-fe` needs Vercel server features or commercial terms.

## Alternatives rejected — and why

**Oracle Cloud Always Free as primary.** Would run the canonical five-container Compose stack
unchanged on an always-free VM, and remains the preferred host if a working card appears. Rejected
now only because card verification declined the available virtual cards.

**Fly.io as primary.** Without a card its free plan is not usable for an always-on service ($1
credit expires in 7 days; Machines stop after 5 minutes). With a card, the $5/month credit fits
one 512 MB machine, but crossing $5 automatically converts the organisation to Pay As You Go and
bills the whole month from the first cent — an uncapped charge risk for a zero-budget project —
and the card wall likely repeats the Oracle failure. Its process groups also create separate
Machines, so it does not remove the need for one composite demo binary. Kept as a fallback.

**Home host behind Tailscale/Cloudflare Tunnel.** Would give the full stack and a stable HTTPS
URL, but there is no machine that can stay powered and connected 24/7. Rejected by fact, not
preference.

**Redesigning ORBIT to fit free tiers (drop Kafka/RabbitMQ/Redis or merge containers).** Rejected
because it deletes the learning goals and the event-log, queue and projection design of
ADR-0001/0002 to satisfy a hosting constraint. Packing the same five services into one demo
container keeps the architecture intact; removing them would not.

**Multiple free PaaS services (one per container) or Hugging Face Spaces.** Not viable: Render's
750 hours cover only one always-on service; Northflank requires a card; Koyeb has no free plan;
Hugging Face Spaces is an ML-demo platform with one port and sleep behaviour, not a backend host.

**Running PostgreSQL, RabbitMQ, Redis or Redpanda inside the Render container.** Rejected: they
would exceed 512 MB / 0.1 CPU, lose managed backups and durability, and duplicate the free Aiven
services that already cover Postgres, Valkey and Kafka.

**Waiting until Phase 7 to choose a host.** Rejected: discovering at deployment time that the
free tier cannot host the stack would force rework or a stalled project. The Phase 1 spike
settles the assumptions while the codebase is still small.

**Deferring the demo until a paid VM is affordable.** Rejected for v1: a public demo is part of
the portfolio goal, and the two-tier design delivers one without violating the zero-budget rule.
