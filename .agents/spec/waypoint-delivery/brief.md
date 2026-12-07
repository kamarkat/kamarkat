# Brief: deliver Waypoint's platform requests on `kakt local`, in one iteration

**Date:** 2026-12-07 (rewritten for a single iteration; the earlier text is in git history)
**Scope:** the **local provider only**: `kakt local` on the Mac mini (32 GB, about 24 GiB for Docker), with a hub cluster and a CAPD managed cluster. Out of scope: `kakt emu`, and every Hetzner or cloud-only proof (§10).
**This is the only active brief.** It supersedes `.agents/spec/capd/brief.md`, the inline parity brief (A1–A6, W1–W6), the inline tenant-database brief (D1–D7), the lakehouse brief (K1–K11) and the inline lakehouse brief (L1–L5).
**Design sources, all approved:**
- ADR-118 revision 4, approved for implementation by the platform owner on 2026-12-07, on condition that §12's review findings are proven by validation;
- ADR-120 (tenant databases);
- ADR-121 (an application's own authorizer);
- ADR-078 addendum 11 (Loki multi-tenant);
- ADR-117 (as amended by ADR-118's `userpass` exception);
- Waypoint ADR-070 and ADR-074.

Where this brief and an ADR disagree, the ADR wins: report the disagreement in your final report and follow the ADR.

## 1. Definition of done

**One iteration.** You deliver everything in this brief in one pass, without stopping for review between parts. You stop early only for a **stop condition** (§3). The iteration is done when every item below holds:

1. **The work in Parts A–D is committed** (§4–§7).
2. **The validation suite exists and passes** (§8):
   - `scripts/validate/run.sh preflight` passes, with no failure, on a clean checkout;
   - `scripts/validate/run.sh cluster` passes on a fresh `kakt local` box with a CAPD `dev` managed cluster and the two probe applications (§8.1);
   - `test/evidence/adr-118/run.sh all --point=smallest` passes;
   - the RE checklist for `--point=full` is written (§8.4), because those runs are long.
3. **The delivery contract is confirmed** against Waypoint's code and handed over (§9).
4. **A final report**, numbered against this brief, gives:
   - each commit;
   - each validation run's command and raw summary (PASS or FAIL per check id);
   - the evidence reports;
   - the RE checklist;
   - the wording list (§3);
   - any ADR disagreement.

Waypoint itself is not deployed by this iteration. Its changes are the Waypoint team's (§9). The probe applications prove the same declarations; gate G-W runs after the Waypoint team applies §9.

## 2. Status, as of 2026-12-07 (from git)

| Work | State |
|---|---|
| W1 Multi-architecture images | Done (`docker-bake.hcl:48`). Confirmed in validation (§8.3, A-check) |
| W2 Phase 1 gate and memory measurement | Partial. Findings in the local-development skill (`5cb08915`) |
| W3 Local branches as provider values; `--profile` removed | Done (`4196daad`) |
| W4 Two `--infra-only` instances plus one full | Not done |
| W5 CAPD | Not started. No `docker` entry in the provider registry, no local SpokePool |
| W6 Documentation | Partial |
| B, tenant databases (ADR-120, B4) | Committed (`d87b7d29` … `e88afa82`, `b956ac7d`). Not verified on a cluster |
| C1, D4, D7, D8 spikes | Reported and ruled (§12) |
| C, per-app OpenFGA | Not started. ADR-121 now written |
| D1, D2 | Committed (`16f4d4bd`, `4d73049f`). Checked by §8.2 |
| D3–D12 | Not started |

## 3. Rules

- **Stop conditions, the only reasons to stop before done:**
  - a "verify first" item in this brief fails;
  - an evidence target in §8.3 is missed at `--point=smallest`;
  - a component at its pinned version cannot do what an ADR requires;
  - finishing would need a new component, a new controller, or a change to an ADR.

  On a stop, commit what is complete. Report the failing item with its evidence (upstream file and line at the pinned tag, or the raw test output) and what remains. Don't work around it, and don't swap or add a component.
- **No report-backs for design choices.** Where this brief leaves an implementation choice open, choose and record the reason in your final report.
- **Hard failure, no fallbacks.** Anything missing (identity, credential, declaration, key, database) fails with a typed error naming it. No `??` defaults, no optional-with-default, no unused exports.
- **Provider values, not local code paths.** Local differences are provider values. The render-diff test lists every allowed path.
- **Names are derived once,** carried as fields, and checked by CEL. Nothing re-derives a name.
- **Single ownership:**
  - hub-operator reconciles only hub resources;
  - the managed cluster's GitOps owns what runs on the managed cluster;
  - the slot job owns only OLake's slot.
- **Validation is part of the work.** Each part lands with its validation modules (§8). A check that can't fail isn't a check: each one must have been seen to fail against a deliberately broken input, and your report says how.
- **Commits:**
  - commit directly to `main` and never push;
  - commit with explicit paths, only files you changed (`git commit -- <paths>`);
  - never bypass hooks;
  - one commit per numbered item or less.
- **Run lengths:**
  - you run unit, render, `opa test` and preflight checks freely;
  - you run the cluster tier once the box is up, and the evidence tier at `--point=smallest`;
  - `--point=full` runs and anything over about 15 minutes go to the RE (§8.4).
- **Wording.** Don't rewrite comments, help text or docs other than the runbooks this brief asks for. List wording changes for the RE.
- **Secrets.** CI and runtime never get root CA or recovery material, and there is no persistent root token. Teardown never matches by prefix or substring.

## 4. Part A: the local box

**Decisions:**
- the target host is the Mac mini;
- there is no sizing profile;
- local differences are provider values only;
- CAPD comes before Parts B–D on a cluster;
- images are multi-architecture;
- no hand-made reductions.

**Sizing:** the hub uses the cloud hub's values (ADR-111 §3); managed clusters use their `dev` values (`templated-fields.yaml` by `environmentSlug`).

- **A-W2: the Phase 1 gate.** `kakt local up` from the published bundle, with no `SKIP_PREFLIGHT`, reaches `finalize`, and `kakt verify` passes, including the `grafana-oidc` ExternalSecret. Record peak memory per namespace.
- **A-W4:** two `--infra-only` instances and one full instance on the Mac mini. This is an RE run (§8.4).
- **A-W5: CAPD.**
  - Mount the Docker socket.
  - Add a Docker ClusterClass.
  - Add a SpokePool composition under `manifests/providers/local/spokepool/` that passes `008-spokepool-composition-contract.py`.
  - Add `docker` to `provider-registry.yaml`.
  - Bring up one `dev` managed cluster.
- **A-W5b: the managed cluster reaches the hub.**
  - From inside the CAPD cluster, pods resolve and trust the hub's public names (`*.localtest.me`). Reuse the CoreDNS rewrite and CA trust through the managed cluster's provider values.
  - JVM workloads (Trino, OLake) get a Java truststore delivered the same way, because Java ignores `SSL_CERT_FILE`.

## 5. Part B: tenant databases (ADR-120)

The code is committed. What remains is validation (§8): the B-checks.

**What an app declaring `databases: [main, authz]` gets:**
- two databases, `<t>-<a>-main-db` and `<t>-<a>-authz-db`;
- two roles, each refused `CONNECT` on the other's database and on every other tenant's database;
- two poolers with the declared capacity, each with `max_prepared_statements` set explicitly to `"200"` (add this to the `TenantDatabase` composition);
- two credential Secrets, each with the direct connection fields and the pooled `url`, and no `<appId>-<key>-pooler-app` Secret;
- two OpenBao fields.

An app declaring none gets none, and an old field fails rendering.

## 6. Part C: per-app OpenFGA (ADR-121)

- **C2:** the declaration in the universal-tenant chart and the `AINativeSaaS` XRD, with the refusals in ADR-121 §1 and render tests.
- **C3:** the instance:
  - migration Job (direct fields), then Deployment (pooled `url`);
  - Service, NetworkPolicy (HTTP from the declared workloads only; metrics from Alloy only), ConfigMap `<app>-openfga`, and ExternalSecrets for the server and the declared workloads;
  - the pin, digest and inventory entries (§7.4 D4's rule).
- **C4:** hub-operator generates `openfga-api-token` at the app's OpenBao scope, with a unit test. A declaration naming no workload never gets a key.
- **C5:** metrics scrape and alerts: the instance down, the migration failed, datastore errors.

## 7. Part D: the lakehouse (ADR-118 revision 4, ADR-078 addendum 11)

### 7.1 Ownership boundary (don't cross it)

| Resource | Reconciler |
|---|---|
| Capability selection (`capabilities.lakehouse.enabled`) | The box's management values |
| The app's lakehouse declaration (§7.2) | The app's values, validated against the box |
| Project (`<t>_<a>`), Warehouse and storage profile (`<t>_<a>_<spoke>`), `_raw`, `tenants`, principals, baseline grants, Managed Access, deactivation, purge, capability state, Lakekeeper's OpenBao login | hub-operator |
| Trino catalog, OPA mapping, query-event mapping, gateway credentials list | The managed cluster's GitOps (assembled by ESO) |
| Projection database, publication, subscription | CNPG |
| Replication roles, projection owner role, grants | The `TenantDatabase` composition, provider-sql |
| OLake worker, maintenance jobs | The managed cluster's GitOps |
| OLake's logical slot and its publication | The slot job (lease-locked, the bounded exception) |

### 7.2 The app's declaration

`capabilities.lakehouse` in the app's values. The chart refuses an `active` state while the box's capability is off, and accepts every other state.

| Field | Rule |
|---|---|
| `key` | One of the app's `databases`: the source database |
| `tables` | Each approved table with its column allowlist. Each table needs a primary key, which the publication check verifies. An unknown or repeated table or column fails rendering |
| `resolutionWindow` | The app's operation resolution window. The snapshot minimum and the query-event retention are this plus 24 h |
| `workloads` | Which of the app's workloads is the reconciler and which is the executor, and which runs projection migrations |
| `state` | `active`, `retiring`, `deactivated` or `purge` (ADR-118 §10) |

### 7.3 Implementation decisions

- **Startup order on a managed cluster:**
  1. the app migrates its source tables;
  2. `_sub` gets `SELECT` grants (one provider-sql `Grant` per table), and the `Publication` is created;
  3. the app migrates the projection schema as `_proj`;
  4. the `Subscription` starts;
  5. the slot job creates OLake's slot and publication;
  6. the OLake worker starts.

  Each step waits on the one before; none fakes readiness.
- **Draining Trino before a restart:**
  - workers use graceful shutdown;
  - the coordinator's `preStop` waits until no queries run, up to a grace period set in provider values;
  - queries still running at the limit fail, and the app recovers them by trace token;
  - Reloader triggers the restart, and every restart is logged with how many queries it cut.
- **Retiring a source:** `retiring` removes the worker, then the slot job drops the slot and its publication and reports done, then the subscription, the publication and the roles go. Removing the declaration is refused until the slot job reports done.
- **A managed cluster leaving the app's environment:** hub-operator compares Warehouses with the clusters the app is deployed to. A Warehouse whose cluster is gone becomes deactivated, and is reported.
- **After a catalog restore:**
  - hub-operator marks every Warehouse "orphan removal suspended" when it finds `lakekeeper-db` restored;
  - it clears the mark per Warehouse after that Warehouse's catalog-to-storage comparison;
  - maintenance refuses orphan removal on a marked Warehouse.
- **hub-operator's lakehouse reconciler:**
  - It has many declarers, so it doesn't use `ownerAmong`. Choose its shape within `platform_capability.go`'s family, and record why in your report.
  - It never runs per-app code paths on the managed cluster.

### 7.4 Work

- **D1, D2: committed.** Fix anything §8.2 finds.
- **D3: declarations.**
  - Box level: `capabilities.lakehouse.enabled` (default `false`) in the management values template, environment-manager's values and schema, and `_global-values.tpl`.
  - App level: §7.2, in the universal-tenant chart and the `AINativeSaaS` XRD, with refusals and render tests.
- **D4: hub services**, under `manifests/hub-core-services/lakehouse/`.
  - **Lakekeeper 0.15.1:**
    - OIDC from the hub's Zitadel, with its own platform project and audience;
    - its secret backend is OpenBao KV v2, in a key-value mount of its own;
    - it logs in under ADR-118 §6's `userpass` exception:
      - one user, `lakekeeper`, whose policy reaches only Lakekeeper's mount;
      - tokens non-renewable, at most 10 minutes, with the same bound on the mount;
      - the password from ESO, delivered only to Lakekeeper's namespace, with a Reloader annotation;
      - `VAULT_CACERT` set to the mounted `openbao-listener-trust` bundle;
    - **verify first:** Lakekeeper logs in again when its token expires, without a restart;
    - it authenticates to OpenFGA with a pre-shared key.
  - **OpenFGA,** reachable from Lakekeeper only.
  - **A gateway route** at `lakehouse.<hubDomain>` (locally `lakehouse.localtest.me`) that requires a Zitadel token.
  - **`lakekeeper-db`,** as a boundary-02 descriptor gated by the capability:
    - databases `lakekeeper` and `openfga`;
    - owner roles separate from login roles;
    - a pooler, backups to the local object store, `lakekeeper-db-metrics`, and a NetworkPolicy.
  - **`Delete=false`** on every stateful and credential resource (the precedent is `billing-engine/templates/deployment.yaml:227`).
  - **OpenBao policies and ESO roles** for each new path, each scoped to its own path.
  - **Pins and inventory, for every new component** (Lakekeeper, OpenFGA, Trino, OPA, OLake, the Loki gateway):
    - version and digest pinned in the component's own manifests;
    - an entry in `manifests/architecture/component-catalog.yaml`;
    - an entry in `manifests/architecture/components.yaml`.
- **D5: hub-operator's lakehouse capability.**
  - It reconciles, from each declaring app and the managed clusters it runs on:
    - Projects, Warehouses, storage profiles, namespaces, Managed Access and baseline grants;
    - deactivation, purge and the leaving-cluster rule;
    - the restore mark.
  - **Zitadel clients:**
    - per managed cluster: Trino catalog, OPA bridge, maintenance;
    - per app per managed cluster: OLake;
    - per app: reconciler and executor.
  - **The OPA bridge's grant is the one E1 establishes** (§8.3). If E1 shows only `project_admin` works, that's a stop condition.
  - **Lakehouse keys:** it gives each managed cluster's key to Lakekeeper, and updates it on rotation.
  - **Lakekeeper's OpenBao login:**
    - at Enabled: enable the `userpass` and key-value mounts, and create the user and its policy;
    - rotation, on a schedule and on demand: change the password, force ESO's refresh, and Reloader restarts Lakekeeper;
    - at Disabled, after deleting `lakekeeper-db`: disable both mounts;
    - its own policy gains only those paths;
    - unit tests with a fake OpenBao.
  - **The per-app query-event credential:** generated at the app's scope, and removed at deactivate or purge.
  - **The capability-state object:** Enabled, Retained (listing what remains), Disabled. Only at Disabled does it delete Lakekeeper, then OpenFGA, then `lakekeeper-db`, then the mounts. `kakt verify` shows the state.
  - Conditions, metrics and alerts on the hub's VictoriaMetrics.
- **D6: the managed cluster's data plane**, in `spoke-catalog`, gated by the capability.
  - **Trino 484 with OPA:**
    - Zitadel token authentication;
    - impersonation limited to data-enabled backends, and only for `oidc~` subjects;
    - `iceberg.add-files-procedure.enabled` and `iceberg.register-table-procedure.enabled` false;
    - no function-storage or language-function plugins;
    - ADR-118 §7's resource groups and limits;
    - internal TLS from cert-manager;
    - the §7.3 drain;
    - the HTTP event listener (D8b).
  - **`analytics-cnpg`.**
  - **The slot job:** a sync-hook Job with a backoff limit, plus a CronJob. Same image, one `Lease` per managed cluster.
  - **The lakehouse bucket's `ExternalSecret`** (`spokes/<spoke>/lakehouse`).
  - **NetworkPolicies.**
  - **OpenLineage events to Loki** through Alloy.
  - **Alerts:** slot job, replication lag over 15 minutes, retained WAL over 50%, an inactive or invalidated slot, a stopped worker.
  - **`shared-cnpg`** in the `local`, `hetzner` and `hybrid` provider values:
    - `wal_level=logical`;
    - slot and WAL-sender limits from ADR-118 §9;
    - `max_slot_wal_keep_size=10GB`;
    - fixed `pg_hba` rules on `+lakehouse_replication`.
- **D7: per-app resources on the managed cluster**, through universal-tenant, in §7.3's order:
  - the catalog `<t>_<a>`, pointing at `<t>_<a>_<spoke>`, as a labelled Secret in `platform-lakehouse`, with its OPA mapping. ESO assembles them (`dataFrom.find.tags`; for the OPA data, `rewrite.merge` with `conflictPolicy: Error`). The spike proved this at 2.15.0;
  - the projection database `<t>-<a>-<key>-projection`;
  - the `Publication` (allowlist, no `TRUNCATE`, reclaim `delete`) and `Subscription` (reclaim `delete`);
  - roles `_sub` (with `CONNECT` on the source database only, and `SELECT` on the published tables), `_cdc` and `_proj`;
  - the OLake worker, which only checks that its slot and publication exist;
  - maintenance CronJobs, as the maintenance identity, honouring the snapshot minimum and the suspension mark.
- **D8: query events (ADR-078 addendum 11).** D8a lands and passes its checks before D8b.
  - **D8a: Loki multi-tenant on every cluster,** not gated by the lakehouse.
    - Authentication on, in both vendored Loki manifests.
    - Every writer and reader names tenant `box`: Alloy (hub and managed cluster), the Loki routes in both `vmauth` configurations (which set the tenant and override the caller's), and any other client you find. List them in your report.
  - **D8b: query events, gated by the lakehouse.**
    - Trino's HTTP event listener posts to the cluster Alloy's new receiving port, with retries. Only Trino is admitted to that port.
    - **Alloy:**
      - keeps query id, Trino user, trace token, final state and error, and drops the rest;
      - stores the trace token as structured metadata;
      - writes every event to `box`;
      - also writes to `<t>_<a>` when the authenticated Trino user is one of that app's reconciler or executor identities. The mapping is assembled by ESO from per-app entries, with Reloader. It never routes on client-set values.
    - **The Loki chart's gateway,** from the same chart version as Loki (`loki 7.5.0`):
      - per-app basic authentication; the tenant is taken from the authenticated name, overriding any header the caller sends;
      - query endpoints only;
      - the credential list assembled by ESO, with Reloader;
      - **verify first:** the chart's own values can pin the tenant to the authenticated user and refuse another.
    - **Per-tenant retention and limits:** retention of `resolutionWindow + 24h` and per-tenant ingestion limits, in Loki's runtime configuration. `box` keeps 7 days.
    - **NetworkPolicy:** the gateway port admits only data-enabled apps' declared reconciler and executor workloads.
- **D9: object storage and teardown.**
  - `objectstore.LakehouseBucket(cluster)` returns `<spoke>-lakehouse`.
  - Its key goes into `spokes/<spoke>/lakehouse`.
  - On local, SeaweedFS limits that key to that bucket by identity, and the backup bucket refuses it.
  - The bucket is added to `kakt teardown box`'s deletion list and final check (`cmd/kakt/teardown_box.go:104-107`, `:182-190`).
- **D10: images and CI.**
  - The catalog code ships in the hub-operator image.
  - `cmd/lakehouse-reconciler` is renamed for the slot job, and its target added to `docker-bake.hcl` (both architectures) with a publish workflow.
- **D11: memory.** Size Trino, Lakekeeper, OpenFGA (the hub's and the probe apps'), `lakekeeper-db`, `analytics-cnpg` and OLake with the `dev` values, and measure on the Mac mini with the hub, the CAPD cluster and both probe apps running. Everything fits in about 24 GiB, or it's a stop condition. Don't hand-tune it down.
- **D12: runbooks.** `lakekeeper-db` recovery, slot invalidation, turning the capability off (Retained), catalog restore, rotating Lakekeeper's OpenBao password.

## 8. Part V: the validation suite

The suite uses the existing runner, `scripts/validate/run.sh` (one module per file, `validate_<name>()`, non-zero exit on any failure). Each check prints its id (below) with PASS or FAIL. **No check may print SKIP.** A check whose precondition is absent fails, naming it.

### 8.1 Probe applications

Two tenant applications, `probe-a` and `probe-b`, in a test tenant. They are declared in the local box's GitOps repository by a fixture under `scripts/validate/fixtures/waypoint-delivery/`, and the RE runbook applies them.

**Each declares:**
- `databases: [main, authz]`;
- `capabilities.openfga` on `authz`, with workload `api`;
- `capabilities.lakehouse` on `main`, with two tables (one with an excluded column) and `resolutionWindow: 48h`;
- workloads `api`, `reconciler`, `executor` and `migrate`.

**The workloads are minimal images already pinned in the platform** (`psql`, `curl`, the Trino CLI), driven by the checks through `kubectl exec`. They write and read nothing but the checks' data.

They stand in for Waypoint: same declarations, same delivered keys (§9).

### 8.2 Preflight tier (no cluster): `run.sh preflight`

New modules, plus every existing module, all passing:

| Id | Proves |
|---|---|
| `120-tenant-databases` | No old database field or `pooler-app` consumer anywhere. Names are derived once. One Secret per database with direct fields and `url`. `max_prepared_statements` explicit. The CEL rules reject a wrong name (fixture) |
| `121-authorizer` | The declaration's refusals (undeclared database, no workload, unknown workload). The token is delivered only to OpenFGA and the declared workloads. The NetworkPolicy admits only them |
| `118-lakehouse-isolation` | Exposure (nothing on the managed cluster's gateway). The impersonation rule. Trino refusals config. Capability gating (every lakehouse manifest renders to nothing while off). `Delete=false` on every stateful and credential resource. Pins and both inventory entries present |
| `118-lakehouse-declaration` | §7.2's refusals, including `active` while the box is off |
| `078-loki-tenancy` | Every Loki client in every rendered cluster names `box`. The gateway exposes only query endpoints. The Alloy event pipeline keeps only the five fields and routes on the authenticated user |
| `117-lakekeeper-userpass` | The `lakekeeper` policy names only Lakekeeper's mount. hub-operator's policy gains only the exception's paths. Token TTL at most 10 minutes, non-renewable |

**And:**
- `go test` for every changed package;
- `opa test` for the lakehouse policies (ADR-118 §11 items 8–9);
- the render-diff test;
- `architecture-consistency.py`, the release inventory and image-pinning checks.

### 8.3 Cluster tier (`run.sh cluster`) and evidence tier

**Cluster tier.** New modules, run on a fresh `kakt local` box with the capability enabled, the CAPD `dev` cluster and both probe apps:

| Id | Proves |
|---|---|
| `local-box` (A) | `kakt verify` passes. The CAPD cluster is registered. Pods there resolve and trust `*.localtest.me` (including a JVM probe). Running images are multi-architecture |
| `120-tenant-databases` (B) | §5 for both probes. Cross-database and cross-tenant `CONNECT` is refused. Both endpoints work: a session over the direct fields, a query over `url` |
| `121-authorizer` (C) | Each probe's `api` writes and checks a tuple with its token. A wrong token, the other probe's token and another workload in the namespace are refused. Data survives an OpenFGA restart |
| `118-lakehouse` (D) | ADR-118 §11 items 1–15, 17 and 19, one check id per item (`118-item-<n>`). Item 16 is E2. Item 18 runs on local against SeaweedFS. Hetzner is §10 |
| `078-loki-tenancy` | ADR-078 addendum 11 §6, every bullet |

**Evidence tier, `test/evidence/adr-118/run.sh <E1|E2|E3|E4|all> --point=<smallest|full>`.** These are ADR-118 §12's findings.
- Each finding prints its measurements and PASS or FAIL against the targets below.
- Each writes `test/evidence/adr-118/E<n>-report.md`, citing upstream file and line at the pinned tags and holding the raw output.
- The harness is never imported by the product.

**The targets are the architect's initial targets. A miss at `--point=smallest` is a stop condition. Don't tune around it.**

- **E1: the OPA bridge's identity.**
  - From 0.15.1's bridge policies and handler code, list every call the bridge makes and the permission each needs.
  - **PASS when the bridge's client, with the narrowest grant that works:**
    - checks another principal's permissions on its own spoke's Warehouses;
    - is refused on another spoke's Warehouse;
    - cannot read data, list or change grants, or manage anything.
  - If only `project_admin` works, FAIL. The report lists what `project_admin` adds.
- **E2: hub authorization at scale.**
  - First count the bridge's checks per query from OPA decision logs, on probe queries.
  - Then replay that mix with per-spoke credentials over the matrix:
    - spokes: 1, 2, 4;
    - apps per spoke: 2, 5, 10, 20;
    - concurrent queries per spoke: 10, 50, 100.
  - `smallest` is 1 spoke × 2 apps × 10; `full` is the matrix.
  - **PASS at the target point, 2 spokes × 10 apps × 50 concurrent queries:**
    - 0 authorization errors;
    - check P95 ≤ 50 ms and P99 ≤ 150 ms;
    - no hub component above 80% of its CPU or memory limit.
  - Record throughput and P50, P95 and P99 at every point; Lakekeeper, OpenFGA and PostgreSQL CPU, memory and connections; the OpenFGA cache hit rate; and which component saturates first.
  - **Hub outage, at every point:** stop Lakekeeper, then OpenFGA, then `lakekeeper-db`. PASS when probe queries and ingestion fail closed while the probes' `api` keeps serving, and when OLake resumes without a reload after recovery within the WAL limit.
- **E3: static catalogs at growing counts.**
  - Catalogs: 2, 10, 25, 50. `smallest` is 2 and 10; `full` adds 25 and 50. Extra catalogs are labelled fixture entries pointing at real Warehouses.
  - **PASS at 25:**
    - ESO assembly ≤ 2 minutes;
    - coordinator restart to ready ≤ 3 minutes;
    - every query shorter than the grace period completes across the restart;
    - a malformed entry leaves the running configuration unchanged and fires an alert.
  - Record coordinator memory per catalog, and the onboarding interruption per new app.
- **E4: the CDC lifecycle.**
  - **The slot job:**
    - of two concurrent runs, exactly one acts and the other exits 0;
    - a kill at each step converges on the next run, with no duplicates;
    - a dead holder's lease is taken over.
  - **Slot invalidation:** forced with a small `max_slot_wal_keep_size` in the test. Recovery is step by step, and no row is lost or duplicated in `_raw`.
  - **Subscription recreation:** no data loss.
  - **Projection rebuild:** from the source, at three sizes. Time and WAL are recorded.
  - **Sizing:** at 2, 5, 10 and 20 apps per spoke under a representative write load, measure WAL generation, retained WAL per slot, senders, slots and lag. `smallest` is 2 and 5. Emit the formula for `max_replication_slots`, `max_wal_senders` and the retained-WAL bound by app count.
  - **PASS at 10 apps:** lag stays under the 15-minute alert, and retained WAL stays within the configured bound.

### 8.4 RE checklist

Write `test/evidence/adr-118/RE-CHECKLIST.md`. It is numbered, and each step has the command and its expected result. It covers:
- A-W4;
- `run.sh cluster` on a fresh box;
- each evidence finding at `--point=full`;
- D11's memory measurement.

**After the RE's full runs pass:**
- the architect amends ADR-118 §6 (the bridge's grant), §9 (per-spoke limits from E4's formula; hub sizing from E2) and §11;
- E5 (Hetzner) is proven on the first cloud spoke (§10).

## 9. The delivery contract (for the Waypoint team)

The keys the platform delivers into an app's namespace on a managed cluster. **Confirm each name against what Waypoint's code reads, and report any difference.**

| Need | Delivered as |
|---|---|
| Database `<key>` | Secret `tenant-<appId>-<key>-db-credentials` (ADR-120 §2): `host`, `port`, `username`, `password`, `database`, `sslmode` direct, for migrations and session work; `url` pooled, for application traffic |
| OpenFGA | ConfigMap `<app>-openfga` (`OPENFGA_API_URL`, `OPENFGA_MAX_TUPLES_PER_WRITE`) and Secret `<app>-openfga-token` (`OPENFGA_API_TOKEN`) (ADR-121 §4) |
| Trino | ConfigMap `<app>-lakehouse`, holding:<br>• `TRINO_URL`<br>• `LAKEHOUSE_CATALOG` (`<t>_<a>`)<br>• `LAKEKEEPER_URL` and `LAKEKEEPER_CATALOG_URL` (`lakehouse.<hubDomain>`)<br>• `TRINO_QUERY_EVENTS_URL` (the Loki gateway)<br>• the CA bundle for Trino's internal TLS |
| Query events | Secret `<app>-lakehouse-query-events` (`username`, `password`), delivered only to the reconciler and executor. Records are deduplicated by query id; a missing record means "unknown" |
| Reconciler identity | Secret `<app>-lakehouse-reconciler`, delivered only to the reconciler workload |
| Executor identity | Secret `<app>-lakehouse-executor`, delivered only to the executor workload |
| Projection migrations | Secret `<app>-lakehouse-projection` (`_proj`), delivered only to the migration workload |

**Waypoint's changes, owned by the Waypoint team.** Hand them this list; don't edit their repository:
- `databases: [main, authz]`, replacing the `tenant-waypoint-db` pin;
- `capabilities.openfga` (`authz`, workload `sdk`);
- `capabilities.lakehouse` (§7.2);
- env mappings to the keys above: `DATABASE_URL` and `CONTROL_PLANE_DATABASE_URL` read `url`, and `PG*` reads the direct fields, from `tenant-waypoint-main-db-credentials`.

**Gate G-W, after they apply it, on the CAPD `dev` cluster:**
- Waypoint signs in through Zitadel;
- an Authorizer check goes through its OpenFGA;
- one curated product is queried through Trino, with its trace token recoverable from its query-event tenant.

## 10. Not verified by this iteration

- **ADR-118 §12 finding 5 (Hetzner storage isolation):** both directions of refusal, rotation, revocation and teardown, on the first cloud spoke before tenant data is enabled there. Write its test plan into the RE checklist as a separate section.
- **ADR-118 §11 items 1, 4, 11, 13, 16 and 18 on a cloud managed cluster.**
- **The `shared-cnpg` restart** on first enablement on a cloud box (an RE maintenance window).
- **`kakt emu`,** which isn't touched.

## 11. Order within the iteration

1. A-W2, then A-W5 and A-W5b (the box and CAPD), with the `local-box` checks.
2. Part B's pooler setting, then the B-checks.
3. Part C (C2–C5), then the C-checks.
4. D8a, then `078-loki-tenancy` passing on hub and managed cluster, before anything else touches Loki.
5. E0 harness and E1, because E1 decides the bridge's grant in D5.
6. D3, D4, D5, D9, D10, then D6, D7, D8b; their preflight modules land with them.
7. The probe fixtures, the cluster tier, the evidence tier at `--point=smallest`, D11.
8. D12 runbooks, the RE checklist, the contract confirmation, the final report.

## 12. Changelog

- **2026-12-07:** created by merging the earlier briefs. Local provider only.
- **2026-12-07:** B4 (one credential Secret per database); `_proj` in ADR-118; pin locations.
- **2026-12-07, spike rulings:**
  - C1 passes, with `max_prepared_statements` set explicitly;
  - D7 passes, with `conflictPolicy: Error`;
  - D4: Lakekeeper's `userpass` exception (ADR-118 §6, ADR-117);
  - D8: Loki multi-tenant (ADR-078 addendum 11).
- **2026-12-07:** the architecture review did not approve ADR-118 revision 4 and set five findings (ADR-118 §12).
- **2026-12-07, rewritten for one iteration:**
  - the platform owner approved ADR-118 revision 4 for implementation, on condition that §12's findings are proven by validation;
  - ADR-121 was written;
  - the hold on Part D is lifted, and D1 and D2 are kept;
  - the review's findings E1–E4 are part of the validation suite (§8), with targets;
  - E5 goes to the first cloud spoke;
  - report-back points are replaced by stop conditions (§3).
