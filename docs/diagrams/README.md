# Diagrams

Architecture diagrams for ORBIT, drawn in draw.io.

| File | What it is |
|---|---|
| `system-context.drawio` | Level 1, editable source. Open at <https://app.diagrams.net> → File → Open from → Device. |
| `context.png` | Exported image of Level 1, for READMEs and portfolio use. |
| `containers.drawio` | Level 2, editable source. |
| `containers.png` | Exported image of Level 2, for READMEs and portfolio use. |
| `delivery-lifecycle.drawio` | Delivery + offer lifecycle. Editable source. |
| `delivery-lifecycle.png` | Exported image of the delivery lifecycle. |
| `obligation-lifecycle.drawio` | Payment obligation lifecycle. Editable source. |
| `obligation-lifecycle.png` | Exported image of the obligation lifecycle. |

The `.drawio` file is the source of truth. Never edit the PNG by hand — change the
source and re-export, or the two drift apart. A diagram you cannot regenerate is a
diagram you cannot defend.

---

## Level 1 — System Context

Shows ORBIT as one box, plus everything outside it that talks to it. Nothing
inside ORBIT appears here. No databases, no queues, no services, no frameworks.

### Notation

One visual variable, one meaning. Reusing a style for two categories is what makes
a diagram ambiguous.

| Visual | Means | Used for |
|---|---|---|
| Solid navy fill, white text, sharp corners | the system | ORBIT |
| Dashed grey outline, no fill, rounded | an organisational boundary | tenant containers |
| Solid light fill, thin grey border, **rounded** corners | a human | platform administrator, dispatcher |
| Solid light fill, thin grey border, **sharp** corners | a machine | vehicle devices |
| Arrow with a label | a flow crossing the system boundary | what each actor sends or receives |

Sharp vs rounded is doing real work: machines are not people. A reader decodes it
without being told.

Deliberate deviation from C4: tenants are drawn as containers. C4 has no concept
of an organisation, and tenant isolation is the defining property of ORBIT — so the
boundary has to be visible on the page.

### The flows

| # | From → To | Label | Why it exists |
|---|---|---|---|
| 1 | Platform administrator → ORBIT | onboard · suspend tenants | Operator lifecycle. Deliberately small: the admin does not touch tenant operational data. |
| 2 | Dispatcher (A) ⇄ ORBIT | create delivery · track status | Tenant A initiates. This is the flow the whole product exists for. |
| 3 | Vehicle devices (A) → ORBIT | location events · 1 Hz | Telemetry. The highest-volume flow in the system. |
| 4 | ORBIT ⇄ Dispatcher (B) | subcontract offer · accept · POD | The cross-tenant flow. Grant-scoped: B sees only the fields A authorised. |
| 5 | Vehicle devices (B) → ORBIT | location events · 1 Hz × 5,000 | Same flow, different tenant, and the number that justifies an event backbone later. |

Two conventions being applied:

- **Types, not instances.** One `Vehicle devices` box stands for thousands of
  devices. The count belongs in the label, not in a wall of shapes.
- **Bidirectional arrows are one flow with two directions**, not two overlapping
  arrows. The label lists both ends. If a pair ever needs three distinct flows,
  split the edge.

### Rule for this level

If a box could be opened up to reveal code, it belongs one level down — in the
container diagram, not here.

---

## Level 2 — Containers

> **Redrawn 2026-12-20 (ADR-0002, ADR-0003):** added the **worker** container, **RabbitMQ**
> (work queue for asynchronous jobs) and **Redis** (derived cache only). Source updated in
> `containers.drawio`; `containers.png` still needs re-exporting from draw.io.
>
> **Deployment note (ADR-0003, 2026-12-16):** the container view does not change. The canonical
> five-container stack runs locally via Compose; the public demo packages the same five services
> into one free Render container and uses Aiven free data services.

Opens the ORBIT box. Shows the long-lived processes we build, the stored state they
share, and the two kinds of traffic. The two-lane shape *is* the argument: if this
diagram were drawn as one row of boxes, it would still be true and would teach
nothing.

### Notation

| Visual | Means |
|---|---|
| Sharp box, pale navy fill, navy border, two-line label | a **container** we build and run |
| Cylinder, same fill | stored state — a database, not a process |
| Amber cylinder | a derived cache — losing it must never lose a fact |
| Dashed grey outline labelled "ORBIT — system boundary" | the line where our code stops |
| Grey rounded box | a human, outside our control |
| Grey sharp box | a machine, outside our control |
| Arrow with a label | a flow between containers, or across the boundary |

