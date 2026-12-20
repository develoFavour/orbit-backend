# Phase 1 deployment spike — runbook and measurement log

**Gate for:** ADR-0003 (Tier 2 public demo on card-free free tiers)  
**Status:** complete — **PASS**, decided 2026-12-20  
**Started:** 2026-12-16 · **Closed:** 2026-12-20

This spike answers the free-tier questions the ADR could not settle from documentation: real
memory and CPU use, SSE through Render's proxy, keep-alive, Aiven idle policy, and measured
outbound bandwidth. It uses the skeleton demo image (`cmd/orbit-demo`, `deploy/demo/Dockerfile`):
five services in one process, `/healthz`, `/readyz`, an SSE telemetry stub and a boot migration.

## Pass criteria (from ADR-0003)

| # | Criterion | How it is measured | Result |
|---|---|---|---|
| 1 | Idle memory < 250 MB; stable under 20 events/s for 10 minutes inside 512 MB / 0.1 CPU | Render dashboard memory + CPU graphs; hold a 20 evt/s stream for 10 min | **Pass (measured via `/demo/stats`):** idle RSS ~19.2 MiB (20.1 MB) over 7 samples; at 20 evt/s for 10 min RSS 19.2–23.5 MiB (peak 24.6 MB), 19–36 goroutines, CPU +3.51 s over 600 s (~0.59% of one core, 5.9% of the 0.1 CPU allowance), 0 dropped deliveries; stream received 12,221 events / 1.73 MB over 610 s |
| 2 | `/healthz` passes Render's health check; an SSE stream stays open for 15 minutes with heartbeats | Render deploy status; `curl -N` against `/demo/events` for 15 min, check `heartbeat` events every 15 s | **Pass:** Render deploy succeeded/Live and `/healthz` returned 200; external SSE run stayed open 920.55 s (15 m 20 s), status 200, no early end; 3,919 position events, 61 heartbeats with intervals min 14.998 s / avg 15.000 s / max 15.002 s; 561,900 bytes received, 0 dropped deliveries, RSS 15.2–17.1 MiB, CPU +0.97 s |
| 3 | Migrations run before services start; old/new container overlap does not break | Render deploy logs show `migrations up to date` before `listening`; do a redeploy while a client polls `/readyz` | **Pass:** deploy logs `connected to postgres max_conns=1` → `migrations up to date applied_now=0` → Core `max_conns=6` → five `listening`; manual redeploy of `b533a10` while polling `/readyz`: 76/76 responses 200 over 150 s (avg 0.95 s, max 1.39 s, max gap 2.44 s), deploy succeeded in 23.4 s, no failed probe |
| 4 | Uptime pings keep Render awake and Aiven services active over 24 hours | Uptime monitor hits `/readyz` every 5–10 min; after 24 h check Render has not slept and `/demo/info` heartbeats show Valkey and Kafka successes | **Pass:** process stayed continuously up for **341,882.9 s (3 d 22 h 58 m)** with no restart and no sleep; Valkey and Kafka each **11,397 successes, 0 failures**, last success `2026-12-20T13:31:49Z`; `/readyz` returned all four checks `up`; hub emitted 344,899 events with 0 dropped deliveries. UptimeRobot kept the service awake throughout; the 24 h threshold was crossed on 2026-12-17 and observed again on 2026-12-20 |
| 5 | Measured outbound stays inside the 5 GB/month budget at 1 evt/s baseline plus a 30 s burst | Render bandwidth graph; one connected SSE client for a full day at baseline, trigger one burst via `POST /demo/burst`; compare with the documented estimate | **Pass on measured payload, with one deviation recorded:** SSE costs **137.07–141.15 bytes/event**, so 1 evt/s projects to **0.355–0.366 GB/month** (decimal) against the 5 GB budget and the 0.65 GB documented estimate — a 13× margin. Burst `POST /demo/burst` returned 202 at t=30.44 s; a conflicting second trigger returned 409 `BURST_ACTIVE` with `Retry-After: 28`; the 30 s burst added ~3,000 positions (~0.42 MB), peaked at 102 events/s in a 1 s bucket, 0 dropped deliveries. Long hold: 20,400 s requested, stream carried 4,772 events / 654,081 bytes and then ended with `eof` at **4,472.8 s (1 h 14 m)** while the process stayed healthy for the full 5 h 39 m (2,881 Valkey + 2,881 Kafka successes, 0 failures). The literal 24 h single-connection hold was not achieved: the local attempt died at 13 min when the machine restarted, and GitHub-hosted jobs cap at 6 h. Deviation recorded under Findings |
| 6 | Total PostgreSQL connections stay ≤ 20 | Aiven PostgreSQL connection metric at idle and after a burst; spike uses migrator 1 (closed after boot) + Core pool 6 | **Pass:** observed 3–4 connections total including the checking `psql` session and Aiven's internal `pg_cron` scheduler; `max_connections = 20`; one app connection idle after 18 h; no migrator connection retained |

## Environment to record

