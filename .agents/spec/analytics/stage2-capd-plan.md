# ADR-123 Stage 2: analytics on managed clusters (CAPD first)

**Goal:** Waypoint's Stage 1 flow passes on a managed cluster with no change to Waypoint. The same contract as `kakt emu`: variables, headers, `/v1/sign`, `AnalyticsModelSet`, bounds and admission.

**Reuse:** `internal/platform/analytics` already holds the reconciler, admission, builds, retention, signing verification, the registry and the Cube configuration. Stage 2 packages it, and replaces the emulator's in-process pieces with cluster ones.

## Reference implementations it mirrors

| Concern | Mirrors |
|---|---|
| Box selects the capability | `capabilities.credits/billing/observability` in environment-manager values, gating rendered Applications (ADR-066) |
| App declares it, hub → spoke | `databases[]`: universal-tenant `AppDatabase` XR (hub), then composition `appdatabase-spoke`, then `TenantDatabase` on the spoke |
| Database, roles, credentials on the spoke | spoke-catalog `tenant-db`: a CNPG `Database`, provider-sql `Role`/`Grant`, and ESO `ExternalSecret`s from `spokes/<cluster>/tenants/<app>` |
| Passwords | hub-operator seeds them at `spokes/<cluster>/tenants/<app>` (`declaredDatabases`) |
| Spoke's OpenBao access | the `spoke-<cluster>` Kubernetes auth mount, with one role per platform ServiceAccount |
| Images | `build/go-image.Dockerfile` and per-image workflows, pinned in the component inventory |

## Decisions to approve

1. **Ownership of the database and roles: Crossplane on the spoke, as ADR-123's ownership table says.**
   - A `TenantAnalytics` composition creates the CNPG `Database` on `analytics-cnpg` and the four roles: three login roles and the non-login owner.
   - The controller owns only the `raw` schema, partitions, retention and builds, as the analytics superuser.
   - `ProvisionRaw` splits into roles (emu only) and schema (both), so the two never both write roles.
2. **How the declaration reaches the spoke: as `databases[]` does.** universal-tenant renders an `AppAnalytics` XR on the hub. Its composition pushes a `TenantAnalytics` carrying the declaration (workloads, limits, retention, builders, repositories) to the target cluster, and `analytics-controller` reads it there.
3. **Signing on clusters: the controller serves `POST /v1/sign`.**
   - It authenticates the builder by TokenReview, as the emulator does.
   - It signs through OpenBao transit with its own role on the `spoke-<cluster>` auth mount.
   - hub-operator creates one transit key per application, and a policy letting that cluster's controller sign and read its public half.
   - Builders never hold an OpenBao credential.
4. **dbt runs as a Job per build, from one image holding the pinned dbt and the controller binary.**
   - The Job's entrypoint (`analytics-controller build`) fetches the artefact by digest, verifies it, and runs the same `ExecDBT`. It reports a named failure through the termination message.
   - It runs as the application's dbt ServiceAccount, with only that application's dbt password mounted.
   - The controller implements `DBTRunner` by creating the Job and waiting for it.

## Work, in delivery order

1. **Shared package:** split `ProvisionRaw`; add a Job-based `DBTRunner`; an OpenBao transit signer and verifier; a Kubernetes registry writer. Also the `cmd/analytics-controller` binary, with `run` and `build` subcommands.
2. **Images (amd64 and arm64):**
   - `analytics-controller` (distroless);
   - `analytics-dbt` (CPython 3.12, the hashed lock, the pinned parser wheel, and the controller binary);
   - `analytics-cube` (Node 22 with `packages/analytics-cube` and the pinned native module);
   - Cube Store from upstream `cubejs/cubestore:v1.8.37`, pinned by digest.

   Each gets a workflow, and the component inventory pins them all.
3. **Spoke catalogue, gated by the capability:**
   - the `platform-analytics` namespace and `analytics-cnpg` (ADR-112 shape, replica ladder, backups);
   - the controller: Deployment, RBAC and the `AnalyticsModelSet` CRD;
   - Cube: Deployment on the ladder, and a refresh worker;
   - Cube Store: one pod, router and worker, on a PVC;
   - NetworkPolicies: only declared callers reach Cube, and builds reach only `analytics-cnpg`;
   - the `TenantAnalytics` XRD and composition.
4. **Hub:**
   - environment-manager: `capabilities.analytics.enabled`, off by default;
   - the `AppAnalytics` XRD and its composition to the spoke;
   - hub-operator: passwords, the transit key and the policies.
5. **Tenant side:**
   - universal-tenant: the declaration and its validation; `AppAnalytics`; the ingest credential `ExternalSecret`.
   - platform-workload chart: the same `ANALYTICS_*` variables as emu, plus projected token volumes (audiences `analytics-cube` and `analytics-signing`, 10 minutes) for declared calling and builder workloads.
6. **Validation:**
   - cluster modules mirroring the emu checks;
   - render checks in preflight;
   - Waypoint's flow on a local CAPD/kind cluster. Cloud-only checks are deferred while box8 is gone.

## Stated differences from emu (none Waypoint sees)

- **Artefacts** come from the application's own OCI registry, using its pull secret, not from a local registry.
- **Postgres** enforces passwords.
- **The platform clock** has no offset, and there is no `/__emu/analytics/clock`.
- **Variables on clusters:**
  - `ANALYTICS_REGISTRY` names the application's registry.
  - `ANALYTICS_SIGNING_URL` names the controller's in-cluster Service.
  - `ANALYTICS_CUBE_URL` names Cube's in-cluster Service.
