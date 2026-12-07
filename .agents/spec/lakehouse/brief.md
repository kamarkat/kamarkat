# Brief: the lakehouse capability (ADR-118 revision 4)

**Date:** 2026-12-07
**Design source:** `docs/adr/118-the-spoke-runs-a-governed-iceberg-lakehouse.md`, revision 4 (commit `26e3bce0`). Read it in full before starting. Where this brief and the ADR disagree, the ADR wins; report the disagreement.
**Replaces:** the inline lakehouse brief of 2026-12-07 (steps L1–L5). Its L1 bug list is carried into K1 below; its L3 manifest list and L5 acceptance are replaced.
**Depends on:** ADR-120's tenant-database work (D1–D7) for `databases[]`, the `CONNECT` revocation and the replication role; the parity brief's W5 (CAPD) for a managed cluster on `kakt local`.

## Goal

Deliver the lakehouse as a selectable box capability:

- **On the hub, only while `capabilities.lakehouse.enabled`:** Lakekeeper and its OpenFGA, with their metadata in `lakekeeper-db`.
- **On each spoke:** Trino with OPA and the bridge policies, OLake, `analytics-cnpg` and the spoke's lakehouse bucket.
- **hub-operator** reconciles every per-application catalog resource. A lease-locked job on each spoke reconciles OLake's slot, and nothing else.

Then prove ADR-118 §11 on `kakt local`.

## Ownership boundary (do not cross it)

| Resource | Reconciler |
|---|---|
| Capability selection | The box's management values |
| App opt-in and source database key | The app's values, validated against the box's capability |
| Project (one per app), Warehouse and storage profile (one per app per spoke), `_raw`, `tenants`, principals, baseline grants, Managed Access, deactivation, purge | hub-operator |
| Trino catalog and OPA mapping | The spoke's GitOps |
| Projection database, publication, subscription | CNPG |
| OLake worker | The spoke's GitOps |
| OLake's logical slot | The spoke's lease-locked slot job |

- hub-operator never writes a spoke's catalog, mapping, publication, subscription, slot or worker.
- The slot job never touches Lakekeeper.

## Rules

- **Hard failure, no fallbacks.** A missing identity, credential, declaration or key fails with a typed error naming what is missing. No `??` defaults, no optional-with-default.
- **Names are derived once.** Use ADR-118 §2's names. They are composed once and carried as fields; nothing re-derives them.
- **No new component** beyond ADR-118 §1's list. In particular, the Trino catalog set is assembled by ESO and restarts come from Reloader (K7). If that doesn't work at the pinned ESO version, **stop and report**; do not add an assembler.
- **No new controller.** The lakehouse is a capability inside hub-operator's existing capability reconciler family.
- **Commits.** Commit directly to `main`, path-limited (`git commit -- <your paths>`), and never push.
  - Commit only files you changed. Your D5 commit `11d33b57` swept in ADR files you didn't write; don't repeat that.
- **No long runs.** Use unit tests, render tests and targeted checks. The full acceptance run is the RE's (K11).

## Work

### K1 – Split and correct the shared package (no cluster needed)

Split `internal/platform/lakehouse` into:

- **`catalog`:** the Lakekeeper client and desired-state model.
  - **Used by:** hub-operator and `kakt emu`.
  - **No lease.** The controller is the only writer.
  - **Principals come from the declaration.** Remove the hard-coded `oidc~reconciler`, `oidc~executor`, `oidc~olake` and `oidc~maintenance` (`reconciler.go:585-642`).
  - **Baseline grants go only on** the Project, the Warehouse, `_raw` and the `tenants` root. Remove the grants on curated and `_staging` namespaces.
  - **The delete profile is soft,** with a window taken from the declaration. Replace `delete-profile: hard` (`reconciler.go:465`).
  - **Add *deactivate*:** the Warehouse goes inactive, grants are revoked, and everything else is kept.
  - **Add *purge*:** only for a Warehouse that is deactivated and has a purge declared. Delete tables, then the Warehouse, then the prefix, then the Project, and the Project only when the app has no Warehouse left.
  - **Add a per-Warehouse "orphan removal suspended" mark** (ADR-118 §10, recovery points).
