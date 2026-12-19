# ADR-124: Local Emulator Linux VM Runtime on Lima with a k3s Cluster Substrate

**Date:** 2026-12-14
**Status:** Accepted
**Amends:** ADR-119 (Local Platform Emulator in Agent Sandbox Mode)
**Relates to:** ADR-052 (Sandbox Compute and S3 Workspaces), ADR-106 (Sandbox Containment Baseline), ADR-107 (Sandbox Isolation Runtime), ADR-120 (Database Declarations), ADR-122 (Local Provider), Waypoint ADR-081 (Desktop Client and Local VM Runtime)

## Context

- **`kakt emu` today (ADR-119):** a Dockerless host process built on `envtest` (`kube-apiserver` + `etcd`). Around it run Go reconcilers, OIDC, AgentGateway, OpenFGA, supervised PostgreSQL (ADR-120), S3 (`versitygw`), a local OCI registry, and a GitHub stand-in.
- **Workloads are emulated, not run:**
  - `PodRunner` turns Jobs into host processes.
  - `NetworkPolicyGuard` approximates `CiliumNetworkPolicy` egress (ADR-106).
  - `ateapiBridge` emulates Agent Substrate's `ateapi` and runs kagent Actors as host processes, isolated by `actor_shim` dynamic-linker interposition (`DYLD_INSERT_LIBRARIES` / `LD_PRELOAD`).
  - macOS has no Linux namespaces and System Integrity Protection limits interposition.
- **No Windows substrate:** `kakt emu` binaries ship for Linux and selectively macOS only.
- **Cluster Parity Mode (`kakt local`, ADR-122)** needs a container daemon and Kind/CAPI. It is sized for platform parity work, not end-user desktops.
- **End users need one reproducible Linux guest without Docker** on macOS, Windows, and Linux. Waypoint's desktop client (Waypoint ADR-081) and Antigravity SSH sessions both attach to it.
- **Upstream projects already cover the needed mechanisms:**
  - Lima (CNCF) manages Linux VMs on `Virtualization.framework`, WSL2, and QEMU/KVM, including images, disks, SSH, and port forwarding.
  - k3s is a CNCF-certified single-binary Kubernetes.
  - Agent Substrate (`agent-substrate/substrate`) runs kagent Actors on standard Kubernetes in gVisor worker pods and ships a local-cluster install overlay.

## Decision

Kamarkat adds a managed Linux VM (`kakt vm`) built on a pinned Lima release. Inside it, `kakt emu` runs with a real k3s cluster substrate in place of the emulated workload layer. Every deviation is a typed refusal; there are no fallbacks.

### 1. `kakt vm` drives a pinned Lima release

- **Pinned Lima, no own VM code:** `kakt` ships a pinned Lima release (`limactl`, guest agent, driver binaries) and owns no virtualization, image download, disk, SSH-key, or port-forwarding code. On macOS `limactl` is signed with the `com.apple.security.virtualization` entitlement.
- **One driver per host OS, never auto-selected:**
  - macOS: `vz`;
  - Windows: `wsl2`;
  - Linux: `qemu` with KVM.

  Lima's `hcs` driver is not used because it requires Hyper-V administrator rights.
- **Isolated Lima home:** `LIMA_HOME` is dedicated to `kakt`, so user-level Lima overlays cannot alter Kamarkat instances.
- **Lima's lenient behaviour is closed off:**
  - Lima warns and continues on driver-unsupported fields, non-strict YAML, global config overlays, and port-forward bind failures. `kakt vm` turns each into a refusal.
  - The instance config is rendered only from fields the pinned driver supports.
  - Any Lima warning aborts the operation.
  - Global overlay files are refused.
  - Every image carries a digest.
  - After start, a forwarded-port identity probe confirms the host port reaches this instance.
- **Base OS:** upstream Ubuntu LTS images (cloud image or WSL rootfs) pinned by digest. Kamarkat builds no kernel, initramfs, or rootfs.
- **Platform payload:** a digest-pinned, airgapped tarball with zero consumer code. It holds `kakt`, PostgreSQL, `versitygw`, k3s and its airgap images, Cilium (used only with `ephemeralJobs: true`), the gVisor release, and Agent Substrate and kagent at pinned commits. It is copied in with `limactl copy`. Nothing is fetched from inside the guest.
- **Persistent data:** a Lima additional disk mounted at `/var/lib/kamarkat` holds PostgreSQL, S3, OCI, GitHub, k3s, PKI, and Antigravity home state. It survives restarts and base-image changes.
- **Lifecycle:** `doctor`, `ensure` (idempotent; refuses drift between the rendered config and the stored instance), `urls`, `down`, `purge`. Host trust stores are never touched.

