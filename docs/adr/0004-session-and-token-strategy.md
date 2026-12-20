# ADR-0004: Session and token strategy

- **Status:** Accepted — 2026-12-20
- **Date:** 2026-12-20
- **Deciders:** Favour Opia
- **Related:** ADR-0001, D-18, D-32, D-33; FR-02, FR-03, FR-05, NFR-06, NFR-13; UC-18

## Context

Every human request enters through the API edge, is authenticated once, and is then evaluated inside
exactly one tenant (FR-02). Three actors need credentials: tenant users (dashboard), platform
administrators (no tenant), and vehicle devices (Phase 5, one vehicle, no business reads).

The dashboard (`orbit-fe`, D-32) is a long-lived single-page application: a dispatcher may keep it
open for a full shift, across several tabs, with a live stream on one of them. Four events must take
effect *immediately*, not eventually:

- **Logout**, including "log out everywhere".
- **Suspension of a tenant** (UC-18): "all credentials and grants revoked immediately".
- **Deactivation or role change of a user** (FR-03). A demoted dispatcher must lose dispatcher rights
  on the next request, not on the next token refresh.
- **Revocation of a grant** (D-10), which is a database fact checked per request anyway.

Two architectural facts constrain the choice:

1. **The edge never touches the database** (ADR-0001, D-23). Every read and write goes through Core.
   There is therefore no request that avoids Core.
2. **Postgres row-level security is adopted** (Phase 2 decision Q-02). Every transaction sets
   `app.tenant_id`, and that value must come from a source the database can vouch for. A tenant id
   copied from a token claim will faithfully isolate a *suspended* tenant's rows — isolation holds,
   freshness does not.

The decision is not "which token format is modern". It is: **where does the session live, and how
long can a stale permission survive?**

## Options considered

| Option | Shape | Pros | Cons |
|---|---|---|---|
| **A** | Opaque bearer token, 32 random bytes, stored as SHA-256 in `core.sessions`; resolved per request by joining session → user → tenant | Revocation is a row update, effective on the next request; role and tenant status are always current; logout-everywhere and an "active sessions" screen are natural; no signing key to rotate, no algorithm-confusion class of bug; no refresh machinery | One indexed lookup per request; the edge cannot reject a forged token before Core sees it; needs a cleanup path for expired rows |
| **B** | JWT access token (15 min) + rotating opaque refresh token | Edge verifies the access token locally; stateless; standard SPA pattern | Revocation is delayed up to the access TTL, which contradicts "immediately" in UC-18 and leaves a demoted user with stale rights; refresh rotation across tabs needs a grace window, which is server state again; adds key management, rotation and reuse detection |
| **C** | JWT access token plus a per-request epoch/version check in Core | Keeps the JWT shape and restores freshness | The epoch check is a database read, so it pays the same cost as option A while keeping all of JWT's complexity; strictly worse than A for this topology |

## Decision

We will use **opaque bearer tokens** (option A).

- **Format:** 32 bytes from a CSPRNG, base64url encoded. The database stores only the SHA-256 hash;
  the plaintext is returned once at login and never logged.
- **Transport:** `Authorization: Bearer <token>` on every request. Not a cookie: the dashboard will be
  served from Vercel while the API runs on Render, so a cookie would be cross-site (`SameSite=None`),
  which browsers increasingly restrict, and would add CSRF handling. A header keeps the API simple.
- **Lifetime:** 12 hours, slid forward on use (`expires_at` extended when less than 6 hours remain).
  A long lifetime is safe *because* the token is revocable; the alternative — a 15-minute token that
  cannot be revoked — has a worse worst case.
- **Resolution:** one query per request joins `sessions → users → tenants` and returns user id, role,
  tenant id, user status and tenant status. That single query is also what supplies `app.tenant_id`
  for RLS, so the lookup is not extra work bolted onto the request; it is the first step of every
  transaction.
- **Revocation:** logout deletes the row; logout-everywhere and suspension delete all rows for the
  user or tenant; deactivation does the same. A role change needs no revocation because the role is
  read live.
- **Devices (Phase 5):** a separate credential type bound to one vehicle (FR-05), hashed the same way,
  with no tenant-user privileges. It is never a session.
- **Platform administrators:** their own table and their own session rows; a platform session carries
  no tenant, and every tenant-scoped query requires one.

## Consequences

- **Positive:**
  - Suspension, logout, deactivation and role changes are effective on the next request. The security
    property the product advertises is true by construction rather than by a timer.
  - The same lookup that authenticates also produces the tenant id for row-level security, so there is
    one trusted source for tenancy instead of two (claim and row).
  - The "active sessions" view in the dashboard is a plain query, not a new subsystem.
  - No signing key in the environment, no rotation runbook, no algorithm pinning, no clock-skew edge
    cases.
  - Long sessions are safe, which is what a shift-long dashboard actually needs.
- **Negative:**
  - One indexed lookup per request. At the 200 rps target this is roughly 2% of one core; the public
    demo runs below 1 rps. It is a real cost, measured rather than assumed.
  - The edge cannot reject a forged token without asking Core. It still rejects malformed requests and
    rate-limits; a forged token costs one 401.
  - Expired session rows accumulate until cleaned. A lazy delete on login is sufficient at this scale.
  - The token is opaque, so the client cannot read its own expiry or role from it. The dashboard asks
    `/v1/me` instead — which is the correct behaviour anyway, because a client must never be the
    authority on its own permissions.
- **Revisit if:**
  - The edge must answer authenticated requests without Core (for example a separate read path), at
    which point a short-lived signed token becomes worth its revocation window.
  - A third-party identity provider or SSO is introduced; OIDC brings its own token format and the
    session table becomes the link between the provider's identity and an ORBIT tenant.
  - The session lookup becomes a measured bottleneck, in which case the fix is a short-TTL cache in
    front of it (Phase 4, Redis) with an explicitly accepted revocation window — not a format change.

## Alternatives rejected — and why

**Option B — JWT access + rotating refresh.** This is the right default when many services must verify
identity independently, when the edge must answer without a shared database, or when a third-party
provider issues the token. None of those holds: there is one Core, one database, and every request
already reaches Core. In this topology a JWT saves an indexed query, not a network hop. Against that,
it delays revocation by the access TTL and forces refresh-rotation handling — including the
simultaneous-refresh race across tabs, which needs a grace window that is itself server-side state.
The stateless property is real and valuable; it simply does not buy anything this architecture needs.

**Option C — JWT plus an epoch check.** It keeps the token format and adds a per-request database read
to restore freshness. That is option A's cost with option B's complexity, so it is strictly dominated.
