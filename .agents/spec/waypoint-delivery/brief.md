# Brief: deliver Waypoint's platform requests on `kakt local`

**Date:** 2026-12-07
**Scope:** the **local provider only**: `kakt local` on the Mac mini (32 GB, about 24 GiB for Docker), with a hub cluster and a CAPD managed cluster. Out of scope: `kakt emu`, and every Hetzner or cloud-only proof. Those are listed in §9 and are not verified by this brief.
**This is the only active brief.** It supersedes:
- `.agents/spec/capd/brief.md`;
- the inline parity brief (A1–A6, W1–W6);
- the inline tenant-database brief (D1–D7);
- the lakehouse brief (K1–K11);
- the inline lakehouse brief (L1–L5).

The architect maintains this file and records every change in §11. Report against its section numbers.
**Design sources:** ADR-118 revision 4, ADR-120, Waypoint ADR-070 and ADR-074. Where this brief and an ADR disagree, the ADR wins; report the disagreement.

## 1. Definition of done

On a fresh `kakt local` box on the Mac mini, Waypoint is deployed to a CAPD `dev` managed cluster and has:

1. **Two databases** (ADR-120): `databases: [main, authz]`.
2. **Its own OpenFGA** (Waypoint ADR-074), on the managed cluster, storing its data in `authz`.
3. **The lakehouse** (ADR-118 revision 4, Waypoint ADR-070): the capability turned on for the box, the catalog on the hub, the data plane on the managed cluster, with `main` as the source database.
4. **The delivery contract (§8)**, handed to the Waypoint team.

All four are proven by the gates in §10.

## 2. Status, as of 2026-12-07 (from git)

| Work | State |
|---|---|
| W1 Multi-architecture images | **Done.** `docker-bake.hcl:48` builds `linux/amd64` and `linux/arm64`. Confirm the published images are multi-architecture (part of gate G-A) |
| W2 Phase 1 gate and memory measurement | **Partial.** Findings are in the local-development skill (`5cb08915`); the gate is not passed |
| W3 Local branches as provider values; remove `--profile` | **Done** (`4196daad`); the RE's wording list includes `--profile` mentions in the skill and docs |
| W4 Two `--infra-only` instances plus one full | **Not done** |
| W5 CAPD | **Not started.** No `docker` entry in the provider registry, no local SpokePool |
| W6 Documentation | **Partial** |
| B, tenant databases (ADR-120 D1–D7, B4) | **Committed** (`d87b7d29` … `e88afa82`, B4 `b956ac7d`). Not yet verified on a cluster |
| Spikes C1, D4, D7, D8 | **Reported 2026-12-07.** C1 passes; D7 passes; D4 and D8 ruled (§11 changelog) |
| C, per-app OpenFGA | **Not started.** Needs ADR-121 (§6) |
| D, lakehouse | **Not started** |

## 3. Rules

- **Hard failure, no fallbacks.** Anything missing (identity, credential, declaration, key, database) fails with a typed error naming it. No `??` defaults, no optional-with-default, no unused exports.
- **Provider values, not local code paths (A3).** Local differences are provider values. The render-diff test lists every allowed path, and every runtime-only difference is declared in the substitution report.
- **Names are derived once,** carried as fields, and checked by CEL. Nothing re-derives a name.
- **Single ownership:**
  - hub-operator reconciles only hub resources;
  - the managed cluster's GitOps owns what runs on the managed cluster;
  - the lakehouse slot job owns only OLake's slot.
- **No new component and no new controller** beyond what this brief names. When a spike fails, **stop and report**; don't add a workaround.
- **Commits:**
  - commit directly to `main` and never push;
  - commit with explicit paths, only files you changed (`git commit -- <paths>`). Commit `11d33b57` swept in architect files; don't repeat that;
  - never bypass hooks.
- **No long runs.** Use unit tests, render tests and targeted checks. Full gates are the RE's.
- **Wording.** Don't rewrite comments, help text or docs during implementation. List them for the RE.
- **Secrets.** CI and runtime never get root CA or recovery material, and there is no persistent root token. Teardown never matches by prefix or substring.

## 4. Part A: the local box (prerequisite for everything)

**Decisions, unchanged:**
- **A1:** the target host is the Mac mini.
- **A2:** there is no sizing profile.
- **A3:** local differences are provider values only.
- **A4:** CAPD comes before the Waypoint work.
- **A5:** images are multi-architecture.
- **A6:** no hand-made reductions.
- **Sizing:** the hub uses the cloud hub's values (ADR-111 §3); managed clusters use their `dev` values (`templated-fields.yaml` by `environmentSlug`).

