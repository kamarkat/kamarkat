# ADR-123 Stage 2: analytics on managed clusters (CAPD first)

**Goal:** Waypoint's Stage 1 flow passes on a managed cluster with no change to Waypoint. The contract is the same as `kakt emu`: variables, headers, `/v1/sign`, `AnalyticsModelSet`, bounds and admission.

**Reuse:** `internal/platform/analytics` already holds the reconciler, admission, builds, retention, signing verification, the registry and the Cube configuration. Stage 2 packages it, and replaces the emulator's in-process pieces with cluster ones.

## Scopes (ADR-123 §1, revision 7)

| Scope | Where | Gate |
|---|---|---|
| Box | environment-manager `capabilities.analytics.enabled` (default false) | ApplicationSet `platform-analytics` exists; universal-tenant is passed `analyticsEnabled` |
| Spoke | SpokePool `spec.analytics.enabled` (default false) → CAPI Cluster label `analytics: enabled\|disabled` (take-along) → ArgoCD cluster label | The ApplicationSet's cluster selector; universal-tenant is passed `clusterAnalytics` and refuses an app declaring analytics without it |
| Resource | analytics-controller | Cube and Cube Store scaled 0↔N by whether any `AnalyticsModelSet` exists on the cluster; dbt only as Jobs |

## Flow of one declaring application

1. **universal-tenant (hub, `deployXR=true`):**
   - validates the declaration, the box flag and the spoke flag;
   - adds `spec.analytics` to the `AINativeSaaS` XR, so hub-operator sees it;
   - renders the `AppAnalytics` XR with the derived names and the declaration.
2. **hub-operator:** when `spec.analytics.enabled`:
   - **passwords:** seeds the ingest, dbt and Cube passwords. All three go in the spoke platform scope `spokes/<c>/platform` (keys `analytics-<app>-{ingest,dbt,cube}-password`), and the ingest password is also copied to the tenant scope (`ANALYTICS_INGEST_PASSWORD`). The rule is the same as for databases: created once, and a fault if lost after that.
   - **signing key:** ensures the transit key `analytics-<c>-<app>` (ecdsa-p256).
   - **spoke access:** the spoke's `analytics` role on `spoke-<c>` binds `platform-analytics:analytics-controller`. Its policy allows `transit/sign/analytics-<c>-*` and `transit/keys/analytics-<c>-*` (read).
3. **Composition `appanalytics-spoke` (hub):** pushes `TenantAnalytics` to the spoke via provider-kubernetes, as `appdatabase-spoke` does.
4. **Composition `tenantanalytics-spoke` (spoke, platform-analytics chart):**
   - ESO ExternalSecrets in `platform-analytics`:
     - `analytics-<app>-credentials` (ingest/dbt/cube, for provider-sql and the dbt Job);
     - a merge of the Cube password into `analytics-cube-credentials` under key `<app>`.
   - provider-sql `Role`s on `analytics-cnpg`: the owner (NOLOGIN), and ingest, dbt and cube (LOGIN, connection limits).
   - CNPG `Database` `<db>` owned by the owner role.
5. **analytics-controller (spoke):**
   - for each `TenantAnalytics`, as the CNPG superuser: `ProvisionSchema` (grants, raw, `raw.append`, partitions), then hourly partitions and retention;
   - reconciles the app's `AnalyticsModelSet`s with the shared `Reconciler`.
6. **universal-tenant (spoke, `deployXR=false`):** the `analytics-ingest` ExternalSecret from the tenant scope, and the `analytics` ConfigMap of non-secret variables. The platform-workload chart mounts both into the declared workloads.

## Components

- **`cmd/analytics-controller`** has four subcommands:
  - **`run`:** the controller;
  - **`build`:** the dbt Job entrypoint. It fetches by digest, checks the digest, and runs `ExecDBT` with the bounds it is given;
  - **`cube-sync`:** a Cube sidecar that mirrors the controller's serving bundle (registry and models) into a shared `emptyDir`, and fetches the cluster's JWKS;
  - **`sign`:** not a command. `/v1/sign` is served by `run`.
- **Controller `Environment`:**
  - **Fetch:** the application's OCI registry over HTTPS, with its pull secret (`<app>` namespace `regcred` when private);
  - **Runner:** a Job per build, `JobDBT`;
  - **Publish/Activate/Retire:** an in-memory registry plus a models directory, served as a bundle;
  - **ProbeCubes:** `/meta` on the Cube Service with the status token.
- **Signing:** TokenReview (audience `analytics-signing`), then `transit/sign/analytics-<c>-<app>` with `marshaling_algorithm=asn1`, wrapped in the same DSSE envelope. Verification uses the transit public key, read once per app and cached.
- **Images** (amd64 and arm64, each pinned like the other images):
  - `analytics-controller` (distroless);
  - `analytics-dbt` (CPython 3.12 slim, the hashed lock, the pinned parser wheel, and the controller binary);
  - `analytics-cube` (Node 22 slim, `packages/analytics-cube`, `npm ci --ignore-scripts`, and the pinned native module);
  - `analytics-cubestore` (debian slim plus the pinned `cubestored` tarball).
- **Chart `manifests/tenants/charts/platform-analytics`:**
  - `analytics-cnpg` (the ADR-112 shape and the replica ladder by environment);
  - the controller (Deployment, RBAC, Service, and the `AnalyticsModelSet` CRD);
  - Cube (Deployment at 0 replicas with the `cube-sync` sidecar, and Service);
  - Cube Store (StatefulSet at 0 replicas, and PVC);
  - NetworkPolicies;
  - the `TenantAnalytics` XRD and composition;
  - the provider-sql `ProviderConfig` `analytics-cnpg`;
  - the `analytics-cube-credentials` Secret.
- **ApplicationSet `10-platform-analytics-appset.yaml`:** gated by `capabilities.analytics.enabled`; selector `spoke-type: pool` and `analytics: enabled`; destination the spoke's `platform-analytics`.

## Stated differences from emu (none Waypoint sees)

- **Artefacts** come from the application's own OCI registry over HTTPS, not from a local registry.
- **Postgres** enforces passwords over the cluster network.
- **The platform clock** has no offset, and there is no `/__emu/analytics/clock`.
- **Variables:**
  - `ANALYTICS_REGISTRY` names the application's registry;
  - `ANALYTICS_SIGNING_URL` names the controller's Service;
  - `ANALYTICS_CUBE_URL` names Cube's Service.

## Validation

- **Preflight:** chart render checks for both gates and both refusals; universal-tenant name derivation agrees with `names.go`.
- **Cluster:** modules mirroring the emu checks, run by the release engineer on a local CAPD box, deferred while box8 is gone.
