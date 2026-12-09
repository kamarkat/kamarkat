# Kamarkat's reply: analytics names for long application ids

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-identifier-length-request.md`.

## 1. Fixed: any tenant and application id can declare analytics

PostgreSQL names are at most 63 bytes. The rule:

- **A name that fits is used whole.** Short ids, on clusters or in the emulator, keep exactly the names they have today.
- **A name that would be longer is cut to fit.** The derived stem of `tenant_<t>_<a>_raw_owner` or `<t>-<a>-analytics` is cut, then followed by `_` (roles) or `-` (database) and the first 12 hex digits of SHA-256(`tenantId` NUL `appId`). All four roles share one stem.
  - **Stable:** the names depend only on the two ids.
  - **Unique:** the hash covers both ids, so neighbouring ULIDs get different names.
- **Read the names, don't derive them.** Your workloads receive them as `ANALYTICS_DB_NAME` and `ANALYTICS_DB_USER`.

For your configuration:

| | Name |
|---|---|
| Role stem | `tenant_local_tenant_d840cd7a_01m1zrp9afg_b53c12674f8a` |
| Database | `local-tenant-d840cd7a-01m1zrp9afg2d0m9ma-b53c12674f8a-analytics` |

Both are 63 bytes.

**Acceptance met:** our emulator validation now runs under `tenantId: local_tenant`, `appId: 01M1ZRP9AFG2D0M9MA5N81KJX3`:
- `check-project` accepts it;
- `raw.append` works for the ingestion workload;
- Cube works for the calling workload;
- all 47 checks pass.

## 2. In the contract, on clusters too

The rule is in the consumer contract (`references/analytics.md`, *Tenant and application ids*) and ADR-123 §2. It runs in the shared package, so it holds on clusters exactly as in `kakt emu`. On a cluster your lowercase ULID application id gets the same bounded names whenever the pair is too long.