- **A-W2: the Phase 1 gate.**
  - Run `kakt local up` from the published bundle, with no `SKIP_PREFLIGHT`.
  - It must reach `finalize`, and `kakt verify` must pass, including the `grafana-oidc` ExternalSecret.
  - Record peak memory per namespace.
- **A-W3:**
  - Turn every remaining local branch into a provider value.
  - Add the render-diff test (cloud against local; differences only on listed paths).
  - Remove `--profile` and the `Profile` fields from `internal/kakt-cli/local/state.go`.
  - The CoreDNS rewrite and the public CA trust injection (`95c8bb81`) are on the test's allowed list and in the substitution report.
- **A-W4:** two `--infra-only` instances and one full instance on the Mac mini, with the RE handoff.
- **A-W5: CAPD:**
  - mount the Docker socket;
  - add a Docker ClusterClass;
  - add a SpokePool composition under `manifests/providers/local/spokepool/` that passes `008-spokepool-composition-contract.py`;
  - add `docker` to `provider-registry.yaml`;
  - bring up one `dev` managed cluster.
- **A-W5b: the managed cluster reaches the hub.** From inside the CAPD cluster, pods resolve and trust the hub's public names (`*.localtest.me`). Reuse the CoreDNS rewrite and CA trust from `95c8bb81` through the managed cluster's provider values. For JVM workloads (Trino, OLake), deliver a Java truststore the same way; Java ignores `SSL_CERT_FILE`.
- **A-W6:** documentation follows each part. Wording is listed for the RE.

## 5. Part B: tenant databases (ADR-120), verification

The code is committed. What remains:

- **B1:** confirm the pooler's default capacity is set in one place only (the hub XRD).
- **B2:** confirm no consumer of `database.name`, the top-level `pooler`, `poolMode` or `dbOwnerRoleName` remains: `grep` across `manifests/`, `internal/`, `operators/` and `scripts/`.
- **B3, gate G-B on the CAPD managed cluster.** An app declaring `databases: [main, authz]` gets:
  - two databases, `<t>-<a>-main-db` and `<t>-<a>-authz-db`;
  - two roles, each refused `CONNECT` on the other's database and on every other tenant's database;
  - two poolers with the declared capacity;
  - two credential Secrets, one per database, each carrying the direct connection fields and the pooled `url`, and no `<appId>-<key>-pooler-app` Secret;
  - two OpenBao fields.

  An app declaring none gets none, and an old field fails rendering.
- **B4 (do before B3): one credential Secret per database (ADR-120 §2, ruled 2026-12-07).** The `TenantDatabase` composition currently writes two Secrets with the same password.
  - Merge them: `tenant-<appId>-<key>-db-credentials` keeps `host`, `port`, `username`, `password`, `database`, `sslmode` addressing `shared-cnpg-rw` directly, and gains `url`, the encoded pooled URL addressing `<t>-<a>-<key>-pooler`.
  - Remove the `pooler-app` ExternalSecret, `spec.poolerSecretName` from both XRDs and the chart, and every consumer (`scripts/validate-tenant-workloads.sh`, `scripts/README.md`).
  - Don't route the direct fields through the pooler: Waypoint's migrations and graphile_worker need a session, which transaction mode doesn't give.
  - Tests: render and composition diff tests updated in the D7 test files.

## 6. Part C: per-app OpenFGA (Waypoint ADR-074)

**Before C2 starts, the architect writes ADR-121** ("An application declares its own authorizer") from the design below. C1 can start now.

**Design:**
- **Declaration:** the app declares `capabilities.openfga` with its `databaseKey`, which must be one of its `databases` (for Waypoint, `authz`), and with the workloads allowed to call it (for Waypoint, `[sdk]`). Anything else fails rendering. There is no box-level switch: the instance belongs to the app, like its database.
- **Placement:**
  - it's rendered by the universal-tenant chart into the app's namespace on each managed cluster the app runs on;
  - it's a platform-owned workload the app can't edit;
  - OpenFGA is pinned to the same exact 1.14.x as the lakehouse, by digest, with `OPENFGA_MAX_TUPLES_PER_WRITE` of 100;
  - it runs 1 replica in `dev`, sized from `templated-fields.yaml`.