### 2. k3s cluster substrate inside the VM

- **Substrate mode is declared:** `kakt emu` runs with `substrate: k3s` inside the VM and keeps `envtest` in host mode (ADR-119). The mode is a declared config value, never detected.
- **Real components replace the emulated ones:**

| Concern | VM mode | Not started in VM mode |
|---|---|---|
| API server | k3s (embedded datastore under `/var/lib/kamarkat`) | `envtest` |
| Pods and Jobs | kubelet + containerd | `PodRunner` |
| Services and standard NetworkPolicy | k3s kube-proxy, flannel, and built-in NetworkPolicy controller | `NetworkPolicyGuard`, Service forwarding |
| `EphemeralJob`, `CiliumNetworkPolicy`, `Sandboxed` isolation | Only with `ephemeralJobs: true` (below): Cilium (kube-proxy replacement, ADR-107 §3 socket-LB setting) and RuntimeClass `sandboxed` → `runsc` | `NetworkPolicyGuard` |
| kagent Actors and Actor credential injection (ADR-052 §19.6.1) | Agent Substrate (`ate-api-server`, `ate-controller`, `atelet`, `ateworker-gvisor` WorkerPool, `atenet-router`, `atenet-egress`) and the kagent controller | `ateapiBridge` Actor processes, `actor_shim` |

- **`EphemeralJob` workloads are a declared capability.** The guest config declares `ephemeralJobs` (required, no default).
  - **`true`:** the guest adds Cilium, replacing flannel, kube-proxy, and the built-in policy controller, plus the `sandboxed` RuntimeClass, so `EphemeralJob` egress (ADR-106) and isolation (ADR-107) behave as in production.
  - **`false`:** neither is installed, and `kakt emu` refuses any `EphemeralJob` create with `EphemeralJobsNotDeclared`.
  - A consumer whose workloads all run as kagent Actors declares `false`. Actor egress is enforced by Substrate's egress gateway, and Substrate's own isolation needs only standard NetworkPolicy.
- **Unchanged in VM mode:** Kamarkat reconcilers, OIDC, AgentGateway, OpenFGA, agent-vault, preview-access, workspace-sync, OTLP, PostgreSQL, S3, OCI registry, the GitHub stand-in, and consumer `apps[]` all stay `kakt emu` responsibilities. They now point at the k3s kubeconfig.
- **Substrate's cluster prerequisites are carried over from its own local setup:**
  - feature gates `ClusterTrustBundle`, `ClusterTrustBundleProjection`, `PodCertificateRequest`;
  - `certificates.k8s.io/v1beta1`;
  - parallel image pulls.
- **How things are installed:**
  - Substrate is installed from a release-rendered Kamarkat overlay of its upstream `kind` overlay, pointed at the guest registry, `versitygw` (`s3://` assets and snapshots), the emulator's `kagent` database, and its OTLP receiver.
  - kagent (and Cilium, with `ephemeralJobs: true`) is installed through k3s's built-in Helm controller from charts carried inline.
  - Only the `gvisor` sandbox class is offered.
- **Ready means all of these pass:** `ensure` completes only when all of these pass:
  - the k3s node, Substrate, and kagent are ready;
  - a probe Actor suspends and resumes;
  - every payload image is present;
  - with `ephemeralJobs: true`, Cilium is ready and a `sandboxed` probe pod runs. Any failure is a typed refusal that names the component.
- **Request parking:** Substrate's request parking stays at its upstream default. A request that finds no free worker is parked and retried by the router.

### 3. Session sizing and VM memory budget

- **Two required values per worker, no chart or code default:**
  - memory request `150Mi` (the minimum a session holds);
  - memory limit `1Gi` (the maximum).

  CPU request is `250m` and CPU limit is `1`.
