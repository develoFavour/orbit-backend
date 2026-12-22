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

$env:ORBIT_DATABASE_URL = 'postgres://orbit:orbit@localhost:54320/orbit?sslmode=disable'
$env:ORBIT_BOOTSTRAP_ADMIN_EMAIL = 'platform@orbit.test'
$env:ORBIT_BOOTSTRAP_ADMIN_PASSWORD = 'platform-password-1234'
go run ./cmd/core
```

Leave that terminal running. The API listens on `http://localhost:8080` and applies pending migrations on startup.

The bootstrap variables create the first platform administrator if that email does not exist yet. If you use different values, edit `platformEmail` and `platformPassword` in the Postman environment to match.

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
4. **03 - Tenant users and roles**
   - **Create dispatcher user** saves `memberId`.
   - **List tenant users**, **Change user role**, and the helper **Reactivate or change role back to dispatcher**.
5. **04 - Fleet: vehicles** — register (saves `vehicleId`), list, get, update status.
6. **05 - Fleet: device credentials** — issue (secret shown once), revoke.
7. **06 - Fleet: drivers** - register (attaches to the current vehicle, saves `driverId`), list.
8. **07 - Role checks (dispatcher)** - logs in the dispatcher, proves read access works and that creating a vehicle returns `403 FORBIDDEN`.
9. **08 - Deliveries and assignments**
   - **Return vehicle to available** resets the vehicle after the fleet folder left it in maintenance.
   - **Create delivery** and **Create second delivery** run as the dispatcher and save `deliveryId` and `secondDeliveryId`.
   - **Assign vehicle to delivery** saves `assignmentId`; **Get vehicle after assignment** shows `assigned: true` derived from the open assignment.
   - **Assign same vehicle to second delivery** proves the conflict is `409 VEHICLE_ALREADY_ASSIGNED`.
   - **Register second vehicle** and **Reassign delivery to second vehicle** show reassignment with the old row preserved as history.
   - **Release assignment** returns the delivery to `OPEN`; **Get delivery after release** shows the history intact; **Delivery timeline** shows `delivery.created`, `delivery.assigned`, `delivery.reassigned` and `delivery.released`.
10. **09 - Sign out and suspension** - logout revokes the tenant token; suspend revokes all tenant sessions and device credentials and blocks login. Run suspension last.

You can also use the Collection Runner to run the whole collection in order. Each request has small tests that show pass/fail in the Postman response pane.

## Trying idempotency by hand

Create vehicle, create driver, create user, update vehicle, update user, suspend, create delivery, and create/release an assignment accept an optional `Idempotency-Key` header. The collection sends a fresh `{{$guid}}` each time so ordinary runs do not collide.

To see replay:

1. Send **Register vehicle** with a fixed key: replace `{{$guid}}` in the `Idempotency-Key` header with, for example, `demo-vehicle-1`.
2. Send the exact same request again with the same key and same body → same response, no second vehicle, no second audit row.
3. Change the plate or capacity while keeping `demo-vehicle-1` → `409 IDEMPOTENCY_KEY_REUSED`.

One-time-secret routes (login, activation, platform login, onboarding, issuing a device credential) deliberately refuse an `Idempotency-Key` with `400 IDEMPOTENCY_NOT_SUPPORTED`.

## Resetting for another run

Onboarding generates a new slug each time, so you can run the collection repeatedly without deleting anything. If you want a completely clean database:

```powershell
docker compose -f deploy/compose.yaml down -v
docker compose -f deploy/compose.yaml up -d --wait
```

Then start the server again and repeat the flow.

## Current branch note

The identity, login, user-management, and platform endpoints are already on `main`. The fleet endpoints (vehicles, drivers, device credentials) are committed on `feature/fleet-management`. Deliveries and assignments are committed on `feature/deliveries-and-assignments`, which is stacked on the fleet branch, so run the server from that branch to see the delivery folder work. Neither branch is merged yet: both are waiting for their explain-back checks. The public Render demo will not have these routes until they are merged and deployed; if you point Postman at the demo, change `baseUrl` and the platform credentials in the environment to the demo's values.