Two lines per container: the first names the **responsibility**, the second names the
**technology**. If the technology is ever swapped, the first line must still be true.

### The two lanes

> Commands from people go through the front door. Telemetry from vehicles never does.

| Lane | Enters at | Why |
|---|---|---|
| Command | API edge | Few writers, needs identity, authorisation, tenant scoping, and a response the caller waits for |
| Telemetry | Telemetry ingest | 5,000 writers per second, fire-and-forget, and the caller must not wait on the database |

They meet only at the broker (where the edge subscribes for live updates) and at the
database (where Core reads positions to answer a query). Neither meeting puts a device
behind the front door.

### Containers

| Container | Owns | Why it is separate |
|---|---|---|
| **API edge** | HTTP, identity, tenant scoping, live SSE connections | The only door for humans (D-22). Scales with connected users, not with vehicles |
| **Core** | Deliveries, grants, obligations, audit — and every read that needs authorisation | Holds the writes that must all-or-nothing together (grant + obligation) |
| **Telemetry ingest** | Device credentials, tenant attribution, acceptance | Must absorb 5,000 evt/s and 10× bursts without a human's request waiting behind them |
| **Position projector** | Last known position per vehicle | Allows late events to be dropped by timestamp instead of overwriting a newer position |
| **Worker** | Asynchronous jobs — notifications first | Work that must not make a human request wait; consumes jobs from a queue and can be restarted independently (D-33) |
| **PostgreSQL** | Two schemas: core tables, position table | One writer per schema (D-23); one backup, one transaction boundary, one thing to run |
| **Broker (Redpanda)** | The telemetry stream, partitioned by vehicle | Durability, buffering, replay, per-vehicle ordering (D-21) |
| **RabbitMQ** | Work queue for asynchronous jobs | Jobs need acknowledgment, retry and a dead-letter path, not a replayable event log (D-33) |
| **Redis** | Derived cache: latest positions, idempotency front, rate limits, read cache | Speed only; PostgreSQL stays the sole source of truth (D-33) |

### The flows

| # | From → To | Label | Why it exists |
|---|---|---|---|
| 1 | Platform administrator → API edge | HTTPS · REST | Tenant lifecycle. Draws once: all three humans use the same door |
| 2 | Dispatcher (A) → API edge | (same door) | Tenant A's commands and queries |
| 3 | Dispatcher (B) → API edge | (same door) | Tenant B's commands and queries — isolation happens *inside*, not at the door |
| 4 | API edge → Core | commands | Authorisation and business rules live here, not in the edge |
| 5 | Core → PostgreSQL | SQL | The transactional writes; the pair that must not half-happen |
| 6 | Vehicle devices → ingest | 1 Hz | The highest-volume flow in the system. The count lives in the device box, not on the arrow |
| 7 | Ingest → Broker | publish | Puts a durable boundary between the device and the database |
| 8 | Broker → projector | consume | Builds the read model in arrival-independent order |
| 9 | Broker → API edge | live positions | The edge holds the browser connections; it subscribes rather than polls |
| 10 | Projector → PostgreSQL | SQL | Writes the one row per vehicle that a screen shows on connect |
| 11 | Core → RabbitMQ | jobs (outbox relay) | Writes the job in the same transaction as the fact that caused it; the relay publishes after commit (D-33) |
| 12 | RabbitMQ → Worker | consume | Asynchronous work with acks, retries and a dead-letter queue |
| 13 | Core → Redis | read cache | An optimisation in front of PostgreSQL, never a replacement for it |
| 14 | Projector → Redis | latest positions | The hot read path for current position; the database remains the durable copy |

### Decisions baked into this drawing

Every arrow here is a decision someone can argue with. They are recorded as D-20 to
D-23 in `../requirements.md`, and each deserves a sentence in the ADR for this level.

The one to watch when defending it: **the edge never touches the database.** Reads
reach it through Core, so tenant scoping exists in exactly one place. The price is a
network hop on every read; the thing it buys is that no second implementation of
isolation can drift out of sync.

### Rule for this level

If a box could be opened up to reveal a module or a table, it belongs one level down —
in a component diagram or the schema, not here. Five containers (plus the broker, queue and cache
they depend on) is a choice, not an observation: more than this is a distributed system we cannot
operate on one laptop.