- **Datastore:** PostgreSQL, through the `authz` database's pooler. `openfga migrate` runs as a Job before the Deployment, as the `authz` role.
- **Authentication:** a pre-shared key.
  - hub-operator generates it into the app's OpenBao scope, field `openfga-api-token`, and fails if the declaration names no workload.
  - ESO delivers it to OpenFGA and to the declared workloads, nowhere else.
- **Network:** only the declared workloads reach OpenFGA's HTTP port. Its gRPC and metrics ports are reachable only from Alloy. It's never exposed through a gateway.
- **What the app receives:** a ConfigMap `<app>-openfga` with `OPENFGA_API_URL` and `OPENFGA_MAX_TUPLES_PER_WRITE`, and a Secret `<app>-openfga-token` with `OPENFGA_API_TOKEN`. These are the names Waypoint already reads.
- **Observability:** metrics scraped, and an alert when OpenFGA is down or its migration fails.

**Work:**
- **C1 (spike, now):** does OpenFGA 1.14.x run through CNPG's PgBouncer in transaction mode (prepared statements)? Report the result. If it doesn't, stop: ADR-120 gives every database a pooler, and connecting directly needs a ruling. OpenFGA's migration Job uses the direct fields (B4); only the server is tested through `url`.
- **C2:** add the declaration to the chart and the `AINativeSaaS` XRD, with refusals and render tests.
- **C3:** the migration Job, Deployment, Service, NetworkPolicy, ConfigMap, ExternalSecrets, and the version pin (see D4's rule on where pins and inventory entries go).
- **C4:** hub-operator generates the token, with a unit test.
- **C5, gate G-C:**
  - an app declaring `capabilities.openfga` reaches it with its token, from the declared workload only;
  - another workload in the same namespace is refused by the network;
  - a wrong token is refused;
  - after OpenFGA restarts, its data is still there.

## 7. Part D: the lakehouse (ADR-118 revision 4)

### 7.1 Ownership boundary (don't cross it)

| Resource | Reconciler |
|---|---|
| Capability selection (`capabilities.lakehouse.enabled`) | The box's management values |
| The app's lakehouse declaration (§7.2) | The app's values, validated against the box |
| Project (`<t>_<a>`), Warehouse and storage profile (`<t>_<a>_<spoke>`), `_raw`, `tenants`, principals, baseline grants, Managed Access, deactivation, purge, capability state | hub-operator |
| Trino catalog and OPA mapping | The managed cluster's GitOps |
| Projection database, publication, subscription | CNPG |
| Replication roles and grants | The `TenantDatabase` composition, provider-sql |
| OLake worker, maintenance jobs | The managed cluster's GitOps |
| OLake's logical slot and its publication | The slot job (lease-locked, the bounded exception) |

### 7.2 The app's declaration

`capabilities.lakehouse` in the app's values. The chart refuses an `active` state while the box's capability is off, and accepts every other state.

| Field | Rule |
|---|---|
| `key` | One of the app's `databases`; the source database |
| `tables` | Each approved table with its column allowlist. Each table needs a primary key, which the publication check verifies. An unknown or repeated table or column fails rendering |
| `resolutionWindow` | The app's operation resolution window. The snapshot minimum is this plus 24 h; maintenance never expires a younger snapshot, and asset contracts can only extend it |
| `workloads` | Which of the app's workloads is the reconciler, and which is the executor |
| `state` | `active`, `retiring`, `deactivated` or `purge` (ADR-118 §10) |

### 7.3 Decisions this brief makes for implementation

- **The startup order on a managed cluster:**
  1. the app migrates its source tables;
  2. the `_sub` role gets `SELECT` grants (one provider-sql `Grant` per table), and the `Publication` is created;
  3. the app migrates the projection schema;
  4. the `Subscription` starts;
  5. the slot job creates OLake's slot and publication;
  6. the OLake worker starts.

  Each step waits on the one before; none of them fakes readiness.
- **Projection migrations:** the app gets a migration role on `analytics-cnpg`, `tenant_<t>_<a>_<key>_proj`, that owns its projection database. Its credential goes only to the app's migration workload. Generated role suffixes (`_sub`, `_cdc`, `_proj`) are no longer than `_user`, so ADR-120's length budget holds.
- **Draining Trino before a restart:** workers use graceful shutdown. The coordinator's `preStop` waits until no queries are running, up to a grace period set in provider values. Queries still running at the limit fail, and the app recovers them by trace token (ADR-070 §10). Reloader triggers the restart. Every restart is logged with how many queries it cut.
- **Retiring a source:** the `retiring` state removes the worker, then the slot job drops the slot and its publication and reports done, then the subscription, the publication and the roles go. Moving to "declaration removed" is refused until the slot job reports done.
- **A managed cluster leaving the app's environment:** hub-operator compares its Warehouses with the managed clusters the app is deployed to. A Warehouse whose cluster is gone becomes deactivated, and is reported.
- **Restarting orphan-file removal after a catalog restore:** hub-operator marks every Warehouse "orphan removal suspended" when it finds `lakekeeper-db` restored, and clears the mark per Warehouse once its catalog-to-storage comparison completes. The maintenance job refuses orphan removal on a marked Warehouse.

### 7.4 Work

- **D1: split the shared package and fix it (now; no cluster).** Split `internal/platform/lakehouse` into:
  - **`catalog`,** for hub-operator. No lease.
    - Principals come from the declaration; remove `reconciler.go:585-642`.
    - Baseline grants go only on the Project, the Warehouse, `_raw` and `tenants`.
    - Soft deletion, replacing `delete-profile: hard` at `:465`.
    - Add deactivate and purge (purge deletes tables, then the Warehouse, then the prefix, then the Project when it has no Warehouses left).
    - Add the suspended-orphan-removal mark.
  - **`slot`:**
    - a run that can't take the `Lease` exits 0 with no changes, replacing the loop at `:154`;
    - an invalidated slot is recovered step by step: stop the worker, recreate the slot, clear OLake's state, start the worker.
  - **Tests:** unit tests with fakes, plus redaction tests across logs, errors, status and conditions.
- **D2: policies.** Move `internal/emulator/lakehouse/{opa-bridge,platform.rego}` to one shared embedded location that the managed cluster's OPA reads. Add `opa test` for §11 items 8–9.
- **D3: declarations.**
  - Box level: `capabilities.lakehouse.enabled` (default `false`) in the management values template, environment-manager's values and schema, and `_global-values.tpl`.
  - App level: §7.2, in the universal-tenant chart and the `AINativeSaaS` XRD, with refusals and render tests.
- **D4: hub services**, under `manifests/hub-core-services/lakehouse/`:
  - Lakekeeper 0.15.1:
    - OIDC from the hub's Zitadel, with its own platform project and audience;
    - its secret backend is OpenBao KV v2 (verified in 0.15.1), in a key-value mount of its own;
    - **it logs in under ADR-118 §6's `userpass` exception**, the only method 0.15.1 has:
      - one user, `lakekeeper`, whose policy reaches only Lakekeeper's key-value mount; tokens non-renewable, at most 10 minutes, with the same bound on the mount;
      - the password from ESO, delivered only to Lakekeeper's namespace, with a Reloader annotation;
      - `VAULT_CACERT` set to the mounted `openbao-listener-trust` bundle, so Lakekeeper verifies OpenBao's certificate;
      - **verify first, and stop if it fails:** Lakekeeper logs in again when its 10-minute token expires, without a restart;
    - it authenticates to OpenFGA with a pre-shared key.
  - OpenFGA, reachable from Lakekeeper only.
  - A gateway route at `lakehouse.<hubDomain>` that requires a Zitadel token. Locally that's `lakehouse.localtest.me`.
  - `lakekeeper-db`, as a boundary-02 descriptor gated by the capability:
    - databases `lakekeeper` and `openfga`;
    - owner roles separate from login roles, a pooler, backups to the local object store, `lakekeeper-db-metrics`, and a NetworkPolicy.
  - `Delete=false` on every stateful and credential resource (the precedent is `billing-engine/templates/deployment.yaml:227`).
  - OpenBao policies and ESO roles for each new path, each scoped to its own path.
  - **Pins and inventory, for every new component (Lakekeeper, OpenFGA, Trino, OPA, OLake):** the version and digest are pinned in the component's own manifests; an entry in `manifests/architecture/component-catalog.yaml` (description, licence, layer `capability`), which the release inventory requires; and an entry in `manifests/architecture/components.yaml` (`declared_by`, `path`, `status`), which the architecture-consistency gate requires. None of the five has a `components.yaml` entry today.
- **D5: hub-operator's lakehouse capability**, in `platform_capability.go`'s family.
  - It has many declarers, so it doesn't use `ownerAmong`. **Report the shape you choose before writing it.**
  - It reconciles from each declaring app and the managed clusters it runs on:
    - Projects, Warehouses, storage profiles, namespaces, Managed Access and baseline grants;
    - deactivation, purge, and the leaving-cluster rule (§7.3);
    - the restore mark.
  - It provisions Zitadel clients:
    - per managed cluster: Trino catalog, OPA bridge, maintenance;
    - per app per managed cluster: OLake;
    - per app: the reconciler and the executor.
  - It gives each managed cluster's lakehouse key to Lakekeeper, and updates it on rotation.
  - **Lakekeeper's OpenBao login (ADR-118 §6 exception):**
    - at Enabled, it enables the `userpass` mount and Lakekeeper's key-value mount, and creates the user `lakekeeper` with its policy; at Disabled, after deleting `lakekeeper-db`, it disables both mounts;
    - it generates the password at the hub scope, and rotates it on a schedule and on demand: change the user's password, force ESO's refresh, and let Reloader restart Lakekeeper;
    - its own OpenBao policy gains only the `userpass` mount's configuration, that one user and Lakekeeper's key-value mount. It gains nothing else under OpenBao's authentication or system paths;
    - tests: a fake OpenBao proving the order at Enabled, rotation and Disabled, and that the policy it writes for `lakekeeper` names only Lakekeeper's mount.
  - **Per-app query-event credential (ADR-078 addendum 11 §4):** it generates one per data-enabled app at the app's OpenBao scope, and removes it when the app is deactivated or purged.
  - It keeps a capability-state object: Enabled, Retained (listing what remains), Disabled. Only at Disabled does it delete Lakekeeper, then OpenFGA, then `lakekeeper-db`. `kakt verify` shows the state.
  - Conditions, metrics and alerts on the hub's VictoriaMetrics.
- **D6: the managed cluster's data plane**, in `spoke-catalog`, gated by the capability:
  - Trino 484 with OPA:
    - app backends authenticate with Zitadel tokens;
    - impersonation is limited to data-enabled backends, and only for `oidc~` subjects;
    - `iceberg.add-files-procedure.enabled` and `iceberg.register-table-procedure.enabled` stay false;
    - no function-storage or language-function plugins; Trino is not a trusted engine;
    - the resource groups and limits of ADR-118 §7;
    - internal TLS from cert-manager;
    - the drain described in §7.3.
  - `analytics-cnpg`.
  - The slot job: a sync-hook Job with a backoff limit, plus a CronJob. Same image, one `Lease` per managed cluster.
  - The lakehouse bucket's `ExternalSecret` (`spokes/<spoke>/lakehouse`).
  - NetworkPolicies.
  - OpenLineage events shipped to Loki through Alloy.
  - Alerts: slot job, replication lag over 15 minutes, retained WAL over 50%, an inactive or invalidated slot, a stopped worker.
  - `shared-cnpg` in the local provider values (and the same for `hetzner` and `hybrid`):
    - `wal_level=logical`, slot and WAL-sender limits per ADR-118 §9, and `max_slot_wal_keep_size=10GB`;
    - fixed `pg_hba` rules on `+lakehouse_replication`.
- **D7: per-app resources on the managed cluster**, through universal-tenant: everything in §7.3's startup order.
  - The catalog `<t>_<a>`, pointing at `<t>_<a>_<spoke>`, as a labelled Secret in `platform-lakehouse`, with its OPA mapping.
  - **Spike, first:** can ESO's Kubernetes provider assemble all the labelled catalogs into Trino's catalog Secret and OPA's data at the pinned version? If not, stop.
  - Projection database `<t>-<a>-<key>-projection`.
  - `Publication` (allowlist, no `TRUNCATE`, reclaim `delete`) and `Subscription` (reclaim `delete`).
  - Roles `_sub` (with `CONNECT` on the source database only, and `SELECT` on the published tables), `_cdc` and `_proj`.
  - The OLake worker, which only checks that its slot and publication exist.
  - Maintenance CronJobs, run as the maintenance identity, honouring the snapshot minimum and the suspension mark.
- **D8: the query-event store, built to ADR-078 addendum 11.** The spike chose Loki through Alloy; the design is ruled. Two parts, in this order.
  - **D8a: Loki multi-tenant on every cluster (hub and managed), not gated by the lakehouse.** Land and verify this on its own before D8b, because it touches every log path.
    - Loki with authentication on, in both vendored Loki manifests.
    - Every existing writer and reader names tenant `box`: Alloy's Loki writes (hub and managed cluster), the Loki routes in both `vmauth` configurations (which set the tenant and override any the caller sends), and any other reader you find. **List every one in your report.**
    - Tests: a render test that every Loki client names `box`, and a local check that Grafana still shows hub and managed-cluster logs and that a request with no tenant is refused.
  - **D8b: query events, gated by the lakehouse capability, on the managed cluster.**
    - Trino 484's HTTP event listener posts created and completed events to the cluster Alloy's new receiving port, with retries on. A NetworkPolicy admits only Trino to that port.
    - Alloy's pipeline:
      - keeps query id, Trino user, trace token, final state and error, and drops the rest, including the query text;
      - stores the trace token as structured metadata, not as a label;
      - writes every event to `box`;
      - also writes an event to `<t>_<a>` when the authenticated Trino user is one of that app's reconciler or executor identities. The mapping is assembled by ESO from one labelled entry per app, the D7 pattern, with Reloader. Never route on client tags, source or session properties.
    - The Loki chart's gateway, vendored from the same chart version as Loki (`loki 7.5.0`):
      - basic authentication per app; the tenant is taken from the authenticated name, and any tenant header the caller sends is overridden;
      - query endpoints only. No push, deletion or ruler endpoints, and no other tenant;
      - the credential list is assembled by ESO from the per-app credentials, with Reloader;
      - **verify first, and stop if it fails:** at the pinned chart version, the gateway can pin the tenant to the authenticated user and refuse a different one. If that needs anything beyond the chart's own values, report it before writing it.
    - Per-tenant retention of `resolutionWindow + 24h`, and per-tenant ingestion limits, in Loki's runtime configuration, assembled per app. `box` keeps 7 days.
    - NetworkPolicy: `platform-observability` admits the gateway's port only from each data-enabled app's declared reconciler and executor workloads.
    - Tests: render tests for the routing, the field filter and the gateway configuration; then ADR-078 addendum 11 §6 on the Mac mini, as part of G-D.
- **D9: object storage and teardown.**
  - Add `objectstore.LakehouseBucket(cluster)`, named `<spoke>-lakehouse`.
  - Issue its key into `spokes/<spoke>/lakehouse`, wherever the managed cluster's other object-storage credentials are issued.
  - On local, SeaweedFS limits that key to that bucket by identity, and the backup bucket refuses it.
  - Add the bucket to `kakt teardown box`'s deletion list and final check (`cmd/kakt/teardown_box.go:104-107`, `:182-190`).
- **D10: images and CI.** The catalog code ships in the hub-operator image. Rename `cmd/lakehouse-reconciler` to reflect that it's the slot job, and add its target to `docker-bake.hcl` (both architectures) with a publish workflow.
- **D11: memory.** Before gate G-D, size Trino, Lakekeeper, OpenFGA, `lakekeeper-db`, `analytics-cnpg` and OLake with the `dev` values, and measure them on the Mac mini with the hub, the CAPD cluster and Waypoint running. Report whether everything fits in about 24 GiB. If it doesn't, stop; don't hand-tune it down (A6).
- **D12: preflight and runbooks.**
  - Add `scripts/validate/preflight/118-lakehouse-isolation.sh`, covering exposure, impersonation, refusals, gating and `Delete=false`. Wire it into `kakt verify`.
  - Add runbooks: `lakekeeper-db` recovery, slot invalidation, turning the capability off (Retained), catalog restore.

## 8. The delivery contract (for the Waypoint team)

These are the keys the platform delivers into Waypoint's namespace on a managed cluster. **Before finalising key names, confirm them against what Waypoint's code reads, and report any difference.**

| Need | Delivered as |
|---|---|
| Database `<key>` | Secret `tenant-<appId>-<key>-db-credentials` (ADR-120 §2): `host`, `port`, `username`, `password`, `database`, `sslmode` direct, for migrations and session work; `url` pooled, for application traffic. `waypoint-pooler-app` no longer exists |
| OpenFGA | ConfigMap `<app>-openfga` (`OPENFGA_API_URL`, `OPENFGA_MAX_TUPLES_PER_WRITE`) and Secret `<app>-openfga-token` (`OPENFGA_API_TOKEN`) |
| Trino | ConfigMap `<app>-lakehouse`, holding: `TRINO_URL`; `LAKEHOUSE_CATALOG` (`<t>_<a>`); `LAKEKEEPER_URL` and `LAKEKEEPER_CATALOG_URL` (`lakehouse.<hubDomain>`, for the reconciler's grant management); `TRINO_QUERY_EVENTS_URL` (the Loki gateway's query endpoint on the managed cluster, D8b); and the CA bundle for Trino's internal TLS |
| Query-event credential | Secret `<app>-lakehouse-query-events` (`username`, `password`), delivered only to the declared reconciler and executor workloads. Records are deduplicated by query id, and a missing record means "unknown" |
| Reconciler identity | Secret `<app>-lakehouse-reconciler`, delivered only to the declared reconciler workload |
| Executor identity | Secret `<app>-lakehouse-executor`, delivered only to the declared executor workload |
| Projection migrations | Secret `<app>-lakehouse-projection`, delivered only to the app's migration workload |

**What Waypoint changes, owned by the Waypoint team.** Hand them this list; don't edit their repository:
- `databases: [main, authz]`, replacing the `tenant-waypoint-db` pin;
- `capabilities.openfga` (`databaseKey: authz`, `workloads: [sdk]`);
- `capabilities.lakehouse` (§7.2);
- the env mappings to the keys above: `DATABASE_URL` and `CONTROL_PLANE_DATABASE_URL` read `url`, and the `PG*` variables read the direct fields, both from `tenant-waypoint-main-db-credentials`.

## 9. Not verified by this brief

- **Hetzner** bucket policies refusing the lakehouse key.
- **ADR-118 §11 items 1, 4, 11, 13, 16 and 18 on a cloud managed cluster** before data is enabled there.
- **The first time the capability is turned on, `shared-cnpg` restarts** because of `wal_level`. On a cloud box, the RE plans that as a maintenance window.
- **`kakt emu`.** It isn't touched by this brief.

## 10. Order and gates

1. **Now, in parallel:**
   - A-W2, A-W3, A-W4;
   - D1, D2 (the spikes are reported and ruled);
   - D8a (Loki multi-tenant), which needs only the hub, and is verified before anything else touches Loki.
2. **G-A:** the Phase 1 gate (A-W2), the instances (A-W4), multi-architecture images confirmed.
3. **A-W5 and A-W5b, then G-B** (§5).
4. **C2–C4, then G-C** (§6).
5. **D3–D12, then G-D:** ADR-118 §11 items 1–18 on the Mac mini, as a numbered RE checklist with commands and expected results. Items 1, 4, 11, 13, 16 and 18 are proven locally here and repeated on cloud later (§9).
6. **G-W: Waypoint end to end, after the Waypoint team applies §8.** On the CAPD `dev` cluster:
   - Waypoint signs in through Zitadel;
   - an Authorizer check goes through its OpenFGA;
   - one curated product is queried through Trino, with its trace token recoverable from the query-event store.

## 11. Changelog

- **2026-12-07:** created. Merges the briefs listed at the top. Scope is the local provider only. Adds per-app OpenFGA (Part C), the app's lakehouse declaration fields (§7.2), and the decisions in §7.3. D8's store is decided by spike, and C1's pooler compatibility also by spike.
- **2026-12-07, after the implementer's review:**
  - B4 added: one credential Secret per database carrying both endpoints (ADR-120 §2 amended). The implementer's proposal to point the credential Secret at the pooler was rejected: migrations need a session.
  - `_proj` is now in ADR-118 §2, §5 and Ownership, and in ADR-120's length note.
  - Pins: corrected from `components.yaml` to the component's manifests plus both architecture files (D4, C3).
  - §10 order: the four spikes report before D1, D2 and C2.
- **2026-12-07, spike rulings:**
  - C1 passes. Set the pooler's `max_prepared_statements` to `"200"` explicitly in the `TenantDatabase` composition, so a future PgBouncer default can't drop it to 0 (do it with C3).
  - D7 passes. The OPA data merge uses `conflictPolicy: Error`.
  - D4: Lakekeeper's only OpenBao login is `userpass`. The architect ruled a bounded exception (ADR-118 §6, ADR-117 header); D4 and D5 carry it.
  - D8: Loki through Alloy, made multi-tenant (ADR-078 addendum 11, ADR-118 §8). D8 is now D8a and D8b; §8 gains the query-event credential.
