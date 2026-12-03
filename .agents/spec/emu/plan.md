Analyzed components.yaml:L201-476
Analyzed support-policy.yaml:L1-57
Ran group component-catalog.yaml entries by layer

In Kamarkat (`kakt`), the distinction is formally defined in [components.yaml](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/manifests/architecture/components.yaml#L210-L476) (per ADR-066) and [component-catalog.yaml](file:///Users/arun_subramanian/Projects/soloz-io/ide/kamarkat/manifests/architecture/component-catalog.yaml):

---

### 1. What Are Machineries vs. Capabilities in `kakt`?

1. **Machineries (`kind: machinery`)**:
   - **Definition**: Platform primitives that **every box runs unconditionally**—there is no toggle because *"without it a box cannot reconcile anything"* or function.
   - **The 11 machinery items in `components.yaml`** (all `status: shipped`, `lifecycle: supported`):
     - `gitops-engine` (Argo CD), `cluster-lifecycle` (Crossplane + CAPI/CAPH), `capacity-lifecycle` (Cluster Autoscaler), `dns` (CoreDNS + ExternalDNS), `certificate-issuance` (cert-manager)
     - `admission-policy` (Kyverno + PSA), `secret-delivery` (OpenBao + ESO + escrow), `identity` (Zitadel OIDC), `gateway` (Cilium Gateway API + AgentGateway / Login gateway), `database` (CNPG / PostgreSQL per ADR-112), `cache` (Redis)
   - *(In `component-catalog.yaml`, a small third layer—`workload-infrastructure`—sits right alongside machinery: `Ephemeral job operator`, `Agent sandbox controller`, `agentgateway`, `Argo Rollouts`, and `NGINX`.)*

2. **Selectable Capabilities (`kind: selectable`)**:
   - **Definition**: Platform tools a **tenant chooses to enable or disable** via a boolean Helm values path (never a version).
   - **The 8 selectable items in `components.yaml`**:
     - `on-prem-capacity` (`onPrem.enabled`, shipped)
     - `observability` (`capabilities.observability.enabled`, shipped — VictoriaMetrics, Loki, Grafana, Alloy)
     - `support` (`capabilities.support.enabled`, shipped — `support-agent`)
     - `platformMcp` & `grafanaMcp` (`capabilities.platformMcp.enabled` / `grafanaMcp.enabled`, shipped — `kamarkat-mcp` & `mcp-grafana`)
     - `credits` (`capabilities.credits.enabled`, planned — Formance Ledger)
     - `billing` (`capabilities.billing.enabled`, planned — Lago + Gotenberg)
     - `metering` (`metering.enabled`, planned — metering-agent + Vector + S3)

---

### 2. Should We Start with Machineries First?

**Yes—start with the *consumer-facing* machineries (+ `workload-infrastructure`) first, and explicitly skip the *cloud-bootstrap* machineries.**

Here is why splitting machinery that way is the right starting point for Agent Sandbox Mode:

| Group | Examples | Emulate First? | Why |
|---|---|---|---|
| **Consumer-Facing Machinery + `workload-infrastructure`** | `admission-policy` (PSA `restricted`, Kyverno `@sha256:`), `Ephemeral job operator` (`EphemeralJob`, `PreviewAccess`), `identity` (OIDC/JWKS/`TokenReview`), `gateway` (`AgentGateway`, `/v1/webhooks/*`), `secret-delivery` (Secrets/ConfigMaps/`agent-vault`/S3), `database` + `cache` (Postgres roles + Redis) | **YES — Phase 1** | **1)** Every selectable capability (`credits`, `billing`, `observability`, `platformMcp`) depends on `identity`, `gateway`, `database`, and `secret-delivery` already working.<br>**2)** Every real bug currently masked by `local:stack-k8s` (`WAYPOINT_ENV=local` auth bypass, PSA root/FUSE failures, missing `@sha256:` checks, Cilium port-3000 exposure, `PreviewAccess` handoff/409s) lives in this layer. |
| **Selectable Capabilities** | `credits`, `billing`, `observability`, `platformMcp`, `metering` | **Phase 2 (opt-in)** | By definition they are tenant toggles; once `identity` + `gateway` + `database` exist, each enabled capability plugs cleanly behind the same gateway/token boundary. |
| **Cloud-Bootstrap Machinery** | `cluster-lifecycle` (CAPI/CAPH), `capacity-lifecycle` (Cluster Autoscaler), `gitops-engine` (Argo CD), `dns` (ExternalDNS), `Tailscale`, `Hetzner CSI/CCM` | **Do NOT emulate (except fault hooks)** | Consumer apps never call CAPI/CAPH or ExternalDNS directly during coding/testing. Only surface their **consumer-visible effects** (e.g., `TriggeredScaleUp` / `NotTriggerScaleUp` `Event`s for `EphemeralJob` capacity tests). |

### Recommended Build Order (Step 1 → Step 2 → Step 3)
1. **Phase 1 — Core Runtime Machinery**: `kakt emu` process lifecycle (`run`/`up`/`ensure`/`down`) + `envtest` (`kube-apiserver`+`etcd`) + `admission-policy` (PSA/CEL) + `ephemeral-job-operator` (`EphemeralJob` + `PreviewAccess`) + process runner + userspace Cilium guard.
2. **Phase 2 — Platform Boundary Machinery**: `identity` (OIDC/JWKS + OpenFGA) + `gateway` (`AgentGateway` + `mkcert` + `preview-access` `platform` mode) + `secret-delivery` (OpenBao/ESO/`agent-vault`/S3) + `database`/`cache`.
3. **Phase 3 — Selectable Capabilities**: `credits`, `billing`, `observability` (OTLP + `boxmcp`), and Differential Fidelity CI.