# ORBIT — backend

Backend for **ORBIT**, a multi-tenant Logistics-as-a-Service platform for coordinating fleets,
processing location streams, managing deliveries and resolving operational disruptions.

Zero budget. The canonical five-container stack runs locally with Docker Compose; the public demo
runs on card-free free tiers (ADR-0003).

## Status

- **Phase 0 — design:** closed. Requirements, decisions, diagrams and ADRs are in `docs/`.
- **Phase 1 — environment and foundations:** in progress. Go module layout, Compose with
  PostgreSQL only, migrations, config, logging, Core skeleton, and the deployment spike.

## Stack

Go · PostgreSQL · RabbitMQ · Redis · Kafka (Redpanda locally) · Docker Compose.

The Next.js frontend lives in a separate repository (`orbit-fe`); this is not a monorepo.

## Repository layout

```
cmd/            one main package per runnable service
internal/       private application code (domain, config, logging, adapters)
migrations/     SQL migrations
deploy/         Compose files and demo packaging
api/            API contracts (OpenAPI), added in Phase 2
test/           integration and load tests
docs/           requirements, ADRs, diagrams and the engineering notebook
```

## Documentation

- [Engineering notebook](docs/README.md) — how we work, roadmap, current phase
- [Requirements](docs/requirements.md) — decisions, actors, use cases, FRs, NFRs, business rules
- [Architecture decisions](docs/adr/) — ADR-0001, ADR-0002, ADR-0003
- [Diagrams](docs/diagrams/README.md) — system context, containers, lifecycles
- [The stack, explained](docs/tech/the-stack.md)

## Running locally (Phase 1)

You need Go 1.27+ and Docker with Compose.

1. Start PostgreSQL (the only container in Phase 1; brokers and cache arrive in later phases):

   ```sh
   docker compose -f deploy/compose.yaml up -d --wait
   ```

   The container listens on host port **54320**, not 5432: the laptop also runs a native
   PostgreSQL service on 5432. Inside the Compose network the port is still 5432.

2. Point the Core service at that database. Copy `.env.example` to `.env` and adjust it to
   taste. The service loads `.env` from the current directory at startup; a variable already
   set in the real environment wins over the file, and a missing `.env` is fine (that is how
   containers and hosted deployments run).

   PowerShell:

   ```powershell
   Copy-Item .env.example .env   # once; then edit .env to add the bootstrap admin if you want one
   go run ./cmd/core
   ```

   Bash:

   ```sh
   cp -n .env.example .env
   go run ./cmd/core
   ```

   To override a single variable for one run without editing `.env` (PowerShell shown):

   ```powershell
   $env:ORBIT_HTTP_ADDR = ':8081'
   go run ./cmd/core
   ```

   On boot the Core service connects to PostgreSQL, applies any pending SQL migrations from
   `migrations/` (each in its own transaction, guarded by an advisory lock, checksum-verified),
   then listens on `:8080`.

3. Verify:

   ```sh
   curl http://localhost:8080/healthz              # {"status":"ok"}          — process alive
   curl http://localhost:8080/readyz               # checks PostgreSQL         — ready to serve
   curl http://localhost:8080/                    # service name + build info
   ```

`/healthz` never touches the database (a dead database should not make a live process look dead).
`/readyz` pings PostgreSQL and answers 503 when it cannot be reached.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `ORBIT_DATABASE_URL` | *(required)* | PostgreSQL connection string |
| `ORBIT_ENV` | `development` | `development` logs human-readable text; anything else logs JSON |
| `ORBIT_HTTP_ADDR` | `:8080` | HTTP listen address |
| `ORBIT_LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` |
| `ORBIT_RUN_MIGRATIONS` | `true` | Apply pending migrations at startup |
| `ORBIT_SHUTDOWN_TIMEOUT` | `10s` | Grace period for in-flight requests on SIGTERM/Ctrl+C |
| `ORBIT_DB_MAX_CONNS` | `10` | Connection pool cap (Aiven free Postgres allows 20 in total) |

## Public demo image (Tier 2, deployment spike)

`cmd/orbit-demo` is the single-process composition for the Render free container (ADR-0003): the
API edge listens on `$PORT` and the other four services listen on loopback. In Phase 1 it is the
deployment-spike skeleton — Core is real, the other three are health-only stand-ins, plus an SSE
telemetry stub and a single-flight burst trigger. See [`deploy/demo/README.md`](deploy/demo/README.md)
for the Render settings and environment variables.

```sh
docker build -f deploy/demo/Dockerfile -t orbit-demo .
docker run --rm -p 18080:10000 \
  -e ORBIT_DATABASE_URL='postgres://orbit:orbit@host.docker.internal:54320/orbit?sslmode=disable' \
  orbit-demo
# then: curl http://localhost:18080/healthz
#       curl -N http://localhost:18080/demo/events
#       curl -X POST http://localhost:18080/demo/burst
```

## Tests

```sh
go test ./...                                        # unit tests only
```

PostgreSQL integration tests (migrations) run when `ORBIT_TEST_DATABASE_URL` points at a
**dedicated scratch database**; the tests drop and recreate the `core` schema and the
`public.schema_migrations` table there:

```sh
docker compose -f deploy/compose.yaml exec postgres createdb -U orbit orbit_test
# PowerShell:
$env:ORBIT_TEST_DATABASE_URL = 'postgres://orbit:orbit@localhost:54320/orbit_test?sslmode=disable'
go test -count=1 -race ./...
```

CI (`.github/workflows/ci.yml`) runs formatting, `go vet`, all tests (with a PostgreSQL service
container) and a build on every push to `main` and every pull request.
