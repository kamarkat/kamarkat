---
name: local-development
description: Design, build, debug, and enhance Cluster Parity Mode (`kakt local`) without breaking cloud providers (`hetzner`, `hybrid`) or breaching security and parity assumptions. Use whenever modifying `internal/kakt-cli/local/`, `LocalProvider` (`internal/kakt-cli/bootstrap/provider_local.go`), local bundle packaging, host-to-cluster bridges, single-node kind/Cilium behaviour, or any shared orchestrator/manifest path touched for local development.
---

# Local Development (`kakt local`)

`kakt local` implements **Cluster Parity Mode**, not a lightweight mock. A local box runs the **same published bundle (or content-hashed dev bundle), controllers, admission policies, CNI policies, OpenBao PKI, CloudNativePG databases, and Argo CD boundaries** as a cloud box. Only external infrastructure that cannot exist on a laptop is substituted, and every substitution is explicit, isolated, and excluded from production claims.

> **Scope check (`local` vs `emu` vs `release`):** This skill governs **`kakt local`** (kind + Cilium Cluster Parity Mode). If you are modifying **`kakt emu`** (Agent Sandbox Mode — `internal/emulator/`, `internal/platform/`, `cmd/kakt/emu.go`), read `.agents/skills/emu-development/SKILL.md` instead. If you are cutting/promoting an official platform bundle release, read `.agents/skills/release/SKILL.md`.

Before editing code, read the architecture map (`references/architecture-and-boundaries.md`) and the failure catalogue (`references/traps.md`). Almost every subtle failure in local mode comes from "fixing" a symptom in a way that either breaks cloud parity or skips one of the packaging/embedding steps below.

---

## Core Principles (Non-Negotiable Ground Assumptions)

### 1. Real controllers over hollow APIs
Never stub a platform dependency just to pass a single check, and never weaken cloud operator error handling to tolerate missing components locally.
- The management cluster runs real **Cluster API core (`cluster-api` + `kubeadm` bootstrap + `kubeadm` control-plane)** via `LocalProvider.CAPIProviders()`, installed through the shared `capi-init` and `OnCAPIInit` path — never bare CRDs alone.
- Network policy (Cilium), Kyverno admission, External Secrets Operator, OpenBao PKI, and CNPG run as real components. Never pass `--network-policy=none` or weaken `hub-operator` (`NoMatchError` checks, etc.) to accommodate local mode.

### 2. Cloud invariance is enforced in code and tests
Cloud providers (`hetzner`, `hybrid`) must render and behave **identically** with local support present.
- Put laptop lifecycle, containers, certificates, and substitutes under `internal/kakt-cli/local/` or `LocalProvider` (`internal/kakt-cli/bootstrap/provider_local.go`).
- Any local branch unavoidable in shared code (`orchestrator.go`, `infraname.go`, `seed.go`) **must key on `provider == constants.ProviderLocal`** (or provider capability/provider list), **never on an environment variable**.
- Every local-only branch in shared code requires a **unit test proving the cloud path renders unchanged** (e.g., `TestScaleCiliumOperatorPreservesCloudRollingUpdate`, `TestHubIngressAddressProviderGating`, `TestRecordInfrastructureNameSkipsWhenNoInfraProvider` in `internal/kakt-cli/bootstrap/provider_local_test.go`).

### 3. Keep the laptop harness out of platform namespaces and the bundle
The platform bundle (`manifests/`) must stay clean of developer-laptop plumbing.
- Host containers (`kakt-local-registry-<name>`, `kakt-local-gitea-<name>`) and in-cluster developer substitutes (SeaweedFS S3, selectorless `ClusterIP` Services + `EndpointSlice` bridges `kakt-local-registry` and `kakt-local-gitea`) belong in **`platform-local-infra`**, never `platform-ops`, `platform-data`, or `kube-system`.
- `manifests/providers/local` (`infrastructure-provider-local`) contains only platform configuration (Cilium values, `StorageClass`, runtime class) that passes the normal packaging gates. Host tools (`kind`, `cilium`, `mkcert`, Gitea, registry, SeaweedFS) are managed by `kakt local`.

### 4. Do not mask image or platform defects locally
Platform and service images run from **immutable CI-published digests**.
- Never work around `amd64`-only OCI images on Apple Silicon with local `docker build`, `kind load`, `--platform=linux/amd64` hacks, or tag rewriting.
- When an OCI index (`linux/amd64` only) fails with `ImagePullBackOff` on `linux/arm64`, fix the upstream multi-arch publishing workflow (`docker-bake.hcl` / `platforms:`) and report the exact list of `amd64`-only digests rather than shipping a laptop workaround.