- **One session per worker:** Substrate reads a worker's capacity from its memory limit minus the worker's 64 MiB reserve. Each session books its full limit. `kakt` therefore computes the session ceiling as `limit − 64Mi` (960 MiB), and exactly one session fits each worker. A session stuck at its ceiling is killed inside its gVisor sandbox. The Actor becomes `CRASHED`, and recovery is an explicit `RevertActor` to its last completed snapshot.
- **No cap on concurrent sessions:** the worker count is computed as `floor((VM memory − platform baseline) / worker request)`. Worker limits may exceed VM memory. If real use outgrows the VM, the kubelet evicts the over-request worker. Platform components are protected by k3s `system-reserved` / `kube-reserved` and systemd `MemoryMin`.
- **VM memory is 3 GiB.** The platform baseline (guest RSS with no session) and the idle-worker footprint are measured before release and shipped as constants. If the baseline plus one worker request does not fit under the bound, the release fails; the bound is not raised at runtime.
- **Missing values are refused:** any missing session or VM value is refused (`KagentConfigIncomplete`).

### 4. SSH parity through Lima

- **Lima's SSH:** the guest's OpenSSH server uses Lima's per-instance key and pinned host key. `kakt vm ensure` adds one managed `Include` of the instance's Lima `ssh.config` to the user's `~/.ssh/config`, defining `Host lima-kakt-<name>`. An existing unmanaged entry with that name is refused, and `purge` removes the include.
- **Antigravity** attaches to that host alias and sees the same live `/var/lib/kamarkat`, `KUBECONFIG`, logs, and databases as the desktop client.
- **Desktop traffic does not use SSH tunnels.** Two guest endpoints bind fixed guest ports, and each has one Lima static port forward to host loopback. All other dynamic forwarding is disabled.
  - **AgentGateway** is the app origin, `https://localhost:<gateway port>`. kagent rejects IP-literal origins, so the origin is named `localhost`.
  - **The preview host** stays a separate origin, `https://*.<previewDomain>:<preview port>`, so previews stay off the app origin (ADR-108).

### 5. Windows (WSL2) gaps are refusals

Lima's `wsl2` driver is experimental. It does not support CPU or memory sizing, additional disks, or a custom user home.
- Requests for those fields are refused.
- `/var/lib/kamarkat` lives on the distro's own VHDX, so a base-image change on an existing Windows instance is refused.
- WSL2 memory below the VM budget is refused.
- A guest kernel missing a k3s requirement, or a Cilium requirement with `ephemeralJobs: true`, is refused.

Each gap is tracked as a platform request; there is no alternative path on Windows.

### 6. Alternatives Considered

- **Kamarkat-built VM drivers** (own `vz` helper, `wsl --import` wrapper, KVM driver, SSH and port-forward management): rejected. Lima provides all of them, is CNCF-governed, and is already embedded by Rancher Desktop, Colima, and Podman Desktop.
- **vfkit as the macOS hypervisor helper:** rejected because it covers only macOS and none of the image, disk, SSH, or port-forward lifecycle.
- **Hand-written Linux namespace / overlayfs / cgroup runner under `PodRunner`:** rejected as a reimplementation of a container runtime.
- **containerd/runc/runsc under `PodRunner` with `envtest`:** rejected. `PodRunner` would have to take on image pull, CNI, mounts, cgroups, restarts, probes, and logs, which is a reimplementation of the kubelet. `NetworkPolicyGuard` would still only approximate Cilium.
- **Emulated `ateapi` (`ateapiBridge`) inside the VM:** rejected because the real Agent Substrate runs on k3s with its own gVisor workers and egress gateway.
- **Packaging host-native binaries on each OS without a VM:** rejected. There is no Windows substrate, SIP limits interposition, and every runtime would need per-OS builds.
- **Docker Desktop with Kind (`kakt local`, ADR-122) for end users:** rejected because of the third-party daemon, its footprint, and slow cold start.

## Ownership