---

## Domain — delivery lifecycle

Not a C4 level. This is the state machine the four containers exist to keep correct.
The requirements never wrote the delivery's states down; drawing them forced decisions
D-24 to D-26, confirmed 2026-12-15.

### Notation

| Visual | Means |
|---|---|
| Rounded, pale navy | a state — stored fact or derived conclusion |
| Rounded, white fill, thick border | a **terminal** state: nothing follows |
| Dashed grey panel | one entity's lifecycle |
| Arrow with a label | a transition, caused by a command or an event |
| Grey italic text | annotation, not a thing |

Filled means still live, unfilled means finished — the same reading as Level 2.

### States

| Entity | State | Stored or derived | Meaning |
|---|---|---|---|
| Delivery | `OPEN` | stored (default) | Created. No vehicle, and an offer may be pending |
| | `ASSIGNED` | stored | Exactly one vehicle is assigned — by A directly, or by B under the grant |
| | `DELIVERED` | stored | POD recorded. Starts the 72 h clock and makes the obligation `DUE` (D-07) |
| | `COMPLETED` | **derived** | Accepted: 72 h after POD with no delivery dispute open (D-16, D-09). Grant authorisation ends here (BR-13) |
| | `CANCELLED` | stored | Cancelled before POD |
| Offer | `OFFERED` | stored | Fixed price, fixed expiry |
| | `ACCEPTED` | stored | Grant and obligation exist; the offer's life is over |
| | `EXPIRED` | **derived** | `expires_at` has passed |
| | `WITHDRAWN` | stored | A pulled it before B accepted |

### Transitions

| # | From → To | On | Rule |
|---|---|---|---|
| 1 | `OPEN` → `ASSIGNED` | assign vehicle | A's own vehicle, or B's through the grant. Exclusive: the loser of a race gets 409 (UC-07) |
| 2 | `ASSIGNED` → `DELIVERED` | POD recorded | Obligation moves to `DUE` (FR-32). Cancellation is refused from here on |
| 3 | `DELIVERED` → `COMPLETED` | 72 h from POD, or A accepts early (FR-42) | Unless a delivery dispute is open - it pauses acceptance and expires with the window (BR-09). Explicit acceptance is final and closes the dispute right |
| 4 | `OPEN` → `CANCELLED` | A cancels | Obligation `CANCELLED`, no fee |
| 5 | `ASSIGNED` → `CANCELLED` | A cancels | Obligation `CANCELLED`; a `CANCELLATION_FEE` born `DUE` **only if B had assigned a vehicle under the grant**. A's own vehicle: no fee (D-17, D-28) |
| 6 | `OFFERED` → `ACCEPTED` | B accepts (idempotent, FR-25) | Grant issued **and** obligation created in `EXPECTED`, one transaction (UC-06). The delivery stays `OPEN` (D-24) |
| 7 | `OFFERED` → `EXPIRED` | expiry passes | No effect on the delivery |
| 8 | `OFFERED` → `WITHDRAWN` | A withdraws | Before acceptance only |
| 9 | `ASSIGNED` → `ASSIGNED` | reassign vehicle (FR-16) | Same state, a different vehicle; history kept. A self-loop on the drawing would add a line and teach nothing |

### What the drawing exposes

- **An offer is not a delivery.** Accepting a subcontract creates a grant and a debt but
  assigns no truck. That is why cancelling right after acceptance is free, and cancelling
  after B commits a truck is not — the fee is attached to B's assignment, not to acceptance
  (and not to A assigning its own vehicle).
- **Three of these states are derived by default, not stored** (`COMPLETED` unless accepted
  early, `EXPIRED`, and on the obligation drawing `OVERDUE`). No scheduler, no stale row; the
  stored facts are only assignment (and reassignment), POD, cancellation, explicit acceptance,
  offer acceptance and withdrawal.
- **The transitions are where other aggregates get written.** `ACCEPTED` writes grant +
  obligation in one transaction. `CANCELLED` from `ASSIGNED` writes obligation +
  cancellation fee. A state diagram that names those writes is a specification; one that
  doesn't is decoration.

### Settled 2026-12-15

1. **Explicit acceptance added** — FR-42, UC-19: A may accept the delivery early. It is final,
   closes the right to dispute the delivery, and is refused while a delivery dispute is open.
   The `confirm` on the drawing is now backed by a requirement; D-26 extended.
