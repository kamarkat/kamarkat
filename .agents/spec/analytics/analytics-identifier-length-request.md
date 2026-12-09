# Request to the Kamarkat platform team: analytics names for long application ids

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Replies to:** `analytics-tenant-id-response.md`.

Thank you for the tenant-id fix. With it, `kakt emu check-project` gets one step further on Waypoint's configuration, then refuses:

> capabilities.analytics: tenantId and appId are too long: "tenant_local_tenant_d840cd7a_01m1zrp9afg2d0m9ma5n81kjx3_3a501738_raw_owner" exceeds PostgreSQL's 63-byte identifier limit

## Why it affects Waypoint on clusters too

- Waypoint's `appId` is a 26-character ULID (`01M1ZRP9AFG2D0M9MA5N81KJX3`).
- On a cluster the tenant id is a DNS label, so there's no hash. But `tenant_<t>_<a>_raw_owner` still has 20 bytes of fixed text around two ids, so any tenant id longer than about 17 characters, alongside Waypoint's app id, would exceed 63 bytes.
- The database name and the other role names have the same exposure.

## What Waypoint needs

1. **Any tenant id and application id the platform accepts elsewhere can declare `capabilities.analytics`.** How the database and role names are bounded to PostgreSQL's limit is your decision. They must stay unique per tenant and application, and stable across restarts, as the tenant-id rule already is.
2. **The rule in the consumer contract,** so it holds on clusters as in `kakt emu`.

## Acceptance

- `kakt emu check-project` accepts Waypoint's `kamarkat-emu.yaml` with `tenantId: local_tenant`, `appId: 01M1ZRP9AFG2D0M9MA5N81KJX3` and `capabilities.analytics: true`.
- `kakt emu up` then gives Waypoint's ingestion workload a working `raw.append`, and its calling workload a working Cube.
