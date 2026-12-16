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

## Running locally

Phase 1 is building the local environment. Run instructions will be added here as the Compose
file, migrations and services land.
