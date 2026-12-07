# Brief: Cluster Parity Mode (`kakt local`) — design for implementation

> **SUPERSEDED (2026-12-07)** by `.agents/spec/waypoint-delivery/brief.md`, the only active brief. Kept as the record of the original parity design.

**From:** Platform TL · **Status:** design approved, ready to implement · **Implementer:** another agent
**Repos:** `kamarkat` (all of Phase 1), `waypoint` (Phase 2 only)

This is a design. It says *what* to build, *where it plugs in*, and *what already exists*. Implementation details are yours, within the constraints in §9. Before you change anything, read each reference in §3 and §4: most kind problems are already solved, and re-solving them is the main way this goes wrong.

---

## 1. Goal

One command brings up a **local Kamarkat box on kind** that runs the **same published bundle, controllers, policies and secret flow as a cloud box**. Only infrastructure that can't exist on a laptop is substituted, and every substitute is declared and reported as "not verified", never as passed.

It replaces Waypoint's `packages/deploy/stack/local-stack-k8s.ts` + `packages/deploy/kind/setup-kind.sh` stack and its `WAYPOINT_ENV=local` bypasses (Phase 2).

## 2. Decisions already approved (do not reopen)

| # | Decision |
|---|---|
| D1 | **kind with Cilium**, not k3d. Upstream kubeadm Kubernetes matches the Cluster API clusters; Cilium is the platform CNI and its policies must be enforced locally. |
| D2 | **A file-backed escrow**, behind the existing escrow interface, **in local mode only**. |
| D3 | **A local Git server (Gitea)** holds the box repository, instead of a GitHub repository per run. |
| D4 | **Phase 1 is one kind cluster in both roles**, management and managed. |
| D5 | **Phase 3 uses Cluster API's Docker provider (CAPD)** for real managed clusters. |
| D6 | **No reimplemented security boundary.** Network policy, identity, admission and secret delivery run as the real components. (This is what separates this design from the rejected `kakt emu`, `.agents/spec/emu/design.md`.) |

## 3. Already solved in this workspace — reuse, don't re-solve

### 3a. Waypoint `packages/deploy/kind/setup-kind.sh` (1,577 lines)

Port these behaviours into the Go kind module (§5, WP1). Each one fixed a real failure, which the script's comments describe.

| Concern | Where | What it solved |
|---|---|---|
| Single-run lock | lines 64–75 | Concurrent setups colliding on one cluster. Parity mode needs a **per-instance** lock instead (§5 WP7). |
| Reusing an existing cluster safely | lines 151–228 | Regenerates the kubeconfig after Docker port changes, restarts a stopped control-plane container, retries the API (12×5s), and recreates only on `RESET_DB`/`RECREATE_CLUSTER`. Detects an existing kindnet cluster when Cilium was asked for: `disableDefaultCNI` can't be toggled in place. |
| Pinned node image by digest | line 40 (`kindest/node:v1.37.0@sha256:…`) | Reproducible Kubernetes version. Parity mode pins the **same minor as the bundle's Cluster API clusters**. |
| Kubernetes version floor | lines 280–305 | An existing cluster keeps its old node image; fail early, naming the remedy, with no silent recreate. |
| Persistent volumes survive Docker restarts | lines 232–248 (`extraMounts` hostPath → `/var/local-path-provisioner`) | Anonymous Docker volumes are wiped on every Docker Desktop restart, silently losing database data. |
| Cilium on kind | lines 252–254 (`disableDefaultCNI`), 310–336 (Helm install pinned `CILIUM_VERSION=1.20.4`, `ipam.mode=kubernetes`, rollout waits, `cilium status`) | Works today. Parity mode must use **the platform's Cilium configuration** (§5 WP3), not these minimal flags. |
| Conntrack timeouts | lines 337–357 (`nf_conntrack_tcp_timeout_established=86400`) | Docker/kind defaults of 30–120s killed idle SSE and pooled connections, causing ECONNRESET cascades. |
| NodePort range = port mappings | lines 255–270 (`extraPortMappings`), 358–388 (apiserver `--service-node-port-range` patch) | Host access to NodePorts. |
| Local images by digest | lines 739–900 (`compute_source_hash`, `load_image_into_kind`, `digest_name_for`, `tag_image_by_digest_in_kind`) | `kind load` registers only the tag, while admission requires `name@sha256:…`; the digest form was re-tagged with `ctr`. **Parity mode replaces this with a kind-attached registry (§4, §5 WP6),** but keep the content-hash skip idea for fast rebuilds. |
| Pod Security Admission on local namespaces | lines 1478–1526 | A bare namespace is effectively `privileged`. A privileged FUSE sidecar ran locally for 19 days while production refused it. In parity mode the **real tenant chart's namespaces** carry `enforce: restricted`, so this comes for free. Verify it. |
| Build proxy for slow IPv4 on Docker Desktop | `kind/build-proxy.py`, `setup-kind.sh` comment above line 120 | Slow image builds. Keep it as an option for the image build step. |

