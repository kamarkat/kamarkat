# ADR-119: Local Platform Emulator in Agent Sandbox Mode

**Date:** 2026-12-03
**Status:** Accepted
**Amended:** 2026-12-04 for `capabilities.lakehouse` (ADR-118): §3 adds the capability; §4 adds the platform service supervisor; §5 adds JVM truststores; Ownership adds the consumer's PostgreSQL servers and the artifact cache. Spec: `.agents/spec/emu/plan2.md`.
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
- **Attachable warm daemons**: Maintains a named background instance keyed by a canonical hash of the consumer emulator manifest. Subsequent invocations reuse the running instance when its canonical hash matches, or cleanly replace it when configuration drifts.

### 2. Real Kubernetes API, Admission, and Kamarkat Controllers
No custom mock Kubernetes API server is permitted. Each emulator instance embeds upstream `kube-apiserver` and `etcd` (`envtest`) with standard `ServiceAccount` admission enabled, loads Kamarkat's embedded CRD schemas (`EphemeralJob`, `PreviewAccess`, and platform CRDs), enforces `PodSecurity` restricted baseline rules and Kyverno-equivalent `ValidatingAdmissionPolicy` digest rules, seeds virtual worker `Node` objects for placement classes (`home` and `burst`), populates namespace labels (`app-id`, `tenant-id`) and fleet storage ConfigMaps/Secrets (`<fleetId>-config`, `<fleetId>-sdk-secrets`), and runs Kamarkat's unmodified `EphemeralJob` and `PreviewAccess` Go controllers and validating webhook in-process.

### 3. Platform Layering Alignment (ADR-066)
Emulator subsystems strictly follow ADR-066's separation between always-present platform machineries and opt-in capabilities:

- **Machineries (always enabled)**: Kubernetes control plane (`EphemeralJob`, `PreviewAccess`), OIDC/JWKS issuer and token validation, AgentGateway front-door routing (`/api/*` token injection, `/internal/*` `403` refusal, `/_platform/preview-access/*`, `/v1/webhooks/*`), `preview-access` platform server (`/_handoff` and domain cookies), `agent-vault` credential/CA endpoints, S3 object store and `workspace-sync`, and OTLP receiver.
- **Capabilities (explicitly enabled per manifest)**: `credits` (Formance-compatible non-overdraft ledger with AgentGateway CEL `force` protection per ADR-109), `billing` (Lago-compatible customer, plan, subscription, invoice, and webhook-signing APIs per ADR-113), `platformMcp`, `openfga`, and `lakehouse` (ADR-118: the real Lakekeeper, Trino and OLake under the platform service supervisor, with OpenFGA and OPA in-process; off by default). Requests to unenabled capability endpoints return `501 Not Implemented`. A capability whose prerequisites are missing refuses to start, naming them, and `check-project` reports it `unsupported`; no capability falls back to a lookalike of a component it declares.

### 4. Bounded Emulation for Kernel- and Container-Dependent Subsystems
Where Linux container runtimes or kernel dataplanes are absent on developer hosts:

