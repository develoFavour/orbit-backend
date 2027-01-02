# Testing ORBIT with Postman

There is no UI yet. Postman is the first client you can click through to see the API working.

## Files that matter

Keep these two single-file JSON exports and import them into Postman:

- `ORBIT.postman_collection.json` — every endpoint that exists today.
- `ORBIT.local.postman_environment.json` — local server address, bootstrap admin login, and variables the requests fill in as you go.

If Postman offers to convert or sync the collection into its newer folder-of-YAML format, decline it for this repository. That format creates a folder named `ORBIT Backend API/`, an `.environment.yaml` file, and `.postman/` plus `postman/` folders at the repo root. Those are Postman workspace files, not the simple export files. The JSON files in this folder are the source of truth.

## 1. Start the local server

From the repository root in PowerShell:

```powershell
# PostgreSQL container (already running is fine)
docker compose -f deploy/compose.yaml up -d --wait

# First time only: create your local config file, then add the bootstrap admin values
# (see .env.example). The service loads .env automatically.
Copy-Item .env.example .env

go run ./cmd/core
```

Leave that terminal running. The API listens on `http://localhost:8080` and applies pending migrations on startup.

The bootstrap variables create the first platform administrator if that email does not exist yet. If you use different values, edit `platformEmail` and `platformPassword` in the Postman environment to match.

Without `ORBIT_BREVO_API_KEY` the server uses a log-only mailer: after signup, the verification email and link appear in this terminal (look for `verification email (dev log mailer)`). To send real email, set `ORBIT_BREVO_API_KEY`, `ORBIT_EMAIL_FROM_ADDRESS`, `ORBIT_EMAIL_FROM_NAME` and `ORBIT_APP_URL` in `.env`; the sender domain must be verified in Brevo (Gmail/Yahoo addresses cannot send authenticated mail).

## 2. Import into Postman

1. Open Postman → **Import** → select both JSON files from this folder.
2. Select the **ORBIT Local** environment in the top-right environment selector.
3. Open the collection **ORBIT Backend API**.

If you do not see the environment selector, open **Environments** in the left sidebar, select **ORBIT Local**, and make sure its variables are filled in.

## 3. Run it in order

The requests are ordered and use scripts to save ids and tokens into the environment.

1. **00 - Health** — check `/healthz` and `/readyz`.
2. **01 - Platform administration**
   - **Platform login** saves `platformToken`.
   - **Onboard tenant** generates a fresh tenant slug and admin email, creates the tenant, and saves `tenantId`, `adminId`, and the one-time `activationSecret`.
   - **List tenants** and **Platform audit events** are read-only checks.
3. **02 - Tenant login and activation**
   - **Activate first tenant admin** uses the secret from onboarding and saves `tenantToken`.
   - **Who am I** shows the tenant and role read from the session token.
   - **Tenant login** is available later if you need a fresh token.
4. **02b - Self-service onboarding** (the normal path; run it after 02 to switch to the new workspace, or instead of 01-02 to onboard with only a signup)
   - **Sign up a company (pending verification)** creates a unique pending workspace and invited admin with a short form (work email, password, company name, country, terms acceptance) and saves `tenantSlug`, `tenantId`, `adminEmail`. It never returns the verification token.
   - Get the token: in local development without `ORBIT_BREVO_API_KEY`, copy the verification link from the server log (`LogMailer`) and paste the token into the Postman environment variable `onboardingToken`; with Brevo configured, open the email and paste the token from the link. Then run **Verify email (activate workspace)**. It returns 200 and activates the workspace without opening a session.
   - **Resend verification email (generic 202)** always answers 202. Right after signup it is inside the 60 s cooldown and sends nothing; after the cooldown it issues a new token and invalidates the previous one. Missing or wrong input still returns 400.
   - **Sign in first admin** logs in with the email and password from signup and saves `tenantToken`; before verification login returns `403 TENANT_PENDING_VERIFICATION`.
   - **Get onboarding state and checklist** shows the incomplete profile and the four derived checklist items.
   - **Update onboarding profile (step 1: admin name)** saves `full_name`; the profile is still incomplete. **Complete onboarding profile (idempotent)** fills the required company fields plus optional legal name and fleet size band and reports `profile_complete: true`. The optional `Idempotency-Key` replays the stored response on repeat.
   - The public onboarding routes are limited to 5 signups per 10 minutes per client IP locally (in-process limiter); repeated Collection Runner runs might hit `429 RATE_LIMITED` with `Retry-After`.