### 3b. Waypoint `packages/deploy/stack/local-stack-k8s.ts` (430 lines)

| Concern | Where | Note |
|---|---|---|
| Orchestration order and cleanup | `main()` line 135, `cleanup()` 56, `shutdown()` 412 | The order of service deploys, and clean shutdown on signals. |
| Cloudflared tunnel for job callbacks | lines 260–280 (`deployCloudflaredTunnel`) | A workaround for public callbacks. In parity mode, callbacks use in-cluster addresses through the real gateway; **remove the tunnel in Phase 2** unless an external system must call in. |
| Port-forward health checks | line 291, line 209 | Replace with real gateway hostnames (§5 WP6). |

### 3c. Kamarkat `scripts/local/` (the existing local kind profile)

Read `scripts/local/README.md` and `kind-profile.sh`.
- `kind/runtime`: the ADR-107 `sandboxed` RuntimeClass (gVisor) and its per-node installer. **Reuse.**
- `kind/preview-access`: preview-access in **local development mode** (ADR-108), guarded by every node's `providerID` starting with `kind://`. **Reuse it as a declared substitution.** Its README lists what local mode doesn't verify.
- `kind/operator`: the job operator with `--network-policy=none`. **Don't reuse in parity mode.** Cilium is on, so run the real `config/default` with network policies.

### 3d. Kamarkat's own Day-0 (the part that gives parity; reuse unchanged)

- `internal/kakt-cli/bootstrap/`: `kakt bootstrap` already creates a kind cluster (the bootstrap cluster), checkpoints phases, installs the seed and boundaries, OpenBao and the rest. Parity mode adds a **provider**; it doesn't fork the orchestrator.
- **`Provider` interface** (`internal/kakt-cli/bootstrap/provider.go`): `Name, Capabilities, PreflightValidators, KindConfigPath, ProvisionDayZero, CAPIProviders, OnCAPIInit, ProvisionManagementCluster, PivotMove, PivotReady, ClusterClassPaths, OnPlatformPreReqs, Finalize, EnsureTopologyRecorded, OperatorWebhookPatterns`. The reference implementation is `provider_cloud.go` (~760 lines).
- **`EscrowClient` interface** (`internal/platform/escrow/escrow.go`): `BackupArtifact, RestoreArtifact, BackupProjectArtifact, RestoreProjectArtifact`, constructed by `NewEscrowClient` (line 378) and `NewEscrowClientForToken` (line 449).
- **Provider profiles:** `manifests/providers/hetzner`, `manifests/providers/hybrid`, including the platform Cilium configuration (`manifests/providers/hetzner/k8s/cilium-config-base.yaml`, `manifests/providers/hybrid/cilium-values.yaml`).
- **`box init` repository creation** is GitHub-specific: `internal/kakt-cli/tenant/render_box.go` (`api.github.com`, around lines 1025 and 1303).

## 4. kubefirst references (vendored: `reference-projects/civo/kubefirst`, `reference-projects/civo/kubefirst-api`)

Use these as **patterns**, not code to import. kubefirst is k3d with flannel and real GitHub/GitLab; we are kind with Cilium and Gitea.

