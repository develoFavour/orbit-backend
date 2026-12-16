# ORBIT public demo image (Tier 2, ADR-0003)

One Render free Docker web service runs `orbit-demo`: all five ORBIT services in one process.
The API edge binds `0.0.0.0:$PORT` (the only public port); Core, telemetry ingest, position
projector and worker bind loopback only. In Phase 1 this is the deployment-spike skeleton: Core is
the real Core skeleton, the other three are health-only stand-ins, and the edge serves `/healthz`,
`/readyz`, a telemetry SSE stub and a bounded burst trigger.

## Render settings

- Environment: **Docker**
- Dockerfile path: `deploy/demo/Dockerfile`
- Docker context: `.` (repository root)
- Health check path: `/healthz`
- Instance type: **Free**

## Environment variables

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `ORBIT_DATABASE_URL` | yes | — | Aiven PostgreSQL URL (`sslmode=require`) |
| `ORBIT_VALKEY_URL` | no | — | Aiven Valkey URL (`rediss://...`); enables the Valkey heartbeat |
| `ORBIT_KAFKA_BROKERS` | no | — | Comma-separated Aiven Kafka brokers; enables the Kafka heartbeat |
| `ORBIT_KAFKA_TLS` | no | `true` | TLS for Kafka (Aiven requires it) |
| `ORBIT_KAFKA_SASL_USER` | no | — | Kafka SASL user |
| `ORBIT_KAFKA_SASL_PASSWORD` | no | — | Kafka SASL password |
| `ORBIT_KAFKA_SASL_MECHANISM` | no | `scram-sha-256` | `scram-sha-256` or `scram-sha-512` |
| `ORBIT_KAFKA_CA_CERT_BASE64` | no | — | Base64 of Aiven's project CA certificate PEM; Aiven Kafka uses a private CA, not public roots |
| `ORBIT_KAFKA_TOPIC` | no | `orbit.heartbeat` | Topic the heartbeat is produced to |
| `ORBIT_DB_MAX_CONNS` | no | `6` | Core pool cap; the migrator uses 1 more connection |
| `ORBIT_DEMO_SIM_RATE` | no | `1` | Baseline telemetry events/s |
| `ORBIT_DEMO_BURST_RATE` | no | `100` | Burst events/s |
| `ORBIT_DEMO_BURST_SECONDS` | no | `30` | Burst window length |
| `ORBIT_DEMO_SSE_HEARTBEAT` | no | `15s` | SSE heartbeat interval |
| `ORBIT_DEMO_HEARTBEAT_INTERVAL` | no | `30s` | Valkey/Kafka heartbeat interval |
| `ORBIT_ENV` | no | `production` | `development` logs text, anything else JSON |
| `ORBIT_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, `error` |
| `PORT` | set by Render | `10000` | Public port for the API edge |

Connection budget in the spike: migrator 1 (closed after boot) + Core 6 = 7 of Aiven's 20.

## Endpoints

- `GET /healthz` — liveness for Render; never touches the database or Aiven.
- `GET /readyz` — probes Core (which pings PostgreSQL), ingest, projector, worker; returns 503 if
  any is down. Point the uptime monitor here.
- `GET /demo/events` — SSE stub: `hello`, simulated `position` events at the baseline rate, and
  `heartbeat` events every 15 s.
- `POST /demo/burst` — starts one burst (409 if a burst is already running).
- `GET /demo/info` — build, secret-free config, hub counters, heartbeat status.
- `GET /demo/stats` — process memory (RSS), CPU time, goroutines, Go heap and uptime; used to
  measure the free tier because Render's dashboard hides application metrics on Free instances.

## Boot order

1. Load config, build the JSON logger.
2. Connect one migrator connection and apply migrations (`migrations/` embedded in the binary);
   close it. Migrations run before any listener opens: Render's free tier has no pre-deploy step.
3. Start optional Valkey/Kafka heartbeats.
4. Open the Core connection pool and start the five HTTP servers.
5. On SIGTERM, drain all five servers within `ORBIT_SHUTDOWN_TIMEOUT` (default 10 s).

## Local test

```sh
docker build -f deploy/demo/Dockerfile -t orbit-demo .
docker run --rm -p 18080:10000 \
  -e ORBIT_DATABASE_URL='postgres://orbit:orbit@host.docker.internal:54320/orbit?sslmode=disable' \
  orbit-demo
```

Then open `http://localhost:18080/demo/info`, `curl -N http://localhost:18080/demo/events`, and
`curl -X POST http://localhost:18080/demo/burst`.