2. **Cancelling withdraws an open offer in the same transaction** — D-27, FR-12. The consequence
   is the race rule: B's accept and A's cancel are decided against the delivery, so one wins
   and the other gets 409 — never an accepted offer on a cancelled delivery.
3. **Cancellation fee only when B committed a truck** — D-17/FR-12 clarified 2026-12-15: the
   fee exists only when the assigned vehicle came from B under a grant. A cancelling its own
   assignment owes nobody, so no obligation is created.

---

## Domain — payment obligation lifecycle

Same notation as the delivery lifecycle above. This is the machine the append-only log is
replayed into (D-06, FR-37): each box is a conclusion from recorded events, not a column
someone updates. Drawing it forced decisions D-28 to D-31, confirmed 2026-12-15.

### States

| State | In the log? | Meaning |
|---|---|---|
| `EXPECTED` | recorded | Born when B accepts an offer. Amount and currency fixed; nothing payable yet |
| `DUE` | recorded | POD recorded. Also how a `CANCELLATION_FEE` is born (D-28) |
| `PAYMENT_CLAIMED` | recorded | Payer A records a claim for the full obligation amount, with reference. A claim, not proof |
| `SETTLED` | recorded | Payee B confirms. Terminal |
| `CANCELLED` | recorded | Delivery cancelled before POD. Terminal |
| `DISPUTED` | recorded | Either party raises a delivery-class or payment-class dispute |
| `RESOLVED_PAYABLE` | recorded | Both sides agree money is owed. Not terminal: still needs claim and confirmation |
| `RESOLVED_WAIVED` | recorded | Both sides agree nothing is owed. Terminal |
| `OVERDUE` | **computed** | Not a state and not an event: `DUE` with its derived due date passed, read at query time (D-30, FR-38, D-09) |

### Transitions

| # | From → To | On | Rule |
|---|---|---|---|
| 1 | birth → `EXPECTED` | B accepts the offer | One transaction with the grant (UC-06, FR-31) |
| 2 | birth → `DUE` | A cancels after B assigned a vehicle under the grant | The `CANCELLATION_FEE` (D-28, D-17). No fee for A's own vehicle |
| 3 | `EXPECTED` → `DUE` | POD recorded | The subcontractor's proof, not A's acceptance (D-07, FR-32). Still happens if the grant was revoked after the work (D-11) |
| 4 | `DUE` → `PAYMENT_CLAIMED` | A records a claim | Must equal the full obligation amount; short claim rejected as validation error (D-31, FR-33). ORBIT asserts nothing about money moving (UC-12) |
| 5 | `PAYMENT_CLAIMED` → `SETTLED` | B confirms receipt | Only the payee can settle (BR-08, FR-34, UC-13) |
| 6 | `EXPECTED` → `CANCELLED` | Delivery cancelled before POD | No fee: B committed no truck |
| 7 | `DUE` → `DISPUTED` | Either party raises a dispute | Delivery class: A only, inside the 72 h window. Payment class: B only, never expires (D-16, BR-09) |
| 8 | `PAYMENT_CLAIMED` → `DISPUTED` | B disputes the claim | Payment class: B only, never expires (D-16) |
| 9 | `DISPUTED` → `RESOLVED_PAYABLE` | Both sides agree payable | Bilateral only; a one-sided decision changes nothing (D-08, FR-36). A deadlock may sit here forever (D-14) |
| 10 | `DISPUTED` → `RESOLVED_WAIVED` | Both sides agree waived | Terminal. The debt is gone by agreement, not by platform ruling |
| 11 | `RESOLVED_PAYABLE` → `PAYMENT_CLAIMED` | A records a claim | Same full-amount rule (D-31). Resolution says what is owed; it does not move money (D-29) |

### What the drawing exposes

- **Why one obligation is born `DUE` and the other `EXPECTED`.** `EXPECTED` means "the debt
  exists but the condition for paying it has not happened yet." For a subcontract, acceptance
  creates the debt and POD is the condition (D-07). For a cancellation fee, the condition *is*
  the cancellation - there is no future event to wait for - so it is born `DUE` (D-28). Same
  machine, two entry points.
- **A claim is not settlement.** `PAYMENT_CLAIMED` is A saying "I paid"; `SETTLED` is B saying
  "received". Separating them is what stops ORBIT from acting as a payment system (D-05, BR-08).