5. **03 - Tenant users and roles**
   - **Create dispatcher user** saves `memberId`.
   - **List tenant users**, **Change user role**, and the helper **Reactivate or change role back to dispatcher**.
6. **04 - Fleet: vehicles** — register (saves `vehicleId`), list, get, update status.
7. **05 - Fleet: device credentials** — issue (secret shown once), revoke.
8. **06 - Fleet: drivers** - register (attaches to the current vehicle, saves `driverId`), list.
9. **07 - Role checks (dispatcher)** - logs in the dispatcher, proves read access works and that creating a vehicle returns `403 FORBIDDEN`.
10. **08 - Deliveries and assignments**
   - **Return vehicle to available** resets the vehicle after the fleet folder left it in maintenance.
   - **Create delivery** and **Create second delivery** run as the dispatcher and save `deliveryId` and `secondDeliveryId`.
   - **Assign vehicle to delivery** saves `assignmentId`; **Get vehicle after assignment** shows `assigned: true` derived from the open assignment.
   - **Assign same vehicle to second delivery** proves the conflict is `409 VEHICLE_ALREADY_ASSIGNED`.
   - **Register second vehicle** and **Reassign delivery to second vehicle** show reassignment with the old row preserved as history.
   - **Release assignment** returns the delivery to `OPEN`; **Get delivery after release** shows the history intact; **Delivery timeline** shows `delivery.created`, `delivery.assigned`, `delivery.reassigned` and `delivery.released`.
11. **09 - Collaboration: offers, grants, shared delivery**
    - **Onboard second tenant**, **Activate second tenant admin**, **Create second tenant dispatcher**, **Login second tenant dispatcher** and **Register second tenant vehicle** set up tenant B and save `tenantBId`, `tenantBToken`, `memberBToken` and `betaVehicleId`.
    - **Create offer to tenant B** (tenant A dispatcher) fixes price, term and expiry and saves `offerId`; **Tenant B inbox lists offer** and **Tenant A outbox lists offer** show the two views.
    - **Tenant B accepts offer (first time: 201)** creates the grant and subcontract obligation in one transaction and saves `grantId` and `obligationId`; **Tenant B repeats accept (idempotent: 200)** returns the same pair.
    - **Get grant as tenant A** shows metadata and the allow-list; **Tenant B reads shared delivery projection** shows only `id` plus allow-listed fields (no `declared_value_minor`); **Tenant B cannot use owner delivery endpoint** proves `/v1/deliveries/{id}` stays owner-only (`404`).
    - **Tenant B assigns own vehicle under grant** saves `grantAssignmentId`; **Tenant A sees grantee assignment** shows the tenant B row and grant; **Tenant A releases grantee assignment** returns the delivery to `OPEN`.
    - **Tenant A revokes grant** soft-drains it; **Tenant B still reads shared delivery while draining** succeeds with grant status `REVOKED`; **Revoked grant blocks new assignment (conflict)** returns `409 GRANT_REVOKED`; **Delivery timeline shows collaboration** lists the cross-tenant audit actions in tenant A's timeline.
    - **Create offer on second delivery**, **Tenant B declines offer**, **Create replacement offer after decline** and **Tenant A withdraws replacement offer** show the decline and withdrawal paths.