### 5. Own shared bugs honestly
Local testing frequently surfaces real bugs on the cloud path (for example, `openbao.issuerFor` blindly picking `keys[len-1]` when `set-signed` imports a `[intermediate, root]` two-certificate chain).
- When a fix touches shared cloud logic (`internal/kakt-cli/openbao/`, `bootstrap/`, `tenant/`), isolate it in its **own commit**, explain clearly how it changes cloud behaviour, and cover every arrival/execution order in tests.

### 6. Fail closed on non-kind clusters and keep secrets out of Git
- Every local substitute (`local` provider, local escrow, custody auto-signing, preview-access local mode) **must refuse to run** against any node whose `spec.providerID` does not start with `kind://`.
- Instance state, local TLS CAs, root custody keys, escrow archives, Gitea repos, and kubeconfigs live exclusively under `~/.kamarkat/local/<name>/` — **never** inside the Kamarkat workspace or committed to the box GitOps repository.

---

## Development Workflow

Follow this order before writing code or starting a cluster run:

1. **Classify the change.** Decide whether it belongs in:
   - **Laptop harness** (`internal/kakt-cli/local/`): container lifecycle, kind config, registry TLS, Service/EndpointSlice bridges, local custody, dev bundle push.
   - **Local provider driver** (`internal/kakt-cli/bootstrap/provider_local.go`): Cilium single-node overrides, `CAPIProviders()`, `OnCAPIInit`, topology recording.
   - **Shared orchestrator / OpenBao / packaging** (`bootstrap/orchestrator.go`, `bootstrap/infraname.go`, `openbao/`, `tenant/`): requires explicit provider gating + cloud-invariance test, or a separate shared-fix commit.
   - **Platform bundle** (`manifests/providers/local/`, `manifests/argocd/environment-manager/`): must pass `inline-charts` / `bundle-chart.sh` parity for all providers.
2. **Check provider parity and single-node physics first.**
   - Does the pod use `hostNetwork: true`, `hostPort`, `podAntiAffinity`, or a PodDisruptionBudget that deadlocks a 1-node `RollingUpdate`?
   - Does an in-cluster consumer (`argocd-repo-server`, `kubelet` containerd) talk to a host container via Service DNS (`kakt-local-registry.platform-local-infra.svc.cluster.local`) instead of host `localhost`? If so, do TLS leaf SANs, containerd `hosts.toml`, and `argocd-tls-certs-cm` all agree on that exact FQDN?
3. **Run fast targeted Go tests before touching a cluster.**
   ```bash
   go test -count=1 ./internal/kakt-cli/local/... ./internal/kakt-cli/bootstrap/... ./internal/kakt-cli/openbao/... ./internal/kakt-cli/tenant/... ./cmd/kakt/...
   ```
   Do not run repo-wide preflight suites (`scripts/validate/run.sh preflight`) for routine local-provider iteration unless validating a packaging change.