| Pattern | Source | How to apply here |
|---|---|---|
| Local cluster shape: agents, eviction thresholds for laptop disks, persistent storage volume, port 443 published | `kubefirst-api/internal/k3d/create.go` L22–46 (`ClusterCreate`), L70–82 (`ClusterCreateConsoleAPI`) | Same choices in the kind config: `extraPortMappings` for 80/443, kubelet `eviction-hard` via `kubeadmConfigPatches`, hostPath storage (already in §3a). |
| A registry attached to the cluster | same file, `--registry-create k3d-<cluster>-registry` | kind's documented "local registry" recipe: a registry container on the kind network, plus containerd `config_path` / `hosts.toml` on each node, plus the `local-registry-hosting` ConfigMap. Replaces §3a's `ctr` digest workaround. |
| Local wildcard TLS from mkcert | `kubefirst/cmd/k3d/mkcert.go` (`mkCert`), `kubefirst-api/internal/k3d/ssl.go` (`GenerateTLSSecrets` L23, `GenerateSingleTLSSecret` L103) | A local CA and wildcard certificate for the box domain, given to cert-manager as a CA `ClusterIssuer` (the local substitute for ACME). |
| A public wildcard domain resolving to localhost | `kubefirst-api/internal/k3d/config.go` L21 (`DomainName = "kubefirst.dev"`) | Use `*.localtest.me` (resolves to 127.0.0.1) as the local box domain, so hostnames work without editing `/etc/hosts`. |
| In-cluster object storage | `kubefirst/cmd/k3d/create.go` (MinIO client, ~L49–50, ~L964) and `kubefirst-api/internal/k3d/destroy.go` (`ResolveMinioLocal` L39) | MinIO in the cluster as the S3 endpoint for CloudNativePG backups and Loki. Buckets are created by the platform's existing bucket code, pointed at MinIO. |
| Secret-store bootstrap and root credentials | `kubefirst/cmd/k3d/vault.go` (`unsealVault` L36), `root-credentials.go` | **Not needed.** Kamarkat's Day-0 already sets up OpenBao (ADR-117). Reference only for the operator-facing "show local admin credentials" command. |
| GitOps bootstrap from a repository | `kubefirst/cmd/k3d/create.go` L800–868 (Argo CD token, restarting the applicationset controller) | **Not needed.** Kamarkat's seed and boundaries do this. Note the restart workaround in case the ApplicationSet controller misses a repository created after it started. |
| Template detokenizing into the GitOps repository | `kubefirst-api/internal/k3d/detokenize.go`, `adjustContent.go` (`AdjustGitopsRepo` L23) | **Not needed.** `kakt box init` already renders the box repository. |
| Resumable, checkpointed steps | `kubefirst/cmd/k3d/create.go` (viper `kubefirst-checks.*` flags, for example L482, L510), `kubefirst/internal/step/stepper.go` (`NewProgressStep` L43, `FailCurrentStep` L52, `CompleteCurrentStep` L56) | **Already in Kamarkat** (bootstrap phase checkpoints). Reuse the stepper's progress output style for `kakt local up`. |
| Background start and stop | `kubefirst/internal/launch/cmd.go` (`Up` L36, `Down` L463) | Model for `kakt local up` / `down` lifecycle and clean teardown. |
| Tool download and caching | `kubefirst-api/internal/k3d/download.go` (`DownloadTools` L17), `kubefirst-api/internal/downloadManager` | **Already in Kamarkat** (`internal/kakt-cli/binaries`). Add `kind`, `cilium` and `mkcert` there if missing. |
| Destroy | `kubefirst/cmd/k3d/destroy.go` (`destroyK3d` L29), `kubefirst-api/internal/k3d/destroy.go` (`DeleteK3dCluster` L21) | Model for `kakt local down`: delete the cluster, the registry, Gitea and the instance state, and nothing else. |

## 5. Phase 1 — work packages (the bulk of the work)

Sizes are estimates, given to scope effort, not targets.

