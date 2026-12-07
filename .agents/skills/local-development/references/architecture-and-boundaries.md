# `kakt local` Architecture and Boundaries

This reference maps where each responsibility lives, what stays outside the bundle, and which contracts must hold across `internal/kakt-cli/local/`, `internal/kakt-cli/bootstrap/`, and `manifests/`.

---

## 1. Namespace and Host-Storage Boundaries

```
Host macOS / Linux                         Kind Node (kamarkat-local-default-control-plane)
─────────────────────────────────────────  ──────────────────────────────────────────────────
~/.kamarkat/local/<name>/                  kube-system:
  state.json                                 Cilium CNI (v1.20.4, kubeProxyMode: none)
  kubeconfig                                 cilium-operator (Recreate strategy on local)
  lock                                       metrics-server / coredns / node-local-dns
  registry-ca/   (CA + leaf cert/key)      platform-capi:
  ca/            (root custody key/cert)     capi-operator, cluster-api, kubeadm bootstrap/cp
  escrow/        (file-backed escrow)      platform-local-infra (HARNESS ONLY):
  gitea/         (host data)                 seaweedfs-s3
  gitops/        (local checkout)            Service + EndpointSlice: kakt-local-registry:5000
  storage/       -> hostPath /var/local-path Service + EndpointSlice: kakt-local-gitea:3000
                                           platform-ops / platform-data / platform-edge / etc.:
Docker bridge ("kind" network):              100% real published bundle & platform components
  kakt-local-registry-<name> (:5000 TLS)
  kakt-local-gitea-<name>    (:3000 HTTP)
```

### Key boundary rules
- **`platform-local-infra`** (`local.LocalInfraNamespace`) owns every in-cluster developer substitute: SeaweedFS S3 plus the selectorless `ClusterIP` Services and manual `EndpointSlice`s pointing to the Docker bridge IPs of `kakt-local-registry-<name>` and `kakt-local-gitea-<name>`.
- **Never deploy bridges into `platform-ops`** or other platform namespaces (`WP5`). `argocd-repo-server` (`platform-ops`) reaches `kakt-local-registry.platform-local-infra.svc.cluster.local:5000` and `http://kakt-local-gitea.platform-local-infra.svc.cluster.local:3000` across namespaces because `argocd-repo-server`'s `NetworkPolicy` restricts `Ingress` only. If a future `NetworkPolicy` blocks egress, report the policy — do not loosen platform policies.

---

## 2. Package Ownership Map