- **`slot`:** `PGSlotEnsurer` plus the lease.
  - **Used by:** the spoke's slot job and `kakt emu`.
  - **A run that can't take the `Lease` exits 0 with no changes,** and reports who holds it. Replace the waiting loop at `reconciler.go:154`.
  - **Slot invalidation is recovered in order, checking each step before the next:** stop the worker, recreate the slot, clear OLake's state, start the worker.
- **Tests:**
  - unit tests with a fake Lakekeeper and fake Kubernetes;
  - **redaction:** feed a credential through every log, error, status and condition path, and assert it never comes out.

### K2 – Move the policies

Move `internal/emulator/lakehouse/{opa-bridge,platform.rego}` to one shared embedded location, read by both the emulator and the spoke's OPA. Add `opa test` coverage for the refusals in ADR-118 §11 items 8–9.

### K3 – Declarations

- **Box level:** `capabilities.lakehouse.enabled` (default `false`):
  - in the management values template;
  - in environment-manager's values and schema;
  - in `_global-values.tpl`, so spoke charts can gate on it.
- **App level:** `capabilities.lakehouse` in the universal-tenant chart and the `AINativeSaaS` XRD, carrying:
  - the source database `key`, which must be one of the app's `databases` (ADR-120);
  - the lifecycle state: `active`, `deactivated` or `purge`.
- **The chart refuses `active` while the box's capability is off,** and accepts `deactivated` and `purge`, so a box can be emptied after it's turned off.

### K4 – Hub services

- **`manifests/hub-core-services/lakehouse/`:**
  - Lakekeeper 0.15.1, with OpenBao KV v2 as its secret backend;
  - OpenFGA 1.14.x, with `OPENFGA_MAX_TUPLES_PER_WRITE` ≥ 100;
  - a gateway route at `lakehouse.<hubDomain>` that requires a token from the hub's Zitadel.
- **The boundary-03 entry is gated by the capability,** following credits and billing in `03-platform-services-appset.yaml`.
- **`lakekeeper-db`:**
  - a boundary-02 descriptor gated by the capability;
  - databases `lakekeeper` and `openfga`;
  - owner roles separate from login roles, a pooler, backups, a `lakekeeper-db-metrics` Service, a NetworkPolicy, and a recovery runbook stub.
- **`argocd.argoproj.io/sync-options: Delete=false`** on every stateful or credential resource of the capability (the precedent is `billing-engine/templates/deployment.yaml:227`).
- **Pins go in `manifests/architecture/components.yaml`.**
- **Verify Lakekeeper 0.15.1's KV v2 secret backend before relying on it.** If it isn't there, stop and report.

### K5 – hub-operator: the lakehouse capability

- **Add the lakehouse beside `creditAuthority` and `billingEngine` in `platform_capability.go`.**
  - It has **many declarers**: it doesn't use `ownerAmong` and refuses nobody for being second. Keep the shared marker, identity and secret plumbing.
  - Report the shape you choose before writing it.
- **Reconcile from every declaring app and the spokes it's deployed to:**
  - Projects and Warehouses (names from ADR-118 §2), storage profiles, namespaces, Managed Access and baseline grants, all through K1's `catalog` package;
  - drift repaired and reported as a condition on the app;
  - failures alerted.
- **Provision each spoke's Zitadel clients:**
  - Trino catalog, OPA bridge and maintenance, per spoke;
  - OLake, per app per spoke;
  - the reconciler and the executor, per app, at the app's scope.

  Publish them at their OpenBao scopes.
- **Give Lakekeeper each spoke's lakehouse key** as that spoke's Warehouses' storage credential. When the key rotates, update every Warehouse of that spoke.
- **Record the capability's state** (Enabled, Retained, Disabled) in an object hub-operator owns, listing what remains while Retained.
  - At Disabled, and only then, delete Lakekeeper, OpenFGA and `lakekeeper-db`, in that order.
  - `kakt verify` shows the state.
- **The Lakekeeper admin credential** stays at hub scope and is read only by hub-operator.

### K6 – Spoke data plane (`spoke-catalog`, gated by the capability)

- **Trino 484 and OPA:**
  - catalogs come from the assembled Secret (K7);
  - the query-event listener and its durable store, plus OpenLineage to Loki through Alloy;
  - resource groups and limits (ADR-118 §7).
- **`analytics-cnpg`.**
- **The slot job,** from K1's `slot` package:
  - an ArgoCD sync-hook Job with a backoff limit, and a CronJob;
  - the same image and arguments, one `Lease` per spoke.