- **One disputed box, two doors.** `DISPUTED` is reached from `DUE` (delivery class inside the
  72 h window, or payment class any time) and from `PAYMENT_CLAIMED` (the payee disputes the
  claim). Once disputed, only both sides agreeing moves it (D-08, D-14).
- **Resolution is not settlement.** `RESOLVED_PAYABLE` still goes through claim and confirmation
  before `SETTLED` (D-29). `RESOLVED_WAIVED` is terminal.
- **`OVERDUE` is a question, not a state.** No row flips, no scheduler. Nothing in the log
  changes when time passes (D-09).

### Decisions from this drawing (confirmed 2026-12-15)

- **D-28** — a `CANCELLATION_FEE` is born `DUE`, never `EXPECTED`; the event that makes it
  payable is the cancellation itself.
- **D-29** — a dispute resolved payable does not settle the obligation: the payer still records
  a claim and the payee still confirms. `RESOLVED_WAIVED` is terminal.
- **D-31** — a payment claim must equal the full obligation amount; partial claims are rejected
  as a validation error, not stored as a state. Partial payments are out of scope for v1.
- **D-17 amended / FR-12** — a cancellation fee exists only when B had assigned a vehicle under
  the grant; cancelling A's own assignment creates no obligation.
- **D-30** — the term is fixed at birth; `due_at` is derived from trigger + term (POD + agreed
  days for a subcontract obligation, cancellation + term for a fee). The cancellation fee's term
  is **0 days - due immediately** (confirmed 2026-12-15). `OVERDUE` stays computed at read time.

---

## Data model — Phase 2 (core schema)

Source: `data-model-phase2.drawio` (PNG export pending). It shows the 18 tables of the `core` schema
grouped by area — identity and tenancy, fleet, deliveries/offers/grants, money and disputes, audit and
idempotency. Full DDL and rationale live in `../design/phase2-core-design.md` §5.

Every tenant-owned table carries `tenant_id`, because row-level security checks it on every
transaction (Q-02). Relations are many-to-one toward the referenced primary key unless marked unique:

| From | To | Cardinality | Why it matters |
|---|---|---|---|
| `users`, `vehicles`, `drivers`, `deliveries`, `offers`, `grants`, `obligations`, `disputes`, `audit_events` | `tenants` | many → one | The isolation boundary; a row never belongs to two tenants |
| `sessions` | `users`, `tenants` | many → one | One session is one login; revocation is deleting rows |
| `device_credentials` | `vehicles` | many → one, **one active** per vehicle | Partial unique index on `revoked_at IS NULL` (FR-05) |
| `assignments` | `deliveries`, `vehicles`, `grants` | many → one, **one open** per vehicle and per delivery | The unique partial indexes are what make 100-way assignment races produce one winner (NFR-05) |
| `offers` | `deliveries`, `tenants` (from/to) | many → one | At most one `OPEN` offer per delivery per invitee |
| `grants` | `offers` | one → one | `offer_id` unique makes offer acceptance idempotent (FR-25) |
| `grants` | `deliveries`, `tenants` (grantor/grantee) | many → one | One delivery's permission for one other tenant; no delegation (D-13) |
| `obligations` | `deliveries`, `tenants` (payer/payee) | many → one | Money is owed between exactly two tenants on one delivery |
| `obligation_events` | `obligations` | many → one | Append-only; status is the latest event, read through a view (Q-04) |
| `payment_claims` | `obligations` | many → one | Claim amount must equal the obligation amount (D-31) |
| `disputes` | `deliveries`, `obligations` (payment class only) | many → one | Delivery disputes never point at an obligation; payment disputes always do |
| `dispute_consents` | `disputes`, `tenants` | one per party | Both parties consenting to the same decision resolves it (D-08) |
| `idempotency_keys` | `tenants` | composite PK (tenant, key) | Stored in Postgres so a crash cannot duplicate an effect (Q-03) |

Two relationships are deliberately absent from the drawing: a vehicle has no stored `assigned` status
(it is derived from open assignments), and an obligation has no stored status column (it is derived
from its event log).

---

## Export recipe

1. File → Export as → PNG.
2. Size: **Diagram**, Look: **Light**, Transparent background: off.
3. More options → Border width **10–20** so labels never touch the frame.
4. File name: `context.png`, then move it into this folder.

Export with the light look even if you work in dark mode, or the portfolio copy
will arrive tinted.
