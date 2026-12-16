# Phase 1 deployment spike — runbook and measurement log

**Gate for:** ADR-0003 (Tier 2 public demo on card-free free tiers)  
**Status:** in progress — image built locally, cloud deployment pending  
**Started:** 2026-12-16

This spike answers the free-tier questions the ADR could not settle from documentation: real
memory and CPU use, SSE through Render's proxy, keep-alive, Aiven idle policy, and measured
outbound bandwidth. It uses the skeleton demo image (`cmd/orbit-demo`, `deploy/demo/Dockerfile`):
five services in one process, `/healthz`, `/readyz`, an SSE telemetry stub and a boot migration.

## Pass criteria (from ADR-0003)

| # | Criterion | How it is measured | Result |
|---|---|---|---|
| 1 | Idle memory < 250 MB; stable under 20 events/s for 10 minutes inside 512 MB / 0.1 CPU | Render dashboard memory + CPU graphs; hold a 20 evt/s stream for 10 min | pending |
| 2 | `/healthz` passes Render's health check; an SSE stream stays open for 15 minutes with heartbeats | Render deploy status; `curl -N` against `/demo/events` for 15 min, check `heartbeat` events every 15 s | pending |
| 3 | Migrations run before services start; old/new container overlap does not break | Render deploy logs show `migrations up to date` before `listening`; do a redeploy while a client polls `/readyz` | pending |
| 4 | Uptime pings keep Render awake and Aiven services active over 24 hours | Uptime monitor hits `/readyz` every 5–10 min; after 24 h check Render has not slept and `/demo/info` heartbeats show Valkey and Kafka successes | pending |
| 5 | Measured outbound stays inside the 5 GB/month budget at 1 evt/s baseline plus a 30 s burst | Render bandwidth graph; one connected SSE client for a full day at baseline, trigger one burst via `POST /demo/burst`; compare with the documented estimate | pending |
| 6 | Total PostgreSQL connections stay ≤ 20 | Aiven PostgreSQL connection metric at idle and after a burst; spike uses migrator 1 (closed after boot) + Core pool 6 | pending |

## Environment to record

| Item | Value |
|---|---|
| Commit SHA | pending |
| Render service URL | pending |
| Render region | pending |
| Aiven PostgreSQL (plan / region) | pending |
| Aiven Valkey (plan / region) | pending |
| Aiven Kafka (plan / region, topic) | pending |
| Uptime monitor | pending |

## Setup checklist

### 1. Aiven (free tier, no card)

1. Create **PostgreSQL** (free). Copy the service URI; add `sslmode=require` if missing.
   Note Aiven's 20-connection limit.
2. Create **Valkey** (free). Copy the `rediss://...` URI.
3. Create **Kafka** (free). Copy the bootstrap servers, SASL user and password (SCRAM-SHA-256).
   Create topic `orbit.heartbeat` (or allow auto-create). Aiven Kafka requires TLS.
4. One service of each type per organisation. Idle services can be powered off; the demo's
   heartbeats exist to prevent that. If one powers off anyway, the runbook is an Aiven API
   `service update` with `powered: true` via a scheduled GitHub Action.

### 2. Render (free web service, no card)

- Environment: **Docker**
- Repository / branch: `develoFavour/orbit-backend`, `main`
- Dockerfile path: `deploy/demo/Dockerfile`
- Docker context: `.`
- Health check path: `/healthz`
- Instance type: **Free**
- Auto-deploy: after CI checks pass
- Environment variables (mark secrets as secret):

| Variable | Value |
|---|---|
| `ORBIT_DATABASE_URL` | Aiven PostgreSQL URI |
| `ORBIT_VALKEY_URL` | Aiven Valkey URI |
| `ORBIT_KAFKA_BROKERS` | Aiven Kafka bootstrap servers |
| `ORBIT_KAFKA_TLS` | `true` |
| `ORBIT_KAFKA_SASL_USER` | Aiven Kafka user |
| `ORBIT_KAFKA_SASL_PASSWORD` | Aiven Kafka password |
| `ORBIT_KAFKA_CA_CERT_BASE64` | Base64 of Aiven Kafka's project CA certificate PEM (Aiven uses a private CA) |
| `ORBIT_KAFKA_TOPIC` | `orbit.heartbeat` |

Leave telemetry rates at their defaults (1 evt/s baseline, 100 evt/s for a 30 s burst, one burst
at a time).

### 3. Uptime monitor (free)

Point a free uptime monitor (for example UptimeRobot or cron-job.org) at `/readyz` every
5–10 minutes. `/readyz` probes Core (which pings PostgreSQL) and the other loopback services, so
each ping is inbound traffic that keeps Render awake and real database activity. `/healthz` is
left for Render's own health check because it never touches the network.

## Measurement commands

```sh
BASE=https://<service>.onrender.com

# End-to-end sanity
curl -s $BASE/healthz
curl -s $BASE/readyz
curl -s $BASE/demo/info
curl -s $BASE/demo/stats

# SSE held open for 15 minutes (criterion 2)
curl -sN --max-time 900 $BASE/demo/events | tee sse-15min.log

# Trigger the single 30 s burst while a stream is connected (criterion 5)
curl -s -X POST $BASE/demo/burst
```

## Findings

_To be filled during the spike._

### Decision

- [ ] **PASS** — proceed to Phase 2 with the Tier 2 deployment shape unchanged.
- [ ] **FAIL** — record the failed criterion and choose a fallback before Phase 2: slim demo
  (edge + Core only in the container), Fly.io with a working card and monitored $5 budget, or no
  public demo until a VM exists.