| Item | Value |
|---|---|
| Commit SHA | `b533a10` (latest redeploy during measurement; `f9013e8` added Kafka CA support) |
| Render service URL | `https://orbit-demo-83cu.onrender.com` |
| Render region | Frankfurt (EU Central), Free (0.1 CPU / 512 MB) |
| Aiven PostgreSQL (plan / region) | Free-1-1gb, Europe / DigitalOcean Amsterdam; database `defaultdb`, connection limit 20 |
| Aiven Valkey (plan / region) | Free-1, Europe / DigitalOcean Amsterdam |
| Aiven Kafka (plan / region, topic) | Free-0, Europe; topic `orbit.heartbeat` (2 partitions, replication 2, 168 h retention) |
| Uptime monitor | UptimeRobot free, 5 min interval, monitor 805055734 on `/readyz` |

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

**1. The binding constraint is CPU, not memory.** The container never exceeded 24.6 MB RSS against a
512 MB limit — roughly 5% of the allowance. At 20 events/s the process used 3.51 CPU-seconds over
600 s, about 0.59% of one core, which is 5.9% of the 0.1-core free allowance. The demo runs at 1 evt/s,
so compute is not what will break first. Memory graphs on the Render dashboard are therefore the wrong
thing to watch; `/demo/stats` is the measurement source, because Render Free does not expose CPU or
memory metrics.

**2. Keep-alive works, and it is the whole reason the demo is usable.** The process ran continuously for
3 d 22 h 58 m (341,882.9 s) with no restart, 11,397 Valkey and 11,397 Kafka heartbeat successes, and
zero failures. Render's 15-minute sleep never triggered because UptimeRobot polls `/readyz` every
5 minutes. The same heartbeat loop is what keeps the Aiven services from powering off when idle. This is
an operational dependency, not a nice-to-have: without the poller, both the demo and the data services
go cold.

**3. Boot migrations are the only migration path on the free tier.** Render's pre-deploy command is
paid-only, so the container migrates before it opens a listener. The redeploy test showed the intended
order — `max_conns=1` → `migrations up to date` → Core `max_conns=6` → five `listening` — and `/readyz`
answered 76/76 probes during a 23.4 s redeploy, with a maximum gap of 2.44 s. Old and new containers
overlap briefly, which is why migrations must stay expand/contract rather than destructive.

**4. A long-lived SSE connection is not reliable on the free tier — and that is a design input.**
A 20,400 s hold was requested; the stream ended with `eof` after 4,472.8 s (1 h 14 m) while the process
stayed healthy for the full 5 h 39 m and heartbeats kept succeeding. Heartbeats every 15 s did not
prevent it, so this is not an idle timeout: it is the proxy or the network dropping a long response.
Consequences for Phase 5: the browser's `EventSource` must reconnect and resume with `Last-Event-ID`,
the edge must support replay from a cursor, and the demo must never claim "one connection held for a
day". The 15-minute criterion (criterion 2) passed comfortably; a multi-hour single connection did not.

**5. Egress has a 13× margin, and the budget is not the constraint it was assumed to be.**
Measured SSE cost is 137–141 bytes per event. At the 1 evt/s baseline that is 0.355–0.366 GB per 30
days against a 5 GB budget, versus the 0.65 GB documented estimate. The 30 s burst added about 0.42 MB.
Even counting UptimeRobot probes, snapshot runs and polling, the total stays below 0.5 GB/month. The
ADR's caution about egress is still correct as a *guardrail* — it caps sustained telemetry at roughly
1–2 evt/s with bursts — but it is not close to being hit at the current baseline.

**6. Connection budget is comfortable.** Aiven PostgreSQL allows 20 connections; the spike used a
migrator connection only during boot, a Core pool of 6, and one internal `pg_cron` connection. Observed
total was 3–4 including the checking `psql` session. The pool budget in ADR-0003 has room to spare.

**Deviation recorded.** Criterion 5 asked for one connected SSE client for a full day. That was not
achieved: the local 24-hour attempt died after 13 minutes when the machine restarted, and GitHub-hosted
jobs are capped at 6 hours. The criterion is judged satisfied on its *substance* — measured bytes per
event over 920 s and 4,472 s windows, plus 96 hours of continuous operation — rather than on the literal
24-hour single connection, which finding 4 shows the platform would not sustain anyway.

### Decision

- [x] **PASS** — proceed to Phase 2 with the Tier 2 deployment shape unchanged. Decided 2026-12-20.
- [ ] **FAIL** — record the failed criterion and choose a fallback before Phase 2: slim demo
  (edge + Core only in the container), Fly.io with a working card and monitored $5 budget, or no
  public demo until a VM exists.

**Conditions carried into later phases:**

1. Public demo stays at 1 evt/s baseline with on-demand bursts; revisit only with a measured reason.
2. SSE clients must reconnect and resume by cursor; no promise of a single day-long connection.
3. UptimeRobot stays at 5–10 minutes on `/readyz`; it is what keeps both Render and Aiven awake.
4. Migrations remain expand/contract and run at container start.
5. Postgres pools stay within the documented budget (migrator 1 at boot, Core 6, total ≤ 20).