4. **Build cleanly and choose the right feedback loop (avoid stale binaries and unnecessary 45–60m resets).**
   - **`make build` is mandatory after editing `manifests/`, `scripts/`, or Go code.** `make build` runs `scripts/package/embed-platform-assets.sh` to bake 300+ files into `internal/platform/embedded/` before compiling `./bin/kakt`. Running an un-rebuilt `./bin/kakt` executes stale embedded scripts/manifests even if your working tree looks updated.
   - **Understand `ValidateWarmReuse` before resetting:** `kakt local up` compares the target `BundleVersion` (`ConfigHash`) against `~/.kamarkat/local/<name>/state.json`:
     - **Omitting `--bundle-version`** calls `ComputeDevBundleVersion`, which hashes `HEAD` plus *all* tracked/untracked edits into `0.0.0-dev.<sha>.dirty.<8hex>`. If **any** file changed since the instance was created (Go edits, test edits, regenerated `internal/platform/embedded/`, or a new commit on `main`), `ValidateWarmReuse` refuses with `instance "<name>" already exists with different configuration... Recreate it with: kakt local reset --name <name>`.
     - **Passing `--bundle-version "$BUNDLE"`** skips `ComputeDevBundleVersion` and `PackageAndPushLocalBundle`, reuses the charts already in `localhost:<registryPort>`, satisfies `ValidateWarmReuse`, and resumes `bootstrap-mgmt` from the last checkpoint in `~/.kamarkat/local/<name>/gitops/.state/` **without resetting** (~30–60 min saved).
   - **When you CAN reuse the existing bundle (no `reset`):**
     - **Bootstrap stalled/failed mid-run and you did not edit `manifests/`** (or you fixed Go code in `internal/kakt-cli/local/`, `bootstrap/`, `openbao/`, or `scripts/validate/`): run `make build`, then resume with the box's saved `bundleVersion`:
       ```bash
       BUNDLE=$(jq -r .bundleVersion ~/.kamarkat/local/default/state.json)
       ./bin/kakt local up --name default --bundle-version "$BUNDLE"
       ```
     - **Resuming after a Docker VM memory bump or Pod restart when `openbao-0` is `Sealed: true`:** Because `openbao-trust-bootstrap` is already checkpointed, resuming at `boundary-04` will not re-run it; if `openbao-db-1` restarted and `openbao-0` (`0` restarts) stayed `Sealed: true`, bounce `pod/openbao-0` (`kubectl --kubeconfig ~/.kamarkat/local/default/kubeconfig -n platform-data delete pod openbao-0`) so its static seal reloads on startup before resuming with `--bundle-version "$BUNDLE"`.
     - **Caveat:** `--bundle-version "$BUNDLE"` keeps the already-pushed charts. Any edits to `manifests/` will **not** take effect unless a new bundle is packaged or deployed.
   - **When a `reset` IS actually needed (`./bin/kakt local reset --name <name>`):**
     - You edited `manifests/` (Helm charts, ApplicationSets, compositions) and need `local up` (without `--bundle-version`) to package and bootstrap a fresh `dirty.<8hex>` bundle against an existing instance name (`ValidateWarmReuse` forbids switching bundles on an existing box; or use a separate `--name <other>` if resources allow).
     - You changed Day-0 node/CNI/containerd/kind settings (`kind-config.yaml`, Cilium config, port allocations, or rotated the local CA whose `public-tls-trust` `subPath` mounts are cached by running pods).
     - Cluster state is corrupted (e.g., Cilium `deleteQueue` stuck after an unclean Docker restart, or unrecoverable etcd/CNPG damage).
   - **Match the check to the change:**

| What you changed | Minimum verification | Needs `kakt local reset`? |
| :--- | :--- | :--- |
| Go logic in `local/` or `bootstrap/` only | `go test -count=1 ./internal/kakt-cli/local/... ./internal/kakt-cli/bootstrap/...` + `make build` | **No** if resuming via `--bundle-version "$BUNDLE"`; **Yes** only if testing fresh Day-0 or `kind` node config |
| Post-`boundary-02` failure / secret inputs / `openbao-0` bounce | Fix inputs/state + resume with `--bundle-version "$BUNDLE"` (`SKIP_PREFLIGHT=1` optional for dev loop) | **No** — skips re-packaging and resumes from the last incomplete phase in `gitops/.state/` |
| `environment-manager` Helm templates / `manifests/` | `bash scripts/validate-component-descriptors.sh` (or `helm template` from `bundle-chart.sh`) + `make build` | **Yes** if testing via `kakt local up` on an existing instance (omit `--bundle-version` after `reset` to push the new `dirty.<8hex>` digest) |
| CNI config, `kind-config.yaml`, or corrupted Docker restart (`Cilium deleteQueue`) | `./bin/kakt local reset --name <name>` then `time ./bin/kakt local up --name <name>` | **Yes** — full ~45–60m cold bringup |

   - **Host-side browser trust is explicit (`kakt local trust`):** Host CA installation (`mkcert -install`) and macOS loopback port forwarding (`80`/`443` → instance `18080`/`18443` via `pf` anchor `com.apple/kamarkat-local`) require interactive `sudo`/Keychain prompts. Keep `kakt local up` unprivileged and non-interactive; expose interactive host trust exclusively through `kakt local trust` (`ca`, `ports [--remove]`).
- **In-cluster local domain & CA trust stay provider-driven (no env vars):** CoreDNS rewrite (`global.dns.internalGatewayHost`) and public CA trust (`global.tls.caTrustConfigMap`) live in box values (`provider: local` only, empty `""` on cloud) — never in local shell variables.
- **Pre-flight Docker VM hygiene before blaming Kubernetes:** A full `local up` pull+boot uses ~5.5–8.7 GiB RAM inside kind plus QEMU for any remaining `amd64`-only images (`postgres-partman:18`, `hub-operator` on older pins). Check `docker stats --no-stream` and `docker system df` first; prune unused images/build cache and shut down competing kind clusters on a ~16 GiB Docker VM so leader-election leases (`kube-controller-manager`, `cnpg`) do not starve.

---

## Release, Commits, and RE Handoff Contract

