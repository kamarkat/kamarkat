# ADR-119: Local Platform Emulator in Agent Sandbox Mode

**Date:** 2026-12-03
**Status:** Accepted
**Amended by:** ADR-120 (2026-12-07): `capabilities.postgres` is replaced by the `databases` declaration, one database and binding per key.
**Amended:** 2026-12-04 for `capabilities.lakehouse` (ADR-118): §3 adds the capability; §4 adds the platform service supervisor; §5 adds JVM truststores; Ownership adds the consumer's PostgreSQL servers and the artifact cache. Spec: `.agents/spec/emu/plan2.md`.
**Amended:** 2026-12-06 for consumer-agnostic apps, routing, typed variables, Dockerless PostgreSQL, and local webhook delivery: removes all consumer-specific fields/exports (`KAKT_*` bindings only), adds consumer-declared `apps[]` with `--mode release|source`, declared `routes[]` + K8s `Service`-backed cluster resolution, typed manifest variables, supervised PostgreSQL (`capabilities.postgres`), local webhook delivery, and an independent sample conformance consumer. Spec: `.agents/spec/emu/plan-consumer-apps.md`.
**Amended:** 2026-12-08 for application telemetry (ADR-078 addendum 12): §3 makes `capabilities.observability` run, for apps that declare `telemetry`, a pinned store, a receiver per declaring workload and the application query route; §4's supervisor runs VictoriaMetrics and vmauth; Ownership adds their state and artifacts; Consequences records the stored-name fidelity limit.
**Exception requested:** §5 (ephemeral per-instance local PKI inside the emulator runtime is a bounded exception to ADR-035/ADR-041, strictly scoped to Agent Sandbox Mode and prohibited on hub or spoke clusters)

## Context

Consumer applications built on Kamarkat depend on a coordinated set of platform machineries (ADR-066): Kubernetes custom resources and admission policies (ADR-052, ADR-106), OIDC identity and delegated token exchange (ADR-110), AgentGateway routing and enforcement, domain-isolated preview access (ADR-108), OpenBao/ESO secret delivery and workload vault proxying (ADR-003, ADR-117), S3-backed workspace checkpoints (ADR-052), and selectable capabilities including credits (ADR-109), billing (ADR-113), telemetry, and MCP (ADR-116).

Three forces prevent local consumer development and automated agent test suites from exercising these real contracts cleanly:

1. **No container runtime inside agent sandboxes**: AI coding agent sandboxes and fast CI environments often prohibit Docker-in-Docker or privileged nested containers required by Kind or `k3d`.
2. **Heavy multi-service infrastructure dependencies**: Upstream control-plane components (`Zitadel`, `Rust AgentGateway`, `Formance`, `Lago`, `Cilium` eBPF, `OpenBao`) span multiple containers and external databases, making per-test isolated startup, deterministic snapshot reset, and leak detection slow or impossible.
3. **Security bypass divergence in consumer stacks**: Without an authoritative local platform emulator, consumer stacks historically relied on local bypass switches that disabled OIDC JWT validation, Kubernetes admission rules, preview handoffs, and capability checks, allowing authentication, placement, and egress regressions to pass local verification.

Per ADR-039 and ADR-043, each domain has a single System of Record and authority model. A local emulator must preserve Kamarkat's real Kubernetes resource model, real controller reconcilers, and wire-level HTTP/auth/admission contracts without altering production cluster ownership.

## Decision

Kamarkat provides a local platform emulator (`kakt emu`) operating in **Agent Sandbox Mode**—a single Dockerless host OS process providing deterministic, isolated platform infrastructure for local development and automated test suites.

### 1. Single-Process Lifecycle & Canonical State Management
Each emulator instance binds all HTTP, HTTPS, and Kubernetes API listeners to ephemeral loopback ports (`:0`) and persists its runtime state, PKI material, kubeconfig, logs, and instance descriptor inside an isolated local state directory. Two execution topologies are supported without containers:

- **Ephemeral isolated runs**: Boots a fresh instance with clean keys and storage, exports environment bindings to the target command, performs a resource-leak census on exit, and terminates the entire process group.
- **Attachable warm daemons**: Maintains a named background instance keyed by a canonical hash of the consumer emulator manifest and execution mode (`--mode release` or `--mode source`). Subsequent invocations reuse the running instance when both manifest and mode match, or cleanly replace it when either drifts.

Consumer manifests support typed variable resolution (`${repo}`, `${binding.<KAKT_NAME>}`, `${app.<name>.port.<port>}`, `${app.<name>.url}`, `${secret.<group>.<key>}`) and fail `up` hard on any unknown reference, busy preferred port, readiness timeout, or unresolved service address. Exported environment bindings are strictly platform-named (`KAKT_*`, plus universal CLI bindings such as `KUBECONFIG`, `NODE_EXTRA_CA_CERTS`, `SSL_CERT_FILE`), which consumers map to their own environment names inside their app declarations.