- **The lakehouse bucket's `ExternalSecret`,** from `spokes/<spoke>/lakehouse`.
- **NetworkPolicies:**
  - Trino reachable only from data-enabled app backends on the spoke;
  - OLake reaching only `analytics-cnpg`, the hub's Lakekeeper and the bucket.
- **Alerts:**
  - slot-job failure or drift;
  - replication lag over 15 minutes;
  - retained WAL over 50%;
  - an inactive or invalidated slot;
  - a stopped OLake worker.
- **`shared-cnpg` in `providers/hetzner`, `providers/hybrid` and the local provider values:**
  - `wal_level=logical`, `max_replication_slots`, `max_wal_senders` and `max_slot_wal_keep_size=10GB`;
  - fixed `pg_hba` rules keyed on a group role (`+lakehouse_replication`), with no per-tenant entries.

### K7 – Per-app resources on the spoke (universal-tenant / the spoke's tenant pipeline)

- **Catalog and mapping:**
  - Each app's Trino catalog, named `<tenantId>_<appId>` and pointing at `<tenantId>_<appId>_<spoke>`, is its own labelled Secret in `platform-lakehouse`. Its OPA mapping is beside it.
  - **Spike first, and report:** can ESO's Kubernetes provider assemble every labelled catalog into Trino's catalog Secret and OPA's data at the pinned ESO version? Reloader then restarts Trino and OPA when the result changes.
- **The projection database** `<tenantId>-<appId>-<key>-projection` on `analytics-cnpg`.
- **`Publication`** (column allowlist, no `TRUNCATE`, reclaim `delete`) and **`Subscription`** (reclaim `delete`).
- **Replication roles:**
  - `tenant_<tenantId>_<appId>_<key>_sub`, through the `TenantDatabase` composition, with `CONNECT` on the source database only;
  - `tenant_<tenantId>_<appId>_<key>_cdc` on `analytics-cnpg`.
- **The OLake worker:** its startup checks that the slot and publication exist, and never creates them.
- **Maintenance CronJobs,** run as the maintenance identity. Orphan removal refuses a Warehouse marked suspended (K1).

### K8 – Object storage and teardown

- Add `objectstore.LakehouseBucket(cluster)`, named `<spoke>-lakehouse`. Issue the lakehouse key wherever the spoke's other object-storage credentials are issued, into `spokes/<spoke>/lakehouse`.
- **Bucket policies:** every other bucket of the box refuses the lakehouse key.
  - **Local:** use SeaweedFS's per-identity bucket actions.
  - **Cloud:** write it, and list it as "proven on the first cloud spoke".
- **`kakt teardown box`:** add the lakehouse buckets to the deletion list and the final check (`cmd/kakt/teardown_box.go:104-107`, `:182-190`).

### K9 – Images and CI

- The catalog code ships inside the hub-operator image.
- Rename `cmd/lakehouse-reconciler` to reflect that it is the slot job.
- Add its target to `docker-bake.hcl`, built for `linux/amd64` and `linux/arm64`, with a publish workflow.

### K10 – Emulator parity (ADR-119)

`kakt emu`'s `capabilities.lakehouse` uses K1's `catalog` and `slot` packages and K2's policies, with no forked behaviour. Report any binding or manifest change before touching Waypoint's `kamarkat-emu.yaml`: Waypoint's team owns it.

### K11 – Acceptance (the RE, after W5 and ADR-120's D-series)

- **Setup:** on the Mac mini, run `kakt local up` with `capabilities.lakehouse.enabled: true`, plus a `dev` managed cluster through CAPD. Enable data for one example app with `databases: [main]` and `capabilities.lakehouse.key: main`.
- **Deliverable:** ADR-118 §11 items 1–18 as a numbered RE checklist, each with its command and expected result.
- **Mark items 1, 4, 11, 13, 16 and 18** as "repeat on the first cloud spoke before data is enabled", and **not verified** here.

## Order

1. **Now, with no cluster:** K1 and K2.
2. **Next, with render tests and unit tests:** K3 to K10. Run the K7 and K4 spikes first, because each can stop the design.
3. **Last:** K11, once W5 and ADR-120's D-series are in.

## Report back, per step

- commit hashes;
- the tests you added and their results;
- the outcome of each spike;
- anything not verified;
- wording changes for the RE to review (comments, help text, docs), listed rather than made.
