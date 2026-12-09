# Request to the Kamarkat platform team: analytics for tenants whose id isn't a DNS label

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Concerns:** ADR-123 §2 (`<tenantId>-<appId>-analytics` and the `tenant_<t>_<a>_*` roles) under `kakt emu`.

## What happened

Declaring `capabilities.analytics` in Waypoint's `kamarkat-emu.yaml` is refused:

> capabilities.analytics: tenantId "local_tenant" is not a lowercase DNS label

- Waypoint's emulator tenant is `local_tenant`. Every other capability Waypoint uses accepts it: databases, credits, billing, observability, OpenFGA.
- The same id is the seed tenant across Waypoint's local stacks and its development sign-in, so changing it would touch every local workflow and existing local data.

## What Waypoint needs

1. **An application whose tenant id isn't a DNS label can declare `capabilities.analytics`.** How the analytics database and role names are derived from such an id (escaping, hashing or a separate label) is your decision. They must stay unique per tenant and application, and stable across restarts.
2. **A statement of the rule on clusters.** If tenant ids are always DNS labels on managed clusters, please say so, and whether the emulator's tenant is the only case affected.

## Acceptance

- `kakt emu check-project` accepts Waypoint's `kamarkat-emu.yaml` with `tenantId: local_tenant` and `capabilities.analytics: true`.
- `kakt emu up` gives Waypoint's ingestion workload a working `raw.append`, and its calling workload a working Cube, under that tenant.

## Until then

Waypoint tests analytics with a scratch copy of its emulator configuration and a DNS-label tenant. The shared configuration doesn't declare `capabilities.analytics` until this is resolved.