### 2. Real Kubernetes API, Admission, and Kamarkat Controllers
No custom mock Kubernetes API server is permitted. Each emulator instance embeds upstream `kube-apiserver` and `etcd` (`envtest`) with standard `ServiceAccount` admission enabled, loads Kamarkat's embedded CRD schemas (`EphemeralJob`, `PreviewAccess`, and platform CRDs), enforces `PodSecurity` restricted baseline rules and Kyverno-equivalent `ValidatingAdmissionPolicy` digest rules, seeds virtual worker `Node` objects for placement classes (`home` and `burst`), populates namespace labels (`app-id`, `tenant-id`) and fleet storage ConfigMaps/Secrets (`<fleetId>-config`, `<fleetId>-sdk-secrets`), and runs Kamarkat's unmodified `EphemeralJob` and `PreviewAccess` Go controllers and validating webhook in-process.

### 3. Platform Layering Alignment (ADR-066)
Emulator subsystems strictly follow ADR-066's separation between always-present platform machineries and opt-in capabilities:

- **Machineries (always enabled)**: Kubernetes control plane (`EphemeralJob`, `PreviewAccess`), OIDC/JWKS issuer and token validation, AgentGateway front-door routing driven strictly by manifest-declared `routes[]` (OIDC token injection/enforcement per route, `/internal/*` `403` refusal, `/_platform/preview-access/*`, `/v1/webhooks/*` forwarding + deterministic HMAC-signed local webhook delivery), `preview-access` platform server (`/_handoff` and domain cookies), `agent-vault` credential/CA endpoints (for `EphemeralJob` sandboxes; `kagent` Actors use the Substrate egress gateway's credential injection, ADR-052 §19.6.1), S3 object store and `workspace-sync`, and OTLP receiver. Routes matching no declared entry fail closed (`404`).
- **Capabilities (explicitly enabled per manifest)**: `credits` (Formance-compatible non-overdraft ledger with AgentGateway CEL `force` protection per ADR-109), `billing` (Lago-compatible customer, plan, subscription, invoice, and webhook-signing APIs per ADR-113), `platformMcp`, `openfga`, `postgres` (pinned native PostgreSQL binary supervised in-process/per-instance with zero Docker, unless overridden by an external `postgresUrl` which must be reachable at startup), and `lakehouse` (ADR-118: the real Lakekeeper, Trino and OLake under the platform service supervisor, with OpenFGA and OPA in-process; off by default). Requests to unenabled capability endpoints return `501 Not Implemented`.
- **Application telemetry (`capabilities.observability`, ADR-078 addendum 12)**: an app declaring `telemetry: {otlp, query}` receives exactly what the platform-workload chart gives a declaring workload, and setting those variables by hand is refused.
  - **Store:** pinned VictoriaMetrics single-node, at the version production pins, on a loopback port only the emulator calls.
  - **Ingestion (§3):** each declaring workload gets its own OTLP/HTTP receiver (`OTEL_EXPORTER_OTLP_ENDPOINT`, `_PROTOCOL`, `OTEL_TRACES_EXPORTER=none`). The receiver's address is the workload's identity, as the connection address is on a cluster: it overwrites every platform-owned label (`cluster`, `tenant`, `app`, `namespace`, `pod`, `workload`), drops resource attributes, accepts metrics only and refuses traces.
  - **Query (§4):** pinned vmauth serves the application's route (`OBSERVABILITY_QUERY_URL`, `OBSERVABILITY_QUERY_TOKEN`): a bearer token, the read paths only, and the namespace as a mandatory `extra_label` that a caller's own arguments can't replace. The route's rules come from `internal/platform/observability`, the contract the cluster manifests implement.
  - **Control:** `/__emu/observability/*` gives tests a read-only view of the store; `/__emu/reset` clears it.
  - An instance whose apps declare no telemetry runs only the OTLP receiver above. A capability whose prerequisites are missing refuses to start, naming them, and `check-project` reports it `unsupported`; no capability falls back to a lookalike of a component it declares.

### 4. Bounded Emulation for Kernel- and Container-Dependent Subsystems
Where Linux container runtimes or kernel dataplanes are absent on developer hosts:

- **Process Workload Runner (`PodRunner`)**: Watches `Pod` and `Job` resources created by `EphemeralJobReconciler` as well as consumer-declared `apps[]` (launched in topological `dependsOn` order as tenant `Pod` + `Service` objects in the consumer namespace), resolves `@sha256:`-pinned images (`imageMap`) in `release` mode or source commands in `source` mode into bounded child OS process groups inside per-pod workspace directories, mints projected `TokenRequest` files using the workload's declared `ServiceAccount` / audience, enforces declared HTTP/TCP readiness probes before marking the app/pod ready (failing `kakt emu up` hard with logs on failure), captures process logs, and maintains loopback `Service` resolution and forwarders matched generically against Kubernetes `Service` selectors. Cluster-local service URLs (`*.svc.cluster.local`) resolve strictly from declared Kubernetes `Service` resources (refusing undeclared cluster hosts rather than catching all); Docker host aliases in pod environments map to `127.0.0.1`.
- **Userspace Egress Proxy (`NetworkPolicyGuard`)**: Enforces ADR-106 containment via dedicated per-pod loopback HTTP/CONNECT proxies (`HTTP_PROXY`/`HTTPS_PROXY`), denying app ports marked internal-only, denying unpermitted loopback/RFC1918/metadata destinations (while allowlisting only each pod's own allocated local sidecar ports), enforcing namespace `CiliumNetworkPolicy` `toFQDNs` allowlists (plus manifest-declared external hosts), recording `network_denied` events, and transparently forwarding pod sidecar sync ports (`7070`/`7071`) to the emulator's `workspace-sync` store with expected `checkpointId` and `outcome` contracts. Kernel-level eBPF enforcement and gVisor container sandboxing are explicitly flagged as partial fidelity in Agent Sandbox Mode.
- **Platform Service Supervisor**: runs platform services that a capability declares (not tenant workloads) as supervised child process groups, reusing the `PodRunner` process machinery. Each service is an upstream release artifact, pinned by version and SHA-256 in an embedded manifest, fetched once into a cache outside instance state (`kakt emu fetch <capability>` prefetches for offline sandboxes); a mismatch refuses to start. Each has a declared memory ceiling and a readiness probe on its real endpoint, starts in declared order and stops in reverse, receives configuration rendered from the same templates as its cluster chart, and reads credentials only from 0600 files in instance state. Each runtime runs on the version its upstream supports (for JVMs, one pinned JDK per component). Services that share a consumer database server are isolated per instance by instance-named databases and replication objects, dropped on `down` and `reset`. The emulator's process remains the single lifecycle owner: ending it ends every supervised service.

### 5. Local Ephemeral PKI (Bounded Exception to ADR-035)
For Agent Sandbox Mode instances only, the emulator mints an isolated per-instance ECDSA Root CA and wildcard leaf certificate (`localhost`, `127.0.0.1`, and configured preview domain) paired with a combined trust bundle appending host system CAs (`ca-bundle.crt`). JVM services ignore PEM bundle variables, so the supervisor also generates a PKCS12 truststore (the JDK's `cacerts` plus the instance CA) and points each JVM at it. Verification is never disabled. Workload processes trust both emulator TLS listeners (such as preview hosts) and upstream external HTTPS providers (such as model gateways) without mutating global host trust stores. `cert-manager` remains the sole authority on all real clusters per ADR-035 and ADR-041.

### 6. Pre-Flight Compatibility, Agent Skill, and Control API
The emulator provides a pre-flight repository scanner (`check-project`) reporting per-feature fidelity (`supported` vs. `partial`), an installable coding-agent skill (`install-skill`), and an HTTP `/__emu/*` control interface exposing health, descriptor state, structured event timelines, pod logs, leak census, snapshot/restore, state reset, and synthetic Kubernetes fault injection.

### 7. Alternatives Considered
- **Docker/Kind/`k3d` local clusters**: Rejected as the primary mode because container daemons and privileged namespaces are unavailable inside agent sandboxes, per-test isolation is slow, and state resets require full cluster teardown.
- **Pure static HTTP mocks without Kubernetes**: Rejected because `EphemeralJob` state transitions, `PreviewAccess` webhooks, admission rejections, projected `ServiceAccountToken` validation, and `OwnerReference` lifecycles are verified only when real Kubernetes admission and Kamarkat Go reconcilers execute.

## Ownership

Per ADR-039, resources inside an active emulator instance are isolated to that instance's local state directory and ephemeral API server, leaving production cluster authorities untouched:

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Emulator Instance Descriptor & State Directory | Local instance JSON descriptor (`kakt-emu` cache) | Emulator CLI lifecycle (`up`/`ensure`/`down`/`run`) | Daemon hash & health check loop | Test runners & consumer dev orchestrators | Day-0 (Instance) |
| Kubernetes CRs (`EphemeralJob`, `PreviewAccess`, `CiliumNetworkPolicy`), `Pod`, `Service`, `Node`, `Namespace`, `ConfigMap`, `Secret` | Embedded `etcd` (`envtest` `kube-apiserver`) | Consumer runtime (`EphemeralJob` / `PreviewAccess`), baseline seeder, or `apps[]` declarer | Embedded Kamarkat Go reconcilers & `PodRunner` | Consumer apps & preview clients | Day-1+ (In-Instance) |
| Ephemeral CA, Wildcard Server Cert, and Combined Trust Bundle | Per-instance PKI directory (`ca.crt`, `ca-bundle.crt`, `server.*`) | Emulator startup bootstrap | Static per-instance lifetime | AgentGateway, PreviewHost, Sandbox Pods | Day-0 (Instance) |
| Consumer Apps, Sandbox Child Processes & Per-Pod Egress Proxies | In-memory `PodRunner` & `NetworkPolicyGuard` registries | `PodRunner` (bound to K8s `Pod` lifetime) | `PodRunner` `Pod`/`Service`/`Job` controllers & `apps[]` readiness supervisor | Declared apps, agent harness & preview workloads | Day-1+ (In-Instance) |
| Supervised platform services (`postgres`, `lakehouse`: Lakekeeper, Trino, OLake, S3 server) and their state | Instance state directory; instance-named databases when sharing external PostgreSQL | Platform Service Supervisor | Supervisor start order, readiness and `/__emu/reset` | Consumer apps, Trino, Lakekeeper | Day-1+ (In-Instance) |
| Application telemetry: the store, vmauth, the per-workload receivers and the query token | Instance state directory (`observability/`, the token in a 0600 file) | Platform Service Supervisor | Supervisor start order, readiness and `/__emu/reset` | Declaring apps; `/__emu/observability/*` | Day-1+ (In-Instance) |
| Pinned platform service artifacts (upstream releases, JDKs, native PostgreSQL, VictoriaMetrics and vmauth) | Artifact cache outside instance state, verified by SHA-256 | `kakt emu fetch` / cache preflight | Embedded pin manifest | Platform Service Supervisor | Day-0 (Host) |
| Consumer-supplied external PostgreSQL servers (`postgresUrl` override, `lakehouse.sourcePostgresUrl`, `lakehouse.analyticsPostgresUrl`) | The consumer's servers (when `capabilities.postgres` is not used) | The consumer | — | Consumer apps, Lakekeeper, OLake, emulated CNPG publications and subscriptions | Day-0 (Host) |
| Capability State (`MemoryS3`, `Credits`, `Billing`, `Vault`, `OTLP`, `Events`) | In-memory emulator stores (snapshotable) | `GatewayServer` & `/__emu/*` control API | In-process HTTP handlers & `/__emu/{reset,restore}` | Consumer SDK (`credits`, `billing`, `workspace-sync`, telemetry) | Day-1+ (In-Instance) |

## Consequences

### Positive
- Arbitrary consumer stacks run locally without Docker by declaring `apps[]` and `routes[]` in `kamarkat-emu.yaml` (`--mode release` for isolated acceptance against pinned artifacts; `--mode source` for working-tree development), while retaining real OIDC JWT validation, real Kubernetes admission, real Kamarkat reconcilers, `PreviewAccess`, and ADR-106 egress containment. Zero consumer-specific names or defaults exist inside `kamarkat`.
- AI agents and test suites can run concurrently in isolated ephemeral processes (`run`) or share warm deterministic daemons (`up` / `ensure --restore`) with resource-leak census enforcement (`census`).
- Infrastructure failures (admission rejections, unlabeled namespaces, missing storage configs, `ServiceAccount` omission, unpermitted egress) surface identically to cluster behavior during local runs rather than being masked by local-mode bypasses.

### Negative
- Host OS child processes lack Linux kernel namespace, cgroup, gVisor, and eBPF socket-level enforcement; non-HTTP raw L4 sockets bypass `HTTP_PROXY` containment, which must still be verified in real cluster CI.
- Application telemetry is stored through VictoriaMetrics' own OTLP ingestion, while a cluster translates through Alloy, so stored metric and label names are confirmed on a cluster before dashboards rely on them. There is no Grafana and no `<app>-observability` ConfigMap, and app processes are not network-isolated from the receivers and the route: only the declaring workloads are given their addresses and token.
- Container filesystem mounts (such as `/workspace` or `/shared/proxy.env`) are represented via environment variables and host working directories (`WORKSPACE_ROOT`, `AGENT_SDK_SKILLS_RUNTIME_BASE`, transparent `7070`/`7071` proxy routing), requiring explicit compatibility mapping in the consumer's emulator configuration.

## Impact

- Establishes Agent Sandbox Mode (`kakt emu`) as the standard Dockerless local integration runtime for Kamarkat consumer repositories.
- Grants a bounded, non-production exception to ADR-035/ADR-041 for per-instance ephemeral PKI inside emulator instances only.
- Encourages consumer repositories to retire custom host launchers and auth/policy bypasses in favor of `kakt emu up --config kamarkat-emu.yaml --mode <mode>` consuming `KAKT_*` platform bindings without altering production manifests or cluster controllers.
- Conformance is verified continuously by an independent non-consumer sample application exercising multi-app execution, declared routing, capabilities, and both `--mode release` and `--mode source` with zero emulator code changes.

## References

- ADR-003: Secrets Architecture
- ADR-035: Enterprise PKI and Delegated Trust via Infisical OSS
- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-041: Controller Responsibility Matrix
- ADR-043: Control Plane Authority Model
- ADR-078: The Observability Capability (addendum 12: application telemetry)
- ADR-052: Sandbox Compute and S3-Backed Workspaces
- ADR-066: The Platform Boundary
- ADR-088: The Tenant and the Application Are Different Axes
- ADR-106: Every sandbox is contained by default: allow-listed egress, default-deny ingress, bounded resources
- ADR-108: Session previews are served from a separate registrable domain, admitted by a platform handoff
- ADR-109: The Credit Authority
- ADR-110: An application acting for its user carries the user's own access token
- ADR-113: The Billing Capability
- ADR-116: The Box Serves Its Platform over MCP
- ADR-117: Self-Hosted Secret Management on OpenBao

---

## Addendum (2026-12-11): Consumer Callers (`backendDependencies` / `callers[]`) and Local GitHub Stand-In (`capabilities.github`)

### 1. Consumer Callers and Per-App OIDC Projects
To test cross-application and external caller-to-callee authorization without manually minting ad-hoc JWTs or bypassing `consumerApiValidator`:
- Declared apps (`apps[]`) accept `appId` (defaults to app `name`) and `backendDependencies: [<app-name>]`.
- External non-hosted callers (CLI test runners, CI hooks, integration harnesses) declare `callers: [{name, appId, backendDependencies}]` at the manifest root, exposing public client descriptors via `status` (`callers[]`) and mintable via `kakt emu token` or `POST /__emu/auth/token`.
- `OIDCServer` derives one deterministic project ID (`proj-<appId>`) and shared organization ID (`tenantId`) per declared app/caller and enforces registered client secrets and `urn:zitadel:iam:org:project:id:<targetProject>:aud` scope intersection on `POST /oauth/v2/token` (`client_credentials`, plus `password`/resource-owner exchange for `:user` callers).
- Managed callee processes receive `OIDC_ISSUER_URL`, `OIDC_JWKS_URL`, `OIDC_ORG_ID`, `OIDC_PROJECT_ID`, `OIDC_CLIENT_ID`, and `OIDC_ALLOWED_AZP` (`<clientId>=<callerAppId>:<user|service>`) only when declared callers depend on them; callers receive `OIDC_SERVICE_CLIENT_ID`, `OIDC_SERVICE_CLIENT_SECRET`, `OIDC_BACKEND_AUDIENCE_SCOPES`, and `OIDC_BACKEND_PROJECT_ID_<APP>`. Both service and user caller tokens omit `at_hash` so `rejectIdTokens` accepts caller access tokens.

### 2. Local GitHub Stand-In (`capabilities.github`) and Analytics Provenance Trust
To exercise GitHub App installation/OAuth, repository creation, PR creation/merge, CI workflow execution, OCI tar release creation, signed webhooks, and analytics build provenance completely offline:
- Enabling `capabilities.github: true` and `github:` starts in-process HTTP servers bound to loopback, exporting `KAKT_GITHUB_API_URL`, `KAKT_GITHUB_WEB_URL`, and `KAKT_GITHUB_SOURCE_HOST` (default `github.local`).
- Repositories are backed by real bare `git` repositories on disk under the instance `stateDir`; REST (repos, contents, Git Data refs/commits/trees/blobs, pulls, merge, check-runs, workflow runs/artifacts zip, immutable-releases, branch protection, releases/assets) and GraphQL (`markPullRequestReadyForReview`) operate against real git history and deliver HMAC-SHA256 webhooks through `AgentGateway` (`/v1/webhooks/<webhookName>`).
- Workflows under `.github/workflows/*.yml` matching `pull_request` or `push` triggers (with branch and path glob filtering) execute in isolated temporary checkouts via bash steps with local shims for `oras` (local OCI blob store + `--to-oci-layout`), `gh release create` (uploading assets before publishing `draft: false` so `release` webhooks see attached assets), and offline `npx` mapped through `github.packageOverrides`.
- When `capabilities.analytics: true` is also enabled, `AnalyticsSupervisor` trusts repositories on `https://<github.EffectiveSourceHost()>` in `TrustPolicy.Repositories` while keeping `https`-only and host validation intact. Zero consumer-specific names exist in emulator code.

---

## Addendum (2026-12-11): Incremental App Restarts, Sandbox Recycling, Live Config Apply, and Default State Retention

### 1. Single-App Restarts (`kakt emu app restart` / `POST /__emu/apps/{name}/restart`)
- `Emulator.RestartApp` resolves a single declared app's target using its current `mode` (`release` or `source`) and calls `PodRunner.RestartAppPod`, stopping only that app's process group (`SIGTERM` + grace + `SIGKILL`) and restarting it on its **existing** host port, Kubernetes `Service`, `Gateway` route, and OIDC identity bindings while leaving every other running app and all platform/database/GitHub/analytics state untouched.

### 2. Single-Sandbox Recycling (`kakt emu sandbox recycle` / `POST /__emu/sandboxes/{name}/recycle`)
- `PodRunner.resolvePodWorkspaceDir` backs pods whose `EphemeralJob.Spec.WorkspacePersistence` specifies `workspaceId` + `appId` with a durable host directory under `<stateDir>/workspaces/<namespace>/<appId>/<workspaceId>` (and `.global` symlink when `sharedWorkspaceId` is set) rather than a per-pod path.
- Default `sandbox recycle` deletes the `EphemeralJob` first (preventing `EphemeralJobReconciler` from spawning a replacement pod during teardown), runs `cleanupEphemeralJobDependents` (stopping processes and removing owned Pods/Services/PreviewAccesses/companions), and preserves `<stateDir>/workspaces/` so the next wake loads fresh packs/skills into the same workspace. Passing `?podOnly=true` (`--pod-only`) deletes only the running Pod so `EphemeralJobReconciler` replaces it in-place without waiting for the consumer to recreate the `EphemeralJob`.

### 3. Incremental Config Apply (`kakt emu apply` / `POST /__emu/apply` & Live `up`/`ensure`)
- `Emulator.ApplyConfig` diffs compiled per-app targets (`appTargetDigest`, including resolved command, workdir, env, ports, identity, telemetry, and analytics bindings). Unchanged apps keep running undisturbed on their existing ports; added apps launch via `launchSingleDeclaredApp`; removed apps stop via `RemoveAppPod`; only apps whose compiled target changed restart on their preserved ports.
- `Secrets`, `Callers`/`BackendDependencies` (`OIDCServer.ConfigureCallers`), newly added `Databases[]` (`PostgresSupervisor.EnsureDatabases`), `Gateway` routes, `Webhooks`, `GitHubServer.ApplyConfig`, `ImageMap`, and `NetworkPolicyGuard` dynamic rules update in-place. Structural mutations (`namespace`, `tenantId`, `appId`, `platformNamespace`, `capabilities.*` toggles, `postgresUrl`, or removing `databases[]`) fail fast with `409 Conflict`. Running `kakt emu up`/`ensure` against a running daemon whose config hash changed applies deltas in-place rather than tearing down or wiping state.

### 4. Default State Retention Across `down`/`up` and Quiesced Disk Snapshots
- `kakt emu down` (with or without `--all`) stops the background daemon and clears only the active runtime descriptor, retaining `<stateDir>` (`PGDATA`, GitHub stand-in bare repos/releases/metadata, Analytics OCI store/`models/`/`registry.json`/`AnalyticsModelSet` CRs, Gateway `S3`/`Credits`/`Billing`, `OpenFGA`, and sandbox `workspaces/`) by default. `kakt emu up`/`ensure` automatically resumes from retained `<stateDir>` on startup. State deletion is explicit via `--purge`, `kakt emu purge`, or `--fresh`.
- `pglite` is unsuitable as a replacement for supervised native PostgreSQL 18.7 because consumer stacks and `capabilities.analytics` / `capabilities.lakehouse` rely on concurrent pooled + `LISTEN`/`NOTIFY` client connections, multi-role DDL with `CONNECTION LIMIT`, declarative range partitioning, advisory locks, and `wal_level=logical` replication. Retaining `PGDATA` across `down`/`up` avoids repeated `initdb` cost while preserving full Postgres fidelity.
- `SaveSnapshot` / `RestoreSnapshot` (`kakt emu snapshot save|restore|list`, `POST /__emu/snapshot?name=...`, `POST /__emu/restore?name=...`) write and restore self-contained disk snapshots under `<stateDir>/snapshots/<name>/`. Because the cached PostgreSQL 18 distribution ships `initdb`, `pg_ctl`, and `postgres` without `pg_dump`, Postgres snapshots quiesce (`pg_ctl -m fast stop`), copy `PGDATA`, and restart on the exact same loopback port (`s.Port`), while Analytics runtime processes pause/resume behind a persistent Cube reverse proxy (`CubeURL`), OpenFGA serializes protobuf models/tuples via `protojson`, and declared apps cleanly reconnect.

### 5. Projected ServiceAccount Identity Token Renewal (`KAKT_IDENTITY_TOKEN_FILE`)
- `PodRunner.launchPodProcess` extracts both the audience and `ExpirationSeconds` from the Pod's projected `ServiceAccountToken` volume (matching the cluster `ephemeraljob-operator` default of `600s` when `identityToken.expirationSeconds` is omitted, or `3600s` fallback when unspecified), and starts a per-pod renewal goroutine bound to the child process lifecycle.
- At half the remaining TTL (`ttl / 2`), `PodRunner` mints a fresh bound `TokenRequest` with identical audience, ServiceAccount `sub`, and `Pod` `BoundObjectRef` (`Name` + `UID`) and atomically replaces `KAKT_IDENTITY_TOKEN_FILE` (`tmp` + `rename`). Renewal failures preserve the last valid token on disk, log to stderr naming the sandbox and namespace, emit `identity_token_renewal_failed` in `/__emu/events`, and retry on short backoff.

---

## Addendum (2026-12-12): Product-Loop Diagnostics, Live Mode Switching, Declarative GitHub ACL/Sync, Read-Only SQL, and Stable Instance State
To support long-running product development and agent-loop testing cleanly without breaking emulator generality:
1. **Per-app mode & stale release build detection:** `apps[].mode` overrides instance `mode`, while `status`, `up`, and `ensure` compare release artifacts (`artifact.artifactPaths` / `artifact.sourcePaths`, or inferred `imageMap` entrypoints vs `workdir`) against source timestamps and warn prominently when an artifact is older than its source (`--strict-fresh` fails on stale builds).
2. **Live mode switching:** `kakt emu app mode <app> <release|source>` (`POST /__emu/apps/{name}/mode`) and `kakt emu mode <release|source>` (`POST /__emu/mode`) switch one app or all apps in-place without stopping sibling apps, moving ports, or losing database/GitHub/analytics state, and persist per-app mode overrides in `<stateDir>/state/modes.json`.
3. **Persistent, followable logs:** `PodRunner` tees all stdout/stderr into `<stateDir>/logs/apps/<app>.log` (and `<stateDir>/logs/pods/<ns>/<pod>.log`) across restarts and serves tail/streaming logs via `GET /__emu/apps/{name}/logs` and `kakt emu logs <app> [-f] [-n] [--path]`.
4. **Declarative GitHub repos, App ACLs & local commit sync:** `github.repositories[]` seeds bare repos cleanly on startup/`apply` (from `sourceRepo` + `ref` when specified) with installation/repo-scoped App ACLs enforced on installation tokens and repo REST/Git endpoints; `kakt emu github access {list,grant,revoke}` (`/__emu/github/access*`) manages grants and emits signed webhooks; `kakt emu github status` and `sync` surface local vs emulated commit/dirty drift and advance stand-in branches to a chosen commit.
5. **Read-only SQL inspection:** `kakt emu db list|tables|query|shell` connects over `pgx` inside `pgx.TxOptions{AccessMode: pgx.ReadOnly}` transactions against `Endpoints.Databases` so developers can inspect records safely without external `psql`.
6. **Registry isolation, disambiguated teardown & stable ports:** Only `kakt emu serve` enables descriptor persistence (`SetPersistDescriptor(true)`), keeping in-process Go tests out of developer instance registries; `kakt emu down` fails fast naming existing instances when `default` is absent and no `--name` or `--all` is passed; `<stateDir>/state/ports.json` persists listener and app ports for reuse on resume and `kakt emu urls` exposes current URLs.

---

## Addendum (2026-12-25): Local Gitea (`capabilities.gitea`)

`capabilities.gitea` runs a pinned upstream Gitea beside the GitHub stand-in, for consumers whose Git provider is Gitea. The two are independent, and Gitea is off by default.
- **Runtime:** the released Gitea binary, verified by SHA-256 and cached by `kakt emu fetch gitea`. It uses SQLite and serves HTTPS on loopback with the instance's certificate. Its home directory is private to the instance, because Gitea writes to `~/.ssh`.
- **Declared state:** `gitea:` declares users, organisations, repositories and access tokens. What is missing is created on `up` and `apply`; nothing is ever deleted. Tokens and the administrator's password are in `0600` files, and tokens stay valid across restarts.
- **State:** `<stateDir>/gitea/data/` survives `down` and `up`, and is part of disk snapshots and backups (ADR-125 §3).
- **Limits:** it has no Actions runner, and it is refused on `substrate: k3s`.

## Amendment (2026-12-25, Proposed): Gitea is the default repository host, with a contained runner

Git hosting is a platform capability (ADR-126). In the emulator, `capabilities.gitea` provides it by default; the
GitHub stand-in, and remote GitHub, are chosen explicitly.

### 1. The default host

- A repository a product provisions is on Gitea unless the product names `github` for it (ADR-126 §1). The host
  is recorded with the repository; nothing switches it implicitly.
- Repositories, deploy tokens and webhooks are created on demand through Gitea's API by the product's machine
  identity and Kamarkat's credential lifecycle (ADR-126 §3), in addition to `gitea:`'s declared state.
- The git proxy forwards to Gitea for a Gitea repository.

### 2. Branch protection that makes a merge safe

For a protected branch, the product sets Gitea's own controls (ADR-126 §4):
- required status checks (`EnableStatusCheck`, `StatusCheckContexts`) naming every required check;
- `BlockOnOutdatedBranch`.

The required checks run on the pull request's exact head commit. A change to the base makes the pull request
outdated: it cannot merge until its head is updated and the required checks pass again on the new head. A
pull request that merges is therefore current with its base and has passed every required check on the commit
it merges. This is the merge-safety contract at Gitea 28.5.0; nothing computes or gates on a separate merge
result.

### 3. Each Actions job runs as a Job-mode EphemeralJob

Gitea Actions jobs run on Kamarkat's existing job compute, not on a runner beside the Gitea server and not in a
containment of their own.
- **One EphemeralJob per job** (ADR-052, Job mode, as the app build already runs): it starts a pinned runner
  registered for that one job, runs the job, and ends; the EphemeralJob and its files are destroyed whatever the
  outcome.
- **Containment is ADR-106's and isolation ADR-107's**, unchanged: a dedicated root filesystem, no host home
  directory, no Docker socket, egress only through the job's policy. In the emulator, kakt runs the EphemeralJob
  with its Actor containment.
- **Credentials:** the job holds only Gitea's job token for its repository and run. Nothing persists between
  jobs.
- **Pinned and offline:** the runner binary and every action a job uses are pinned and served from the
  instance's caches; a job never fetches an unpinned action.
- **Version:** `gitea-runner` 6.2.1, registered with `--ephemeral` and a `:host` label, so its steps run in the
  EphemeralJob's containment. Fetched by its GPG-signed checksums; a validation runs a job against Gitea 28.5.0
  as the first delivery step (ADR-126 §4).
- The GitHub stand-in's workflow steps run the same way, in a Job-mode EphemeralJob per job. Its present
  execution of steps as unrestricted host shells is replaced.

### 3a. Secrets are encrypted at rest

The emulator's `kube-apiserver` encrypts Secrets at rest (`--encryption-provider-config`) with a per-instance
key held in a `0600` file beside the instance state, so a copied `etcd` directory or snapshot exposes no
credential. Clusters encrypt with KMS v2 (ADR-100, ADR-105); the emulator runs neither OpenBao nor ESO, and the
Secret is the same delivery contract (ADR-126 §3).

### 3b. The artefact signer stands alone

ADR-123 §4a's signer (the per-instance key and `POST /v1/sign`) runs whenever the OCI registry runs, not only
with `capabilities.analytics`, so business releases are signed by the same signer (waypoint ADR-069 §5a).

### 3c. Previews open in the person's browser

The preview host is the one listener a person's browser opens, so it serves HTTP on loopback, a secure
context to the browser (ADR-108, amendment 2026-12-25). It is listening before the preview operator starts, so
each preview link carries its port. Every other listener keeps the instance's TLS, and no host trust store
changes.

### 3d. The emulator's identity provider covers staff and machine callers only

kakt's in-process issuer serves what the platform's identity provider serves to staff and machine callers:
discovery, JWKS, client-credentials tokens for declared callers, minted test tokens, and the local person the
gateway injects on `inject` routes. It holds no application's end users. An application whose apps have their own
users (a business's customers, ADR-094 amendment 2026-12-25) keeps them itself: its identity library runs in its
own process on its own database, exactly as on a cluster, and kakt runs, fetches and emulates nothing for it. The
application's app route is declared `auth: none` with `appHosts` (ADR-108 amendment 2026-12-25), so the gateway
never presents the local person to the application on a request from an app host.

### 4. Acceptance criteria

1. With no `github` choice, a new repository is on Gitea; with `github`, on the stand-in.
2. A pull request whose head fails a required check cannot merge; one whose base moved cannot merge until
   updated and passing again.
3. A job cannot read the host's home directory, open a Docker socket, or reach a host its policy does not allow;
   its files are gone after it ends; a second job sees nothing of the first.
4. The runner and every action a job uses resolve from the instance's caches with the network to the internet
   closed.
5. The `etcd` data directory holds no Secret value in plaintext.
6. A business release is signed and its attestation verified with `capabilities.analytics` off.