**WP1 — kind cluster module** (Go, `internal/kakt-cli/local/` or similar; ~400–600 lines)
- Generates the kind config: node image pinned by digest to the bundle's Kubernetes minor, `disableDefaultCNI: true`, `kubeProxyMode: none` if the platform's Cilium replaces kube-proxy (check the platform's Cilium config), `extraMounts`, `extraPortMappings` (80/443 and the NodePort range), kubelet eviction patches, and the containerd registry `config_path`.
- Ports every §3a behaviour that applies: safe reuse and recreate, the version floor, conntrack, NodePort range, host-path persistence.
- **Acceptance:** creating a cluster is idempotent, a re-run reuses the cluster, a CNI mismatch is refused with the remedy, and data survives a Docker restart.

**WP2 — `local` bootstrap provider** (Go, `internal/kakt-cli/bootstrap/provider_local.go`; ~500–700 lines)
- Implements the `Provider` interface (§3d). The management cluster **is** the kind cluster: no Cluster API provisioning and no pivot. `ProvisionManagementCluster`, `PivotMove` and `PivotReady` become no-ops, or local equivalents that record state the way the cloud path does.
- Selected by the box declaration (`provider: local`), never by an environment variable.
- **Guard:** the local provider refuses to run unless every node's `providerID` starts with `kind://`, the same rule preview-access local mode uses.
- **Acceptance:** `kakt bootstrap` on a `provider: local` box reaches `finalize`, with every boundary converged, using the published bundle.

**WP3 — the `manifests/providers/local` profile** (YAML; ~400–600 lines)
- Cilium from the **platform's own** configuration (`manifests/providers/hetzner/k8s/cilium-config-base.yaml`), adapted only where kind requires it, with Gateway API and network-policy enforcement on.
- local-path as the default StorageClass, including the `home` placement alias (`setup-kind.sh` §3a).
- No Hetzner CCM, CSI or cluster autoscaler. A hostPort or `extraPortMappings` route stands in for the Cluster API load balancer, consistent with the gateway's host-network mode.
- The gVisor runtime class from `scripts/local/kind/runtime`.
- **Acceptance:** `cilium status` is OK, a `CiliumNetworkPolicy` is enforced (a denied probe is denied), and the gateway answers on `https://*.localtest.me`.

**WP4 — file-backed escrow** (Go, beside `internal/platform/escrow/`; ~150–250 lines)
- Implements `EscrowClient` on a directory under the instance's state: 0700 directories, 0600 files, never inside a Git working tree.
- Selected only when the box declares the local escrow, and **refused unless the target cluster is kind** (the WP2 guard). It's never selectable on a cloud box.
- `kakt escrow verify`, `kakt kubeconfig` and `kakt pki sign-intermediate` work against it unchanged, through `hubaccess`. The custody project is a second directory with the same permissions.
- **Acceptance:** the full ADR-117 trust bootstrap (seal key, recovery key, custody root, signing) completes locally.

**WP5 — Gitea as the box repository host** (Go plus manifests; ~300–500 lines)
- Gitea runs locally: a container on the kind network, or in-cluster in its own namespace, but **outside** the platform's namespaces.
- `box init` gets a repository-host abstraction, with **GitHub (the existing code path) and Gitea**. Gitea gets repository creation, push, and the repository secrets the bootstrap workflow reads.
- **CI substitution:** there are no GitHub Actions locally. `kakt local up` runs the bootstrap that the "Bootstrap cluster" workflow runs, with the same inputs. Declare this as a substitution.
- **Acceptance:** `kakt box init` followed by `kakt tenant add-management` against Gitea produces the same repository content as against GitHub. Diff a rendered repository.

**WP6 — local substitutes: registry, MinIO, mkcert, DNS** (manifests plus Go glue; ~200–300 lines of YAML)
- **Registry:** kind's local-registry recipe (§4). `kakt local` documents `docker push localhost:<port>/<image>`. Pins and admission use the real `@sha256:` digests.
- **MinIO:** the S3 endpoint and credentials go into the escrow as `backup-store-credential`, so the platform's bucket code and CloudNativePG backups run unchanged.
- **mkcert CA:** feeds a cert-manager CA `ClusterIssuer` standing in for ACME. Public-TLS boundaries use it, and the ACME path is reported as not verified.
- **Domain:** `localtest.me`. external-dns is disabled, and that's reported as not verified.

**WP7 — the `kakt local` command group** (Go; ~500–800 lines)
- `kakt local up [--name N] [--profile minimal|full]`, `down [--name N|--all]`, `status`, `reset`, and `run --name N -- <cmd>`, which exports `KUBECONFIG` and endpoints, runs the command, and returns its exit status.
- **Instance isolation:** each instance has its own kind cluster name, registry port, Gitea instance, escrow directory and state directory under `~/.kamarkat/local/<name>/`. A per-instance lock replaces §3a's global one.
- **Warm reuse:** the instance records a hash of its configuration (bundle version, profile, enabled capabilities). `up` reuses the cluster when the hash matches and refuses with the remedy when it doesn't. Model: alchemy's `canonicalHash`, which the emu design cites.
- **Profiles:** `minimal` leaves out the observability stack, to fit about 6 GB of RAM; `full` includes everything.

**WP8 — substitution report** (Go, in `kakt verify`; ~100–200 lines)
- On a `provider: local` box, `kakt verify` lists each substitution with **"not verified locally"**: cloud provisioning and load balancer, object-storage region and capacity, ACME and external-dns, Infisical escrow permissions, GitHub Actions, and ghcr authentication. It never reports any of them as passed.

**WP9 — tests**
- Unit tests for WP1 config generation, the WP2 provider guard, WP4 escrow (permissions, refusal off kind), the WP5 repository host (Gitea client against a fake), and WP7 instance-state and hash logic.
- One end-to-end script, `scripts/dev/local-parity-e2e.sh`, running `kakt local up` → `kakt verify` → `kakt local down`. The RE runs it; it isn't run in CI.

**Phase 1 exit gate:**
1. `kakt local up` then `kakt verify` pass on the **published bundle**, with the substitution report present.
2. Two instances run side by side without colliding.
3. `kakt local down` leaves no Docker containers, networks or state behind.

## 6. Phase 2 — Waypoint on the local box (outline; brief separately)

- Waypoint's stack becomes an app declared on the local box: `kakt tenant add-app`, its images pushed to the local registry, and `kakt local run -- pnpm test`.
- The sandbox trust-boundary suite runs there, including **test 3 (port 3000 denied) under Cilium**, along with the OpenFGA capability tests and registry access against a private local registry.
- **Deleted from Waypoint:** `local-stack-k8s.ts`, `setup-kind.sh`, the `ctr` digest workaround, the cloudflared tunnel, and the `WAYPOINT_ENV=local` authentication bypasses.
- **Gate:** Waypoint's suites pass with no bypass.

## 7. Phase 3 — real managed clusters through CAPD (outline; brief separately)

- Install CAPD in the local management cluster. Add a Docker `ClusterClass` and a `SpokePool` composition for the Docker provider, registered beside hetzner and hybrid.
- **Gate:** a managed cluster is provisioned through Cluster API, the cross-cluster secret and certificate path works, and `kakt teardown box` runs against local resources.

## 8. What parity mode can never prove

Hetzner provisioning, real load balancers, object-storage region and capacity, ACME and public DNS, Infisical Cloud escrow permissions, GitHub Actions, and ghcr authentication. These stay "not verified" until a cloud box exists, and WP8 says so.

## 9. Constraints

- **Commits:** commit directly to `main` in each repo, and never push. The Release Engineer (RE) pushes.
- **Checks:** run only fast, targeted checks: single packages, single test files, one render. No repo-wide preflights.
- **Scope:**
  - Core logic only. Wording and comment polish goes in the report as a list for the RE.
  - No new release gates, no new controllers beyond what's listed here, and no reimplemented security component (D6).
  - Don't touch the cloud path's behaviour: `provider_cloud.go`, the Hetzner profile and the GitHub host stay as they are, apart from extracting the repository-host interface.
- **Safety:** the local escrow and the local provider must each refuse to run against anything but kind (WP2 guard). No local credential is ever written into a Git working tree.
- **Uncommitted changes:** owners may have uncommitted edits in files you touch. Keep them, and confirm with the owner before committing those files.

## 10. Deliverables

1. Commits for WP1–WP9 in `kamarkat`.
2. A report:
   - per work package, what was built and its tests;
   - the Phase 1 exit-gate results, run locally;
   - every reference from §3 and §4 you reused, adapted or rejected, and why;
   - anything not verified.
3. An RE handoff: push, release, then `scripts/dev/local-parity-e2e.sh` with expected output and stop conditions.

---

## 11. Clarifications (2026-12-03) — these override earlier sections where they differ

**C1. Provider registration and packaging**
- Add `local` to `supportedProviders` **and** `developmentOnlyProviders` in `internal/kakt-cli/tenant/render_box.go`. It's never offered as a production provider.
- `operators/hub-operator/config/manager/provider-registry.yaml` stays **untouched in Phase 1**. There are no managed clusters until Phase 3, when CAPD adds `docker`.
- **Package `manifests/providers/local` as `infrastructure-provider-local`** in `platform-bundle`. That's parity: the local box runs the published bundle. The existing gates (`inline-charts.sh`, `publish.sh`, `support-matrix.sh`, `inventory.py`, `bundle-completeness.py`) apply to it automatically. They aren't new gates, and the profile must pass them.
- The profile contains **only platform content** (Cilium configuration, StorageClass, runtime class). Its images are already catalogued, since Cilium is the same as Hetzner's.
- **The laptop harness stays out of the bundle and the catalog.** Gitea, the S3 substitute, the registry container and the kind, cilium-cli and mkcert tools are installed by `kakt local`, pinned by exact version or digest in `kakt` itself.

**C2. Object-storage substitute: not MinIO.** MinIO is AGPL-3.0, and its community container images are no longer published. Use **SeaweedFS** (Apache-2.0, S3 API) instead, installed by `kakt local` in its own namespace. kubefirst's MinIO (§4) remains the pattern to follow, not the product to use.

**C3. Images in Phase 1**
- Every platform and service image comes from the **CI-built ghcr digests the published bundle pins**.
- **`kakt local` has no image-build logic in Phase 1.** Drop `build-proxy.py` and the `compute_source_hash` idea from Phase 1 scope (§3a); they belong to Phase 2, for application images.
- The local registry is created and wired in Phase 1 (WP6), but nothing is pushed to it until Phase 2.

**C4. `scripts/dev/local-parity-e2e.sh` failure semantics**
- Any failure in `up` or `verify` exits **non-zero**. No `|| true`, no continuing past a failed step, and teardown never masks the exit status.
- **On failure:** write diagnostics to `~/.kamarkat/local/<name>/diagnostics/<timestamp>/`:
  - the `kakt verify` output;
  - the bootstrap state file;
  - `kubectl get pods,events -A` for non-Ready objects;
  - `cilium status`;
  - the logs of failing pods.

  Print that path, **leave the cluster up for inspection**, and print the exact `kakt local down --name <name>` command.
- `--cleanup-on-failure` opts into teardown for unattended runs.
- **On success:** tear down, and exit 0 only if `down` left nothing behind.

**C5. Documentation**
- Add `kakt local` (`up`, `down`, `status`, `reset`, `run`, and their flags) to the canonical CLI reference in `kamarkat-docs/cli/`, as a new page or a section, following `kamarkat-docs/.agents/skills/editorial-guidelines`.
- State on that page that local mode is for development and isn't a supported production provider, and list the substitutions (§8).
- Any README in `kamarkat` links to that page and doesn't repeat the flags.
- Commit locally in `kamarkat-docs`; the RE pushes it with the Phase 1 release.

**C6. kube-proxy and Cilium's API address**
- **kube-proxy:** set `kubeProxyMode: none` in the kind config. Both platform profiles set `kube-proxy-replacement: 'true'`, and `046-hybrid-provider.sh` asserts it.
- **API address:** `k8s-service-host` and `k8s-service-port` are **not** pinned in the profile. On the cloud path the provisioner injects them (`internal/kakt-cli/cluster/provisioner.go` ~L884–890, which refuses a profile that pins them). The local provider supplies them the same way: the kind control-plane container's name (`<cluster>-control-plane`) and port 6443, injected at bootstrap through that existing code path.

**C7. `Provider` methods in Phase 1**
- `ClusterClassPaths()` returns empty; CAPD arrives in Phase 3.
- `EnsureTopologyRecorded(gitopsDir)` writes `registry/clusters/<name>/generated/hub-cluster.yaml` **in the same schema the cloud provider writes**: provider `local`, 1 control plane, 0 workers, with values read from the kind cluster. The ADR-045 commit step and the `<cluster>-generated` Application then behave exactly as on the cloud path.

**C8. GitOps repository lifecycle**
- By default, `kakt local up` creates everything inside `~/.kamarkat/local/<name>/`:
  1. starts Gitea;
  2. runs `kakt box init` (provider `local`, domain `localtest.me`, the local escrow, Gitea as the host);
  3. runs `kakt tenant add-management`;
  4. bootstraps.
- With `--gitops-dir <path>`, it reuses an existing local-provider repository and refuses one whose provider isn't `local`.

**C9. Uncommitted work by others**
- `internal/emulator/*` (18 files, plus `operators/ephemeral-job-operator/crds.go` and its `pkg/embedded`) is someone else's **staged, uncommitted** work. Don't touch it, and don't stage or commit it.
- Commit only your own paths, with path-limited commits: `git commit -- <paths>`. A plain `git commit` takes everything staged, and that already happened once, to this brief's commit, which has since been corrected.