| File | Responsibility | Rules |
| :--- | :--- | :--- |
| `cmd/kakt/local.go` | CLI wiring for `kakt local` (`up`, `down`, `status`, `reset`, `run`, `trust ca`, `trust ports`) | Keep user-facing flags and lifecycle orchestration thin; delegate logic to `internal/kakt-cli/local` |
| `internal/kakt-cli/local/up.go` | Instance lifecycle (`Up`), registry/Gitea bringup, bridge reconciliation, dev bundle push, invoking `bootstrap-mgmt` | Fails fast if `provider != local`; builds instance env cleanly without mutating Git working trees |
| `internal/kakt-cli/local/cluster.go` | Kind cluster lifecycle (`EnsureCluster`, `DeleteCluster`), K8s minor floor/Cilium/no-kindnet checks, containerd registry setup (`ConfigureRegistryOnNodes`), conntrack timeout | Refuses cluster/CNI mismatches explicitly instead of silently recreating |
| `internal/kakt-cli/local/state.go` | `InstanceState`, `ConfigInput.CanonicalHash`, `ValidateWarmReuse`, `AllocatePorts` | Allocates disjoint per-instance host ports and checks warm-reuse compatibility before mutating state |
| `internal/kakt-cli/local/lock.go` | Exclusive per-instance `flock` lock (`AcquireLock`, `Release`) under `<instanceDir>/lock` | Prevents concurrent `kakt local` commands from racing on the same instance |
| `internal/kakt-cli/local/config.go` | Kind cluster YAML (`RenderKindConfig`): `kubeProxyMode: none`, hostPort `80/443`, `NodePort` range `30010-30019`, persistent `hostPath`, `serializeImagePulls: false`, `maxParallelImagePulls: 2` | Keep `serializeImagePulls: false` bounded (`maxParallelImagePulls: 2`) so one stalled multi-hundred-MB pull does not freeze small images without overwhelming containerd |
| `internal/kakt-cli/local/service_bridge.go` | `BuildExternalServiceBridgeManifests`, `ReconcileLocalExternalServices`, `ReconcileExternalServicesForCluster` | Selectorless `ClusterIP` Service + `discovery.k8s.io/v1` `EndpointSlice` per external container IP |
| `internal/kakt-cli/local/registry_tls.go` | Per-instance ECDSA P-256 CA + leaf certificate for `kakt-local-registry`; `EnsureArgoCDRegistryTrust` (`argocd-tls-certs-cm`) | Leaf SANs must cover `kakt-local-registry.platform-local-infra.svc.cluster.local`, `.svc`, short name, container name, `localhost`, `127.0.0.1` |
| `internal/kakt-cli/local/substitutes.go` | Docker containers (`EnsureRegistry`, `EnsureGitea`), SeaweedFS S3 deployment, containerd `hosts.toml` wiring, `EnsureMkcertCA` (`cert-manager`, `platform-ops`, `platform-edge` `public-tls-trust`), `LocalSubstitutions()` | Cleanly restarts running registry container when TLS certs/SANs rotate; `public-tls-trust` `subPath` mounts require workload restarts after CA recreation |
| `internal/kakt-cli/local/trust.go` | `TrustCA` (`mkcert -install`), `TrustPorts` / `UntrustPorts` (`pfctl` under anchor `com.apple/kamarkat-local`) | Explicit interactive host trust under `kakt local trust` (`ca`, `ports [--remove]`); never flush `/etc/pf.conf` main ruleset |
| `internal/kakt-cli/local/bundle_push.go` | `ComputeDevBundleVersion`, `hashDirtyInputs`, `PackageAndPushLocalBundle` | Dirty trees produce `0.0.0-dev.<sha>.dirty.<8hex>` over `git status --porcelain=v1 -z -uall` + file bytes so identical changes get identical digests and every edit invalidates stale cache |
| `internal/kakt-cli/local/custody.go` | `EnsureLocalCustody`, `SignLocalIntermediateForCluster` | Calls real `openbao.SignIntermediateOnBox` during `phasePKISigned` when `provider == ProviderLocal` |
| `internal/kakt-cli/bootstrap/provider_local.go` | `LocalProvider`: `BuildLocalCiliumManifest` (`Recreate`), `CAPIProviders()` (core + kubeadm), `OnCAPIInit`, `ProvisionManagementCluster` | Uses `versions.CAPIVersion`, `KubeadmBootstrapProviderVersion`, `KubeadmControlPlaneProviderVersion`; **no `InfrastructureProvider`** in Phase 1 |
| `internal/kakt-cli/bootstrap/infraname.go` | `hasInfraProvider` checks `Kind == "InfrastructureProvider"` explicitly before recording infra name | Preserves infra recording whenever any `InfrastructureProvider` exists |
| `internal/kakt-cli/bootstrap/orchestrator.go` | Shared bootstrap phases (`installCAPI`, `stepInstallArgoCDAndSeed`, `phasePKISigned`, `boundary04`, `hubIngressAddress`) | Local branches strictly keyed on `o.providerName() == constants.ProviderLocal` with unit tests proving `hetzner`/`hybrid` invariance; clears OpenBao certs in backoff after both `PhasePKISigned` and `PhaseBoundary04` |
| `cmd/kakt/verify_accept.go` & `scripts/validate/cluster/` | Passes `LOCAL_GATEWAY_{HTTPS_PORT,HTTP_PORT,CA}` (`35-public-api-endpoints.sh`), skips `kind://` nodes in `046-home-host-disk-headroom.sh`, marks `111-management-state-backup-coverage.sh` `inapplicable` when 0 CAPI `Machine`s exist | Probes real TLS + Gateway routes on unprivileged `18080`/`18443` with `rootCA.pem` rather than hardcoding host `:80`/`:443` |
| `manifests/hub-core-services/{dns,security,kube-sbt,api-gateway}` | Anchored CoreDNS `^(.*)\.<domain>\.?$` rewrite (`global.dns.internalGatewayHost`), `kube-sbt-internal-gateway` CNP, Kyverno `public-tls-trust` (for `grafana`) + Helm `templated-fields.yaml` mounts (for `kube-sbt`, `agentgateway`) keyed on `global.tls.caTrustConfigMap` | Cloud leaves both globals empty strings (`""`); zero cloud diff in `security`, `kube-sbt`, `api-gateway` and one comment line in `coredns` |

---

## 3. Verification Gates When Changing Local Code

1. **Always verify cloud invariance** for any edit touching `internal/kakt-cli/bootstrap/`, `internal/kakt-cli/openbao/`, `internal/kakt-cli/tenant/`, or `manifests/argocd/environment-manager/`:
   ```bash
   go test -count=1 ./internal/kakt-cli/local/... ./internal/kakt-cli/bootstrap/... ./internal/kakt-cli/openbao/... ./internal/kakt-cli/tenant/... ./cmd/kakt/...
   ```
2. **Never commit unrelated workspace work:** Other workstreams (such as `internal/emulator/*`, `go.mod`, `.agents/`, `docs/`) may carry uncommitted or staged changes on disk. Use explicit path-limited commits (`git commit --only <files...>`) and never run `git commit -a`.
3. **Never push directly:** Leave clean local commits on `main` for the Release Engineer unless explicitly instructed to push.
