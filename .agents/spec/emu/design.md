# Kamarkat Emulator Design Proposal — Agent Sandbox Mode (`kakt emu`)

> **Scope**: **Agent Sandbox Mode only** (zero Docker, zero Kind, zero `k3d`). Every AI agent or developer test suite can either **spawn its own isolated `kakt emu` process** (`:0` ports, ephemeral keys, isolated state) or **attach to an existing warm `kakt emu` process** on the local machine.
>
> Every proposal below explicitly states its **Source Design Reference** and whether it is **Standard Reuse** or **Custom Implementation (requires approval)**.

---

## 1. Core Requirements & Design Principles

| Proposal | Classification | Source Design Reference |
|---|---|---|
| **Zero-container sandbox execution** (no Docker/Kind/`k3d`; runs natively as OS processes with bounded execution) | **Standard Reuse** | `aws-emulator`: [vendor/engine/src/lib.rs](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/vendor/engine/src/lib.rs#L9-L61) (*"Containers and external processes are not available to a generated emulator yet"*; bound & contain execution) |
| **Isolated per-agent/per-test instances** (`:0` ports, per-instance signing keys & state store, zero cross-run leakage) | **Standard Reuse** | `aws-emulator`: [core/embedded/src/lib.rs](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/core/embedded/src/lib.rs#L15-L62), [README.md](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/README.md#L25-L27); `alchemy`: `ScratchStack` + `scratchLocks` in `packages/alchemy-test/src/Core.ts` |
| **Warm attachable daemon + config hash reuse** (survives consumer hot reloads; auto-restarts only when config changes) | **Standard Reuse** | `alchemy`: `Sidecar.ts` & `LocalProvider.ts` (`canonicalHash`, `instanceId`) under `packages/alchemy/src/Local/` |
| **Single consumer code path** (retire `WAYPOINT_ENV=local` auth/policy bypasses; swap endpoints/tokens, never security logic) | **Standard Reuse** | `alchemy`: `flociDual` + `ProviderContext` (`packages/aws/src/Local/FlociServices.ts`); `waypoint`: `local:stack-k8s` gaps in [local-stack-k8s.ts](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/packages/deploy/stack/local-stack-k8s.ts) & [scripts/local/README.md](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/scripts/local/README.md) |
| **Real Kubernetes control plane (`kube-apiserver` + `etcd`)** (zero custom K8s API server) | **Standard Reuse** | Kubernetes `sigs.k8s.io/controller-runtime/pkg/envtest` standard + `kamarkat` embedded CRD bases (`operators/*/config/crd/bases/*.yaml`) |
| **Real Kamarkat Go operators & MCP** | **Standard Reuse** | `kamarkat`: [ephemeraljob_controller.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/operators/ephemeral-job-operator/internal/controller/ephemeraljob_controller.go), `internal/previewaccess/`, `operators/hub-operator/`, [boxmcp/tools.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/internal/platform/boxmcp/tools.go) |

---

## 2. Process Lifecycle: Spawn Isolated vs. Attach to Existing

`kakt emu` manages instance descriptors (`pid`, `configHash`, `endpoints`, `kubeconfigPath`, `caCertPath`, `startedAt`) under `$XDG_RUNTIME_DIR/kakt-emu/` (or `~/.cache/kakt-emu/instances/<id>/`).

```mermaid
flowchart LR
    Agent["AI Agent / Test Runner"] --> Mode{"kakt emu ensure / run"}
    Mode -->|"--isolated (default for CI/tests)"| Spawn["Spawn fresh kakt emu process\n(:0 ports, fresh keys, tmpdir state)"]
    Mode -->|"--attach / --instance name"| Check{"Healthy instance &\ncanonicalHash matches?"}
    Check -->|"Yes"| Reuse["Attach to existing process\n(optional POST /__emu/restore)"]
    Check -->|"No / stale hash"| Replace["Stop stale process &\nspawn fresh warm daemon"]
    Spawn --> Run["Export KUBECONFIG, OIDC, Gateway,\nPreview, Capabilities -> run tests"]
    Reuse --> Run
    Run --> Teardown["GET /__emu/census (leak check)\n+ cleanup if --isolated"]
```

### Supported CLI Flows & Source Mapping

| Command | Behavior | Classification & Source Design Reference |
|---|---|---|
| `kakt emu run -- <cmd>` | Spawns fresh isolated `kakt emu` (`:0` ports, fresh keys, tmpdir state), exports env + `KUBECONFIG`, runs `<cmd>`, verifies leak census, tears down process group. | **Standard Reuse** — `aws-emulator` per-instance isolation ([core/embedded/src/lib.rs](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/core/embedded/src/lib.rs)); `alchemy` `Effect.ensuring` cleanup (`packages/alchemy-test/src/Core.ts`); Cobra CLI pattern from [cmd/kakt/main.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/cmd/kakt/main.go). |
| `kakt emu up --name dev` | Starts/keeps warm background `kakt emu` process (`instances/dev.json` + `.env.emu`). | **Standard Reuse** — `alchemy` warm sidecar (`packages/alchemy/src/Local/Sidecar.ts`); `kubefirst` background launch pattern ([internal/launch/cmd.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/reference-projects/civo/kubefirst/internal/launch/cmd.go)). |
| `kakt emu ensure --name dev -- <cmd>` | Attaches to healthy `dev` instance if `canonicalHash` matches (else restarts cleanly), optionally restores snapshot, runs `<cmd>`, leaves daemon warm. | **Standard Reuse** — `alchemy` `canonicalHash` diffing (`packages/alchemy/src/Local/LocalProvider.ts`) + `kubefirst` idempotent step checks ([internal/step/stepper.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/reference-projects/civo/kubefirst/internal/step/stepper.go)). |
| `kakt emu down [--name dev \| --all]` | Cleanly terminates managed `kakt emu` process(es) and prunes temp directories. | **Standard Reuse** — `kubefirst` `Down()` ([internal/launch/cmd.go#L463-L498](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/reference-projects/civo/kubefirst/internal/launch/cmd.go#L463-L498)); `alchemy` `instanceId`-guarded teardown (`LocalProvider.ts`). |

---

## 3. Architecture Inside a Single `kakt emu` Process

```mermaid
flowchart TB
    subgraph AgentProcess["Consumer / Test Process (e.g. waypoint-sdk, bff, frontend, vitest)"]
        App["Consumer Code (unmodified auth, K8s & preview paths)"]
    end

    subgraph EmuProcess["Single kakt emu Process (127.0.0.1:<ephemeral-ports>)"]
        Tools["Pinned Tool Runtime: kube-apiserver + etcd (envtest) + mkcert"]
        Admission["Real K8s Admission: OpenAPI CRDs + PSA restricted + CEL policies"]
        Reconcilers["Real Kamarkat Go Controllers: EphemeralJob, PreviewAccess, AINativeSaaS"]
        PodRunner["[CUSTOM #1] Process Workload Runner (Pods/Jobs -> child OS processes)"]
        NetProxy["[CUSTOM #2] Userspace Cilium Egress Proxy (toFQDNs, deny :3000, allow :3009, peer)"]
        Auth["OIDC/JWKS + TokenReview + Embedded OpenFGA"]
        GW["[CUSTOM #3a] AgentGateway Proxy + Real preview-access (platform mode)"]
        SecretsS3["OpenBao/ESO Materializer + [CUSTOM #3b] agent-vault Proxy + S3/workspace-sync"]
        Caps["Enabled Capabilities: [CUSTOM #3c] Credits/Billing Contract Engines + OTLP + TenantDB"]
        Obs["Observability & Control: boxmcp + [CUSTOM #4] /__emu/{snapshot,restore,reset,faults,census}"]
    end

    App -->|"KUBECONFIG, OIDC_ISSUER_URL, CREDITS_URL, NODE_EXTRA_CA_CERTS"| EmuProcess
    Reconcilers --> PodRunner
    PodRunner -->|"Injected IdentityToken + proxy env + tmpdir /workspace"| NetProxy
    NetProxy -->|"Allowed calls (:3009, webhooks, callbacks)"| App
```

### Component-by-Component Specification & Source References

#### A. Standard Reuse Components (No Custom Design)
1. **Self-Contained Pinned Tool Bootstrap**:
   - *Design*: Downloads/caches pinned `kube-apiserver`, `etcd`, `mkcert`, and `openbao` binaries into `~/.cache/kakt-emu/tools/<bundle-version>/`—eliminating sibling `../kamarkat` coupling.
   - *Source Reference*: `kubefirst` ([internal/launch/cmd.go#L49-L138](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/reference-projects/civo/kubefirst/internal/launch/cmd.go#L49-L138)); `kamarkat` (`internal/platform/embedded/`).
2. **Kubernetes API, CRDs, PSA & CEL Admission (`envtest`)**:
   - *Design*: Runs isolated `kube-apiserver` + `etcd` on `127.0.0.1:0`, loading Kamarkat's embedded CRDs (`EphemeralJob`, `PreviewAccess`, `AINativeSaaS`, `SpokePool`, `TenantDatabase`, `HubEnvironment`), `PodSecurity: enforce=restricted`, and Kyverno-equivalent `ValidatingAdmissionPolicy` CEL rules (`@sha256:` image digests, resource limits, cost labels), plus `TokenReview` (`audience: waypoint-sdk`).
   - *Source Reference*: Kubernetes `envtest`; `kamarkat` CRD bases (`operators/*/config/crd/bases/*.yaml`); `waypoint` `reviewSandboxIdentity` ([packages/sandbox-k8s/src/index.ts#L52-L100](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/packages/sandbox-k8s/src/index.ts#L52-L100)); `setup-kind.sh` PSA failure history.
3. **Real Kamarkat Controllers & Preview Server**:
   - *Design*: Imports Kamarkat's actual `EphemeralJobReconciler`, `PreviewAccess` reconciler + admission webhook (`409 PreviewTargetInUse`, `expiresAt`, `embeddableBy`), and `AINativeSaaSReconciler` wired directly to `envtest`. Runs real `preview-access` in `platform` mode (`/_handoff`, `__Host-zo-preview` cookies) over `mkcert` HTTPS on `*.preview.localhost:<port>`.
   - *Source Reference*: `kamarkat` [ephemeraljob_controller.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/operators/ephemeral-job-operator/internal/controller/ephemeraljob_controller.go), `operators/ephemeral-job-operator/internal/previewaccess/`, `operators/hub-operator/`; `kubefirst` [cmd/k3d/mkcert.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/reference-projects/civo/kubefirst/cmd/k3d/mkcert.go).
4. **Embedded `openfga` & `openbao server -dev` + `boxmcp`**:
   - *Design*: Embeds upstream `openfga` Go server (in-memory datastore) to satisfy Waypoint `ADR-074`, runs `openbao server -dev` (pinned subprocess) for real KV/PKI secret delivery, and serves Kamarkat's existing `boxmcp` read-only tools.
   - *Source Reference*: `waypoint` `docs/adr/074-waypoint-owns-tenancy-and-authorization.md`; `kamarkat` ADR-117 (`openbao`), ADR-116 ([boxmcp/tools.go](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/internal/platform/boxmcp/tools.go)).
5. **Local `TenantDatabase` Provisioning**:
   - *Design*: Connects to local Postgres (or ephemeral local Postgres) and creates per-tenant databases and `tenant_<tenantId>_<appId>_user` non-superuser roles.
   - *Source Reference*: `kamarkat` ADR-099 / ADR-112, `manifests/spoke/spoke-catalog/infra/tenant-db/xrd.yaml`.

#### B. Custom Implementations (Explicit Approval Required)

| # | Custom Component | Why Standard Reuse Alone Is Not Enough | Nearest Reference Pattern & Justification |
|---|---|---|---|
| **Custom #1** | **Process Workload Runner** (`Pod`/`Job` → OS subprocesses) | `envtest` (`kube-apiserver` + `etcd`) has no `kubelet`, so `EphemeralJobReconciler` Pods stay `Pending` without Docker/Kind/`k3d`. | Inspired by `aws-emulator`'s bounded execution ([vendor/engine/src/lib.rs#L51-L61](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/vendor/engine/src/lib.rs#L51-L61)). Small Go controller (~300–500 LOC) watching `Pod`/`Job` objects, mapping `@sha256:` digests via `imageMap` to local workspace commands (`agent-sdk`, `app-renderer`), injecting `IdentityToken` + `/workspace` tmpdir, and updating `Pod.Status`/`Logs`/`Events`. |
| **Custom #2** | **Userspace `CiliumNetworkPolicy` Guard Proxy** | Kernel Cilium eBPF is unavailable without Linux/Kind/Docker, yet `waypoint-sdk` sandboxes must still fail if they reach forbidden SDK port `3000` or unlisted `toFQDNs` (`ADR-106`). | Modeled on `alchemy`'s scoped proxy (`allow` request filters in `Gateway.ts`). Per-job proxy (`HTTP_PROXY`/`ALL_PROXY`) reading namespace `CiliumNetworkPolicy` CRDs (`toFQDNs`, `:3000` deny, `:3009` allow, `peer`, RFC1918 deny) and logging `NetworkPolicyDenied` events. |
| **Custom #3** | **OpenAPI-Generated In-Process Wire Emulators** (`Zitadel` OIDC, `AgentGateway` CEL/webhooks, `agent-vault`, `workspace-sync`/S3, `Formance` `credits`, `Lago` `billing`) | Running full upstream `Zitadel` + `Rust AgentGateway` + `Lago` + `Gotenberg` (amd64) + `Formance` requires heavy multi-container/DB stacks impossible in a single Dockerless sandbox process. | Follows `aws-emulator`'s spec-driven codegen (`vendor/build-support`, `501 NotImplemented`, `x-emulator-panic: contained`) + `alchemy/Gateway.ts` (zero-credential egress proxy) + `kamarkat` [components.yaml#L168-L171](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/manifests/architecture/components.yaml#L168-L171) (`agent-vault`), ADR-109 (`credits`), ADR-113 (`billing`), ADR-052 (`workspace-sync`). *(Note: `openbao` and `formance/ledger` can be swapped for single pinned binaries if preferred.)* |
| **Custom #4** | **`/__emu/*` Control API & `emu_*` MCP Tools** (`snapshot`, `restore`, `reset`, `faults`, `census`, `emu_admission_denials`, `emu_network_denials`, `emu_auth_trace`, `emu_callbacks`, `emu_topology`) | Kamarkat's `boxmcp` is read-only cluster state; it has no emulator fault injection, state snapshot/reset, or post-test leak census. | Directly modeled on `aws-emulator` (`/__admin/health` in `core/router/src/main.rs`) and `alchemy` (`Events.ts`, `Drift.scan`, `nuke` leak census in `packages/alchemy/src/Alchemist/`, `readGraph` in `demos/effect-prezzy/capture/graph.ts`). |

---

## 4. Agent Tooling, Observability & Fidelity Gate

| Feature | Classification & Source Design Reference |
|---|---|
| **Pre-flight project scanner (`kakt emu check-project`)** | **Standard Pattern** — `aws-emulator` `check-project` ([README.md#L31](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/README.md#L31)); scans consumer Helm values/charts & CRD usage against supported surface before test runs. |
| **Coding agent skill (`kakt emu install-skill`)** | **Standard Pattern** — `aws-emulator` `aws agent-toolkit add-skill --skill-name aws-emulator` ([README.md#L15-L18](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/README.md#L15-L18)); installs canonical `SKILL.md` for coding agents. |
| **Bundle-coupled codegen (`make generate-emulator`)** | **Standard Pattern** — `aws-emulator` `vendor/build-support` + `501 NotImplemented` + `issues/things-that-do-not-work/` ([README.md#L33](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/README.md#L33)); `alchemy` `distilled` RFC 6902 patching (`AGENTS.md`). |
| **Differential Fidelity Suite & Published Fidelity Report** | **Standard Pattern** — `aws-emulator` fidelity tests & release scores ([README.md#L31](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/reference-projects/feature-references/observable-agentic-infra/aws-emulator/README.md#L31)); `kamarkat` `test/e2e/credit-authority/` + `scripts/validate/preflight/` & `cluster/` validators run side-by-side against real cluster and `kakt emu` on version-bump PRs. |

---

## 5. Kamarkat Layering: Machineries First, Selectable Capabilities Second

Following [components.yaml](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/manifests/architecture/components.yaml#L210-L476) (`ADR-066`) and [component-catalog.yaml](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/manifests/architecture/component-catalog.yaml), the emulator builds **consumer-facing machineries first**:

| Kamarkat Classification (Source: `components.yaml` / `component-catalog.yaml`) | Components | Emulator Treatment & Phase |
|---|---|---|
| **Consumer-Facing Machinery + `workload-infrastructure`** *(Always required by apps)* | `admission-policy` (PSA `restricted`, Kyverno CEL), `ephemeral-job-operator` (`EphemeralJob`, `PreviewAccess`), `identity` (OIDC/JWKS, `TokenReview`, OpenFGA), `gateway` (`AgentGateway`, `/v1/webhooks/*`, `preview-access`), `secret-delivery` (OpenBao/ESO, `agent-vault`, S3/`workspace-sync`), `database` (`TenantDatabase`), `cache` (Redis) | **Build First (Phases 1–2)**: Every selectable capability depends on `identity`, `gateway`, `database`, and `secret-delivery`, and all current `local:stack-k8s` drift bugs live here. |
| **Selectable Capabilities** *(Opt-in via `kamarkat-emu.yaml` / Helm values)* | `credits` (Formance), `billing` (Lago), `observability` (OTLP + `boxmcp`), `platformMcp`, `metering`, `support` | **Phase 3 (Opt-in)**: Activated only when enabled by the consumer manifest, plugging into the Phase 1–2 gateway/identity boundary. |
| **Cloud-Bootstrap Machinery** *(Internal cluster infra)* | `cluster-lifecycle` (CAPI/CAPH), `capacity-lifecycle` (Cluster Autoscaler), `gitops-engine` (Argo CD), `dns` (ExternalDNS), `Tailscale`, `Hetzner CCM/CSI` | **Not Emulated**: Consumer apps never call these directly; only consumer-visible fault `Event`s (e.g., `TriggeredScaleUp` / `NotTriggerScaleUp`) are surfaced via `/__emu/faults`. |

---

## 6. Consumer Integration (Waypoint) & Implementation Phases

- **Waypoint (`pnpm test:emu` / `pnpm dev:emu`)**: Replaces [setup-kind.sh](file:///Users/arun_subramanian/Projects/soloz-io/ide/waypoint/packages/deploy/kind/setup-kind.sh), `ctr` digest hacks, `trycloudflare.com`, and `WAYPOINT_ENV=local` auth bypasses with a `kamarkat-emu.yaml` config and `kakt emu ensure` / `kakt emu run`.

| Phase | Scope | Verification Gate |
|---|---|---|
| **Phase 1: Core Runtime Machinery** | `kakt emu {run,up,ensure,down}`, `instance.json` discovery, `canonicalHash`, `envtest` (`kube-apiserver`+`etcd`), real `EphemeralJobReconciler` & `PreviewAccess` webhook, PSA/CEL `admission-policy`, **Custom #1** Process Runner, **Custom #2** Userspace Cilium Proxy, **Custom #4** `/__emu/{reset,faults,census}` | Parallel agents run `kakt emu run -- pnpm test` and `kakt emu ensure` simultaneously with zero port/state collisions and zero Docker; PSA/digest/port-3000 violations fail identically to prod |
| **Phase 2: Platform Boundary Machinery** | `identity` (OIDC/JWKS + embedded `openfga`), `gateway` (`mkcert` local TLS + real `preview-access` `platform` mode + **Custom #3** `AgentGateway` proxy), `secret-delivery` (`openbao`/ESO/**Custom #3** `agent-vault`/S3), `database`/`cache` (`TenantDatabase` roles + Redis), `check-project`, `SKILL.md` | Waypoint `sdk` + `bff` + `frontend` pass **without `WAYPOINT_ENV=local` auth bypasses** (`zero-ops-auth`, `TokenReview`, `PreviewAccess` handoff/cookies, OpenFGA) |
| **Phase 3: Selectable Capabilities & Differential Fidelity CI** | **Custom #3** `credits` (Formance) & `billing` (Lago) engines, `observability` (OTLP + **Custom #4** `emu_*` MCP tools & `snapshot`/`restore`), `make generate-emulator` OpenAPI/CRD codegen, Differential Fidelity Suite & per-bundle Fidelity Report | Kamarkat `test/e2e/credit-authority/*` passes against `kakt emu`; nightly CI verifies real-cluster vs. `kakt emu` parity on every bundle & component bump |