12. **10 - Fulfilment and money**
    - **Create delivery for fulfilment**, **Create fulfilment offer to tenant B**, **Tenant B accepts fulfilment offer** and **Tenant B assigns vehicle under fulfilment grant** set up a fresh cross-tenant delivery with an active grant and assignment (folder 09 ends with a revoked grant, so POD needs a new one). The accept response shows the subcontract obligation in `EXPECTED` (the raw event log still records `BORN`).
    - **Tenant B records proof of delivery (POD)** sends `completed_at`; the delivery becomes `DELIVERED` with `pod_at`, the assignment closes, and the obligation moves to `DUE` with `due_at = pod_at + term_days` and `overdue` computed at read time.
    - **Tenant A lists obligations as payer** and **Tenant B lists obligations as payee** show the two sides of the same list with derived status, `due_at` and `overdue`; **Tenant A gets obligation detail** shows the raw events `BORN` and `DUE` and no claims yet.
    - **Tenant B tries to claim payment (forbidden)** proves only the payer can claim (`403`). **Tenant A records payment claim** sends the full amount and a reference, saves `fulfilmentClaimId`, and moves the obligation to `PAYMENT_CLAIMED` (raw `CLAIMED`). **Tenant A tries to confirm settlement (forbidden)** proves only the payee can confirm (`403`).
    - **Tenant B confirms settlement** moves the obligation to `SETTLED`; **Tenant B repeats confirm (idempotent)** returns the same `SETTLED` state without a new event. **Tenant A gets settled obligation detail** shows all four raw events and the single claim. **Delivery timeline shows fulfilment and money** lists `delivery.pod_recorded`, `obligation.due`, `obligation.claimed` and `obligation.settled` in tenant A's timeline.
13. **11 - Sign out and suspension** - logout revokes the tenant token; suspend revokes all tenant sessions, device credentials and grants where the tenant is grantor or grantee, and blocks login. Run suspension last.

You can also use the Collection Runner to run the whole collection in order. Each request has small tests that show pass/fail in the Postman response pane.

## Trying idempotency by hand

Create vehicle, create driver, create user, update vehicle, update user, update the onboarding profile, suspend, create delivery, create/release an assignment, create/accept/decline/withdraw an offer, revoke a grant, submit a POD, record a payment claim, and confirm settlement accept an optional `Idempotency-Key` header. The collection sends a fresh `{{$guid}}` each time so ordinary runs do not collide. Accepting an already accepted offer returns `200` with the same grant and obligation even without a key; the first acceptance returns `201`. Confirming an already settled obligation also returns `200` with the same state even without a key.

To see replay:

1. Send **Register vehicle** with a fixed key: replace `{{$guid}}` in the `Idempotency-Key` header with, for example, `demo-vehicle-1`.
2. Send the exact same request again with the same key and same body → same response, no second vehicle, no second audit row.
3. Change the plate or capacity while keeping `demo-vehicle-1` → `409 IDEMPOTENCY_KEY_REUSED`.

One-time-secret and public onboarding routes (signup, verify-email, resend-verification, login, activation, platform login, platform onboarding, issuing a device credential) deliberately refuse an `Idempotency-Key` with `400 IDEMPOTENCY_NOT_SUPPORTED`.

## Resetting for another run

Onboarding generates a new slug each time, so you can run the collection repeatedly without deleting anything. If you want a completely clean database:

```powershell
docker compose -f deploy/compose.yaml down -v
docker compose -f deploy/compose.yaml up -d --wait
```

Then start the server again and repeat the flow.

## Current branch note

All thirteen folders (00-11, including 02b self-service onboarding, 09 collaboration and the new
10 fulfilment and money) are present on `feature/fulfilment-and-money`. Folders 00-09 and 11 were
merged to `main` by fast-forward at `3244484` on 2026-12-28 (identity, users, platform admin,
vehicles, device credentials, drivers, role checks, deliveries/assignments, offers/grants/shared
projection, self-service onboarding, and the former folder 10 sign-out/suspension, now 11). Folder
10 adds POD, obligation list/detail, payment claims and payee confirmation. The public Render demo
auto-deploys `main`; if you point Postman at the demo before folder 10 is merged, change `baseUrl`
and the platform credentials in the environment to the demo's values and expect folder 10 to be
missing. The M2 fleet, M3 delivery and M5 fulfilment/money explain-back drills are still open; M4
and M4b passed 2026-12-28, and merging did not mark the open drills passed.