- **Process Workload Runner (`PodRunner`)**: Watches `Pod` and `Job` resources created by `EphemeralJobReconciler`, resolves `@sha256:`-pinned images through the consumer's `imageMap` into bounded child OS process groups inside per-pod workspace directories, mints projected `TokenRequest` files (`waypoint-sdk` audience), waits for declared HTTP/TCP readiness probes before reporting `PodReady`, captures process logs, and maintains loopback `NodePort` `Service` forwarders matched generically against `Service.spec.selector`. Cluster-local service URLs and Docker host aliases in pod environments are translated to active host emulator endpoints.
- **Userspace Egress Proxy (`NetworkPolicyGuard`)**: Enforces ADR-106 containment via dedicated per-pod loopback HTTP/CONNECT proxies (`HTTP_PROXY`/`HTTPS_PROXY`), denying SDK internal port `3000`, denying unpermitted loopback/RFC1918/metadata destinations, enforcing namespace `CiliumNetworkPolicy` `toFQDNs` allowlists (plus manifest-declared external hosts and loopback pack servers), recording `network_denied` events, and transparently forwarding pod sidecar sync ports (`7070`/`7071`) to the emulator's `workspace-sync` store with expected `checkpointId` and `outcome` contracts. Kernel-level eBPF enforcement and gVisor container sandboxing are explicitly flagged as partial fidelity in Agent Sandbox Mode.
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
| Kubernetes CRs (`EphemeralJob`, `PreviewAccess`, `CiliumNetworkPolicy`), `Pod`, `Service`, `Node`, `Namespace`, `ConfigMap`, `Secret` | Embedded `etcd` (`envtest` `kube-apiserver`) | Consumer runtime (`EphemeralJob` / `PreviewAccess`) or baseline seeder | Embedded Kamarkat Go reconcilers & `PodRunner` | Consumer SDK & preview clients | Day-1+ (In-Instance) |
| Ephemeral CA, Wildcard Server Cert, and Combined Trust Bundle | Per-instance PKI directory (`ca.crt`, `ca-bundle.crt`, `server.*`) | Emulator startup bootstrap | Static per-instance lifetime | AgentGateway, PreviewHost, Sandbox Pods | Day-0 (Instance) |
| Sandbox Child Processes & Per-Pod Egress Proxies | In-memory `PodRunner` & `NetworkPolicyGuard` registries | `PodRunner` (bound to K8s `Pod` lifetime) | `PodRunner` `Pod`/`Service`/`Job` controllers | Agent harness & preview workloads | Day-1+ (In-Instance) |
| Supervised platform services (`lakehouse`: Lakekeeper, Trino, OLake, S3 server) and their state | Instance state directory; instance-named databases on the consumer's PostgreSQL servers | Platform Service Supervisor | Supervisor start order, readiness and `/__emu/reset` | Consumer backend (Trino, Lakekeeper) | Day-1+ (In-Instance) |
| Pinned platform service artifacts (upstream releases, JDKs) | Artifact cache outside instance state, verified by SHA-256 | `kakt emu fetch` / first `up` | Embedded pin manifest | Platform Service Supervisor | Day-0 (Host) |
| Consumer PostgreSQL 18 servers (`postgresUrl`, `lakehouse.sourcePostgresUrl`, `lakehouse.analyticsPostgresUrl`) | The consumer's servers | The consumer | — | Consumer SDK, Lakekeeper, OLake, emulated CNPG publications and subscriptions | Day-0 (Host) |
| Capability State (`MemoryS3`, `Credits`, `Billing`, `Vault`, `OTLP`, `Events`) | In-memory emulator stores (snapshotable) | `GatewayServer` & `/__emu/*` control API | In-process HTTP handlers & `/__emu/{reset,restore}` | Consumer SDK (`credits`, `billing`, `workspace-sync`, telemetry) | Day-1+ (In-Instance) |

## Consequences

### Positive
- Consumer stacks (including Waypoint frontend, BFF, SDK, multi-pack `agent-serve`, and Python `agent-sdk` sandboxes) run locally without Docker while retaining real OIDC JWT validation, real Kubernetes admission, real Kamarkat reconcilers, `PreviewAccess`, and ADR-106 egress containment.
- AI agents and test suites can run concurrently in isolated ephemeral processes (`run`) or share warm deterministic daemons (`up` / `ensure --restore`) with resource-leak census enforcement (`census`).
- Infrastructure failures (admission rejections, unlabeled namespaces, missing storage configs, `ServiceAccount` omission, unpermitted egress) surface identically to cluster behavior during local runs rather than being masked by local-mode bypasses.

### Negative
- Host OS child processes lack Linux kernel namespace, cgroup, gVisor, and eBPF socket-level enforcement; non-HTTP raw L4 sockets bypass `HTTP_PROXY` containment, which must still be verified in real cluster CI.
- Container filesystem mounts (such as `/workspace` or `/shared/proxy.env`) are represented via environment variables and host working directories (`WORKSPACE_ROOT`, `AGENT_SDK_SKILLS_RUNTIME_BASE`, transparent `7070`/`7071` proxy routing), requiring explicit compatibility mapping in the consumer's emulator configuration.

## Impact

- Establishes Agent Sandbox Mode (`kakt emu`) as the standard Dockerless local integration runtime for Kamarkat consumer repositories.
- Grants a bounded, non-production exception to ADR-035/ADR-041 for per-instance ephemeral PKI inside emulator instances only.
- Encourages consumer repositories to retire auth/policy bypasses in favor of `WAYPOINT_ENV=emulated` pointing at `kakt emu` endpoints without altering production manifests or cluster controllers.

## References

- ADR-003: Secrets Architecture
- ADR-035: Enterprise PKI and Delegated Trust via Infisical OSS
- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-041: Controller Responsibility Matrix
- ADR-043: Control Plane Authority Model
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