Per ADR-039, VM and guest state stay isolated from production hub and spoke authorities:

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Pinned Lima release and platform payload (k3s, Cilium, gVisor, Substrate, kagent, PostgreSQL, `versitygw`, `kakt`) | Kamarkat release artifacts (immutable, zero consumer code) | Kamarkat platform release pipeline | — | `kakt vm` | Day-0 (Host) |
| Lima instance, `LIMA_HOME`, data disk, SSH key and host key | Host user-data directory (`LIMA_HOME`) | `kakt vm` (`ensure`, `down`, `purge`) via `limactl` | Lima hostagent; `kakt vm` drift and identity checks | `kakt vm`, desktop bridge, Antigravity | Day-0 (Instance) |
| Host SSH include for `lima-kakt-<name>` | Host user SSH configuration (managed block) | `kakt vm` (`ensure`, `purge`) | Idempotent block sync | Antigravity SSH client | Day-0 (Instance) |
| k3s cluster, Substrate, kagent, WorkerPool (Cilium and RuntimeClass with `ephemeralJobs: true`) | Guest k3s datastore under `/var/lib/kamarkat` | `kakt vm ensure` (install), `kakt emu` (`substrate: k3s`) | k3s, Substrate, and kagent controllers (and Cilium) | Consumer workloads and kagent Actors | Day-1+ (In-Instance) |
| Guest platform state (`PGDATA`, S3, OCI, GitHub repos, PKI) | `/var/lib/kamarkat` | In-guest `kakt emu` (ADR-119) | `kakt emu` startup and snapshot/reset | Guest services and consumer workloads | Day-1+ (In-Instance) |
| Guest ephemeral PKI (`ca.crt`, `ca-bundle.crt`, leaf certs) | Guest instance PKI directory (bounded ADR-035 exception per ADR-119 §5) | Guest `kakt emu` bootstrap | Static per-instance lifetime | Guest AgentGateway, desktop TLS bridge | Day-0 (Instance) |

## Consequences

### Positive

- One Linux runtime target on macOS, Windows, and Linux with no Docker daemon.
- Workloads run on a real kubelet, real NetworkPolicy, and real Agent Substrate, with Cilium and the `sandboxed` RuntimeClass when `EphemeralJob` workloads are declared. This matches production behaviour that the host emulator only approximates, including gVisor isolation and `CiliumNetworkPolicy` egress.
- A consumer that runs only kagent Actors declares `ephemeralJobs: false` and carries no Cilium in its VM.
- `PodRunner`, `NetworkPolicyGuard`, `ateapiBridge`, and `actor_shim` are not used inside the VM.
- Desktop clients and Antigravity reach the same guest, `KUBECONFIG`, repositories, and databases.

### Negative

- `kakt emu` has two substrates to keep working: `envtest` (host mode) and k3s (VM mode).
- Kamarkat maintains a Lima pin, a per-driver supported-field allowlist, and an airgapped payload pipeline (k3s, Cilium, Substrate, kagent, gVisor).
- Windows depends on Lima's experimental `wsl2` driver and ships with refusals for sizing, data-disk separation, and base-image change. With `ephemeralJobs: true`, Cilium on the WSL2 kernel must pass the guest kernel check.
- The 3 GiB VM must hold k3s, Substrate, kagent (and Cilium with `ephemeralJobs: true`), PostgreSQL, OpenFGA, the emulator's services, consumer `apps[]`, and at least one session worker. The measured baseline decides whether a release ships.
- A session above 960 MiB ends `CRASHED`, and work since its last completed snapshot is lost.

## Impact

- **ADR-119:** adds the `kakt vm` execution substrate and the `substrate: k3s` mode. `PodRunner`, `NetworkPolicyGuard`, `ateapiBridge`, and `actor_shim` remain host-mode only.
- **ADR-106 / ADR-107:** with `ephemeralJobs: true`, VM mode enforces `EphemeralJob` egress with Cilium and isolation with the `sandboxed` RuntimeClass, as in production.
- **ADR-035 / ADR-041:** preserves ADR-119 §5's bounded ephemeral PKI exception inside the guest only; host trust stores are untouched.
- **Waypoint ADR-081:** supplies the VM, the k3s and Substrate runtime, the forwarded AgentGateway endpoint, and the SSH host alias that Waypoint's desktop client consumes.

## References

- ADR-035: Enterprise PKI and Delegation
- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-041: Controller Responsibility Matrix
- ADR-043: Control Plane Authority Model
- ADR-052: Sandbox Compute, S3 Workspaces, and Substrate Credential Injection
- ADR-106: Sandbox Containment Baseline
- ADR-107: Sandbox Isolation Runtime
- ADR-119: Local Platform Emulator in Agent Sandbox Mode
- ADR-120: A Tenant Application Declares Its Databases
- ADR-122: Local Provider Managed Clusters on CAPD
- Waypoint ADR-081: Self-Contained Waypoint Desktop Client over Tauri and the Kamarkat Linux VM
- Lima: https://lima-vm.io
- k3s: https://k3s.io
- Agent Substrate: https://github.com/agent-substrate/substrate
