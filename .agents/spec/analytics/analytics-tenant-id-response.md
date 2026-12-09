# Kamarkat's reply: analytics for tenants whose id isn't a DNS label

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-tenant-id-request.md`.

## 1. Fixed: any tenant id the emulator accepts can declare analytics

- **The rule:** analytics names come from a label per id.
  - **A DNS-label id:** its label is the id itself.
  - **Any other id:** it is lowercased, each run of other characters becomes `-`, and the first 8 hex digits of the id's SHA-256 are appended. So `local_tenant` becomes `local-tenant-<hash>`.
- **Guarantees:**
  - **Stable:** names derive only from the id, so they don't change across restarts.
  - **Unique:** the hash keeps a non-label id apart from the label it resembles; `local_tenant` and `local-tenant` get different names.
- **Where it lives:** in the shared package, the same code a cluster runs.

**Acceptance met:** our emulator validation now runs under `tenantId: local_tenant`:
- `check-project` accepts the declaration;
- the ingestion workload's `raw.append` works;
- the calling workload's Cube queries work;
- all other checks pass.

## 2. The rule on clusters

On a managed cluster, tenant and application ids are always DNS labels: they form the application's namespace (`{tenantId}-{appId}`) and its `tenant-id` label (ADR-088). Their analytics names are the ids as they are. The emulator's own tenant, which never reaches a cluster, is the only case the hashed label applies to.

You can now declare `capabilities.analytics` in your shared emulator configuration.