Even a small `local` fix sits inside a strict multi-consumer release contract. Follow these rules so you do not break cloud boxes or concurrent contributors:

1. **`SKIP_PREFLIGHT=1` + `0.0.0-dev.*.dirty.*` is dev-loop only:** Never report a `SKIP_PREFLIGHT=1` dirty-tag run as passing a Phase 1 exit gate. Final exit gates run against an immutable published bundle and CI-built multi-arch digests, with the Release Engineer (RE) running `scripts/validate/run.sh preflight`.
2. **Split commits by ownership (`git commit --only`):**
   - Put shared cloud-path fixes (e.g., `internal/kakt-cli/openbao/sign.go`) in their **own commit**, explaining the exact cloud impact and proving both/all code paths in tests.
   - Put packaging/`environment-manager` fixes separately from `local/`-only commits.
   - Check `git status -s` and `git diff --cached` before every commit: other active workstreams (such as `internal/emulator/*`, `go.mod`, `docs/`, `.agents/`) may have staged or untracked files on disk — **never** run `git commit -a` or include them.
3. **Never push directly:** Leave clean, path-limited local commits on `main` for the RE to review and push.

---

## Anti-Patterns vs Required Patterns

| Anti-Pattern | Required Pattern | Why |
| :--- | :--- | :--- |
| Gating shared behaviour on `KAKT_LOCAL=1` or `WAYPOINT_ENV=local` | Gate on `o.providerName() == constants.ProviderLocal` (or `Provider` method) + unit test for `hetzner`/`hybrid` | Env vars leak across runs and obscure cloud vs local contracts |
| Installing bare CAPI CRDs without controllers | Return real `cluster-api` + `kubeadm` providers from `LocalProvider.CAPIProviders()` | Hollow APIs fake readiness instead of testing real `hub-operator` reconciliation |
| Injecting Gitea/registry bridges into `platform-ops` | Put selectorless `Service` + `EndpointSlice` in `platform-local-infra` | Keeps laptop harness isolated from platform namespaces (WP5) |
| Building images locally or `kind load` on ARM64 | Consume published OCI digests; list `amd64`-only digests and fix multi-arch CI | Parity mode tests the real released artifacts |
| Fixed dirty tag (`0.0.0-dev.<sha>-dirty`) across edits | Hash tracked diffs + untracked contents (`0.0.0-dev.<sha>.dirty.<8hex>`) | Immutable OCI digests + Argo CD revision caches never go stale |
| Widening a platform `NetworkPolicy` for local plumbing | Test real connectivity; if blocked, report the policy — never weaken isolation | Security boundaries must enforce identically locally and in prod |
| Touching `cloud` custody/OpenBao code in a giant local-WIP commit | Split shared fixes (`sign.go`, `orchestrator.go`, `grafana.yaml`, `audit-spoke-cluster-name.yaml`) into their own commit with dual-path checks | RE and cloud reviewers must audit shared behaviour changes separately |
| Putting `mkcert -install` or `:443` `pfctl` inside `kakt local up` | Keep `kakt local up` unprivileged/non-interactive; use `kakt local trust` (`ca`, `ports`) | Interactive `sudo`/Keychain prompts block automated `up` and CI/e2e runs |
| Rewriting CoreDNS regex without trailing-dot `\.?$` | Match `^(.*)\.<escaped hubDomain>\.?$` so normalized FQDNs (`id.localtest.me.`) match | CoreDNS normalizes queries with a trailing dot; un-dotted `$` leaks `127.0.0.1` to pods |
| Relying solely on Kyverno `MutatingPolicy` for `platform-ops` or cold-boot `agentgateway` | Exclude `platform-ops` from Kyverno; mount `public-tls-trust` via Helm `templated-fields.yaml` (`kube-sbt`, `agentgateway`) + Kyverno for operator-managed `grafana` | Kyverno skips its own `platform-ops` namespace, and `agentgateway` in boundary 03 can create its Pod before `kyverno-resource-mutating-webhook-cfg` registers |

---

## References

| File | When to read |
| :--- | :--- |
| `references/architecture-and-boundaries.md` | Exact component map (`local/`, `provider_local.go`), `platform-local-infra` bridges, TLS SANs, dev bundle versioning, and provider invariants |
| `references/resource-requirements.md` | Measured Docker VM RAM, CPU, disk, and CAPI overhead plus pre-flight VM hygiene commands |
| `references/traps.md` | Failure modes encountered building `kakt local` (single-node `RollingUpdate` deadlocks, two-cert OpenBao chains, VM resource starvation, Cilium `deleteQueue`, multi-arch OCI indexes) |
