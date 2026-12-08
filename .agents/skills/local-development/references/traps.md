# Local Development Traps (Patterns & Anti-Patterns)

Every entry below reflects a real failure observed while building and running `kakt local` from scratch. Read these before inventing workarounds.

## Contents

- [`RollingUpdate` deadlocks `cilium-operator` on a single node](#rollingupdate-deadlocks-cilium-operator-on-a-single-node)
- [Installing bare CAPI CRDs instead of real CAPI controllers](#installing-bare-capi-crds-instead-of-real-capi-controllers)
- [Recording `generated/hub-cluster.yaml` with a non-existent CRD (`LocalClusterTopology`)](#recording-generatedhub-clusteryaml-with-a-non-existent-crd-localclustertopology)
- [Placeholder `IDENTITY_PROVIDER_SMTP_URL` without `user:password@`](#placeholder-identity_provider_smtp_url-without-userpassword)
- [Bridging host containers inside `platform-ops` instead of `platform-local-infra`](#bridging-host-containers-inside-platform-ops-instead-of-platform-local-infra)
- [Mismatched registry DNS SANs vs `LocalBundleRegistry` and `argocd-tls-certs-cm`](#mismatched-registry-dns-sans-vs-localbundleregistry-and-argocd-tls-certscm)
- [Reuse of static dirty bundle versions masks local chart edits](#reuse-of-static-dirty-bundle-versions-masks-local-chart-edits)
- [`ValidateWarmReuse` blocks resume after Go edits or concurrent commits](#validatewarmreuse-blocks-resume-after-go-edits-or-concurrent-commits)
- [Gating shared orchestrator code on environment variables](#gating-shared-orchestrator-code-on-environment-variables)
- [Assuming `openbao/sign.go` `issuerFor` handles a two-cert `[intermediate, root]` chain](#assuming-openbaosigngo-issuerfor-handles-a-two-cert-intermediate-root-chain)
- [Serializing all kubelet pulls (`serializeImagePulls: true`)](#serializing-all-kubelet-pulls-serializeimagepulls-true)
- [Workarounds (`kind load`, local builds) for `amd64`-only OCI images on Apple Silicon](#workarounds-kind-load-local-builds-for-amd64-only-oci-images-on-apple-silicon)
- [Docker VM resource contention disguised as Kubernetes or Argo CD bugs](#docker-vm-resource-contention-disguised-as-kubernetes-or-argo-cd-bugs)
- [Stale Cilium `deleteQueue` after an unclean Docker Desktop restart](#stale-cilium-deletequeue-after-an-unclean-docker-desktop-restart)
- [CoreDNS internal rewrite regex missing trailing-dot FQDNs (`*.localtest.me.` → `127.0.0.1`)](#coredns-internal-rewrite-regex-missing-trailing-dot-fqdns-localtestme--127001)
- [Kyverno `platform-ops` exclusion, `agentgateway` cold-boot race, and Cilium Envoy `403` on `kube-sbt`](#kyverno-platform-ops-exclusion-agentgateway-cold-boot-race-and-cilium-envoy-403-on-kube-sbt)
- [OpenBao `Certificate`s stuck in 1h backoff between `pki-signed` and `boundary04`](#openbao-certificates-stuck-in-1h-backoff-between-pki-signed-and-boundary04)
- [Grafana keeping `client_id=some_id` after `grafana-oidc` syncs](#grafana-keeping-client_idsome_id-after-grafana-oidc-syncs)
- [`kakt verify --accept` failing on `:443`, `workload-location=on-prem`, and 0 CAPI `Machine`s](#kakt-verify---accept-failing-on-443-workload-locationon-prem-and-0-capi-machines)

---

## `RollingUpdate` deadlocks `cilium-operator` on a single node

**Looks like:** `kubectl rollout restart deployment/cilium-operator` (or a Helm upgrade) hangs forever with `0/1 nodes are available: 1 node(s) didn't have free ports for the requested pod ports`.

**Why it fails:** `manifests/spoke/spoke-bootstrap/cilium-addon-template.yaml` configures `cilium-operator` with `hostNetwork: true` (`hostPort: 9234`, `9963`), `podAntiAffinity` (`io.cilium/app: operator` per `topologyKey: kubernetes.io/hostname`), `replicas: 1`, and `RollingUpdate` (`maxSurge: 25%`, `maxUnavailable: 50%` → surge `1`, unavailable `0`). Rolling tries to start the surge pod before terminating the existing one, which is impossible on 1 node.

**Instead:** Override the deployment strategy to `Recreate` exclusively inside `LocalProvider` (`BuildLocalCiliumManifest` in `internal/kakt-cli/bootstrap/provider_local.go`), and keep a unit test (`TestScaleCiliumOperatorPreservesCloudRollingUpdate`) asserting cloud clusters still render `RollingUpdate`.

---

## Installing bare CAPI CRDs instead of real CAPI controllers

**Looks like:** Returning `nil` from `LocalProvider.CAPIProviders()`, then applying only `Machine`/`Cluster` CRDs (or patching `hub-operator` to skip `NoMatchError`) so `labelBootstrapData` does not fail.

**Why it fails:** Both options violate parity: bare CRDs create a hollow API with no controllers, and ignoring `NoMatchError` in `hub-operator` weakens cloud error guarantees.

**Instead:** Have `LocalProvider.CAPIProviders()` install real CAPI core (`cluster-api`), `kubeadm` bootstrap, and `kubeadm` control-plane through the shared `capi-init` path (no `InfrastructureProvider` until Phase 3 adds CAPD), and account for its runtime footprint (`~152 MiB` steady state / `~191 MiB` peak across the 4 pods in `platform-capi` for the `minimal` profile).

---

## Recording `generated/hub-cluster.yaml` with a non-existent CRD (`LocalClusterTopology`)

**Looks like:** `LocalProvider.EnsureTopologyRecorded` writes `registry/clusters/<name>/generated/hub-cluster.yaml` with a custom `kind: LocalClusterTopology` (`infrastructure.kamarkat.io/v1alpha1`), causing `[adr045-commit]` in `finalize` to spin forever on `<cluster>-generated: sync=OutOfSync health=Missing`.

**Why it fails:** `<cluster>-generated` applies every `*.yaml` file in `registry/clusters/<name>/generated/` directly to Kubernetes (`include: '*.yaml'`, `recurse: false`). A non-existent CRD fails Argo CD resource discovery (`Make sure the "LocalClusterTopology" CRD is installed`).

**Instead:** Emit a real core Kubernetes object such as `apiVersion: v1`, `kind: ConfigMap` (`<cluster>-local-topology` in `platform-ops`) carrying the layout under `data.topology` until Phase 3 adds CAPD `Cluster` resources. Keep `TestLocalProviderEnsureTopologyRecorded` asserting no non-existent CRD is emitted.

---

## Placeholder `IDENTITY_PROVIDER_SMTP_URL` without `user:password@`

**Looks like:** `boundary04` stalls at `requires the platform's database roles exist`, and `hub-operator` logs `PlatformSecretsWritten = False`: `2 of 14 secret uploads failed: [zitadel_smtp_password ALERT_SMTP_PASSWORD] — source secret key resend: is not a URL with credentials (expected scheme://user:password@host)`.

**Why it fails:** `hub-operator` (`UploadCLISecrets`) parses `platform-ops/zitadel-smtp` key `resend` strictly as `scheme://user:password@host` before moving on to `DatabaseRolesProvisioned`. A bare host URL like `smtp://127.0.0.1:25` aborts secret upload and blocks static DB role provisioning.

**Instead:** Supply syntactically valid dummy credentials in `BuildInstanceEnv` (`smtp://local:local@127.0.0.1:25`) and keep a unit test (`TestBuildInstanceEnvSMTPURLHasCredentials`) checking `url.Parse` user/password fields.

---

## Bridging host containers inside `platform-ops` instead of `platform-local-infra`

**Looks like:** Putting `kakt-local-registry` or `kakt-local-gitea` Service/EndpointSlice objects inside `platform-ops` so `argocd-repo-server` can resolve them cleanly.

**Why it fails:** Pollutes platform namespaces with laptop harness objects (violating WP5 separation) and makes future cleanup/network-policy auditing ambiguous.

**Instead:** Create selectorless `ClusterIP` Services + `EndpointSlice`s in `platform-local-infra` (`service_bridge.go`) and reference them by FQDN (`kakt-local-registry.platform-local-infra.svc.cluster.local:5000`, `kakt-local-gitea.platform-local-infra.svc.cluster.local:3000`). If a platform `NetworkPolicy` ever blocks cross-namespace access from `platform-ops`, report the blocking policy instead of widening it.

---

## Mismatched registry DNS SANs vs `LocalBundleRegistry` and `argocd-tls-certs-cm`

**Looks like:** Argo CD fails OCI chart pulls with `x509: certificate is valid for localhost, not kakt-local-registry...` or `tls: failed to verify certificate`.

**Why it fails:** Moving a Service bridge across namespaces or hostnames requires **four** places to agree: `LocalRegistryServiceHost()`, the leaf cert's SAN list in `registry_tls.go`, the running `kakt-local-registry-<name>` container (restarted on cert regeneration), and `argocd-tls-certs-cm`.

**Instead:** Derive all four from the single helper `LocalRegistryServiceHost()` and update `TestEnsureRegistryTLS` whenever hostnames change.

---

## Reuse of static dirty bundle versions masks local chart edits

**Looks like:** Repeated `kakt local up` iterations on an uncommitted working tree reuse `0.0.0-dev.<sha>-dirty`, causing containerd/Argo CD/Helm caches to keep serving an earlier chart tarball.

**Why it fails:** `git rev-parse HEAD` stays constant while working tree files change.

**Instead:** Compute `0.0.0-dev.<sha>.dirty.<8hex>` (`ComputeDevBundleVersion` + `hashDirtyInputs` in `bundle_push.go`) hashing `git status --porcelain=v1 -z -uall` and the raw bytes of every changed/untracked platform file (`manifests`, `scripts`, `operators`, `cmd`, `internal`, `go.mod`, `go.sum`). Clean trees keep exact `0.0.0-dev.<sha>`; identical dirty edits get identical tags; any new edit produces a fresh immutable tag.

---

## `ValidateWarmReuse` blocks resume after Go edits or concurrent commits

**Looks like:** You fixed a `local/` or `bootstrap/` bug (or another commit landed on `main`) while an instance already exists, and re-running `./bin/kakt local up --name default` immediately fails with:
`Error: instance "default" already exists with different configuration (bundle="0.0.0-dev.<old>", externalGitops=false), requested (bundle="0.0.0-dev.<new>", externalGitops=false). Recreate it with: kakt local reset --name default`

**Why it fails:** Omitting `--bundle-version` triggers `ComputeDevBundleVersion`, which re-hashes `HEAD` and every working-tree change (including Go files and regenerated `internal/platform/embedded/`). Because the computed tag changed, `ValidateWarmReuse` refuses warm reuse rather than silently drifting.

**Instead:** If you do **not** need updated `manifests/` charts packaged, reuse the charts already pushed in the instance's local registry (`localhost:<registryPort>`) by passing the instance's saved `bundleVersion`:
```bash
BUNDLE=$(jq -r .bundleVersion ~/.kamarkat/local/default/state.json)
./bin/kakt local up --name default --bundle-version "$BUNDLE"
```
This sets `needsLocalPackage = false`, satisfies `ValidateWarmReuse`, skips the ~4–5 min packaging step, and resumes `bootstrap-mgmt` from the last checkpoint in `gitops/.state/` (if `openbao-0` stayed `Sealed: true` after a DB restart, delete `pod/openbao-0` in `platform-data` first so its static seal reloads). Only reset (`kakt local reset --name <name>`) when you need new `manifests/` charts deployed or Day-0/`kind` cluster state recreated.

---

## Gating shared orchestrator code on environment variables

**Looks like:** Adding `if os.Getenv("KAKT_LOCAL") == "1"` inside `orchestrator.go` (`hubIngressAddress`, custody steps, service bridges).

**Why it fails:** Environment flags can leak between commands, bypass tests of cloud providers, and leave no compile/contract boundary between `local` and `hetzner`/`hybrid`.

**Instead:** Key every unavoidable shared branch strictly on `o.providerName() == constants.ProviderLocal`, and verify the cloud branch with a regression unit test (`TestHubIngressAddressProviderGating`).

---

## Assuming `openbao/sign.go` `issuerFor` handles a two-cert `[intermediate, root]` chain

**Looks like:** `openbao.SignIntermediateOnBox` writes a valid `[intermediate, root]` chain to `pki_int/intermediate/set-signed`, yet OpenBao selects the offline root CA (`key_id == ""`) as default issuer, breaking cert issuance or subsequent `SignIntermediateOnBox` chain checks.

**Why it fails:** `pki_int/intermediate/set-signed` returns `len(imported_issuers) == 2` for a two-certificate chain (or `0` on re-import). Code that only checked `len(imported) == 1` fell back to `keys[len-1]`, which depends on OpenBao issuer UUID map order and can silently pick the keyless root issuer.

**Instead:** Resolve the key ID for `keyName` via `pki_int/keys` and pick the issuer whose `key_id` matches (skipping keyless root issuers), tested against both `[int, root]`, `[root, int]`, and `nil` arrival orders (`TestIssuerForSkipsKeylessRootIssuer`). Commit shared fixes separately with RE notes explaining cloud behaviour impact.

---

## Serializing all kubelet pulls (`serializeImagePulls: true`)

**Looks like:** Large multi-hundred-MB images (`postgres-partman:18`, ~271 MB) stall containerd briefly and block every smaller image pull cluster-wide for tens of minutes.

**Why it fails:** Default `serializeImagePulls: true` allows one slow registry stream or large QEMU/layer unpack to starve all namespaces.

**Instead:** Set `serializeImagePulls: false` with a conservative `maxParallelImagePulls: 2` in `RenderKindConfig` (`internal/kakt-cli/local/config.go`). Do not leave `maxParallelImagePulls` unbounded on a single laptop VM or concurrent unpacks will spike I/O and CPU.

---

## Workarounds (`kind load`, local builds) for `amd64`-only OCI images on Apple Silicon

**Looks like:** `kube-sbt` (or `auth-proxy`, `mcp-server`) enters `ImagePullBackOff` with `no match for platform in manifest: not found` on `arm64`, tempting an agent to `docker build --platform=linux/arm64` locally and `kind load docker-image`.

**Why it fails:** Single-manifest `amd64` images (e.g. `hub-operator`, `postgres-partman:18`) happen to pull and run under Rosetta/QEMU, while multi-manifest OCI indexes with `[linux/amd64, unknown/unknown]` fail containerd's platform matcher. Building locally breaks parity completely: local boxes would pass against code/images that were never released and that Hetzner ARM (CAX) servers cannot run either.

**Instead:** Fix `platforms: linux/amd64,linux/arm64` in CI image-build publishing (`docker-bake.hcl`), never locally. Until published multi-arch digests land, mark the Phase 1 exit gate **blocked on multi-arch publishing, not passed**, and report the exact `amd64`-only image digests.

---

## Docker VM resource contention disguised as Kubernetes or Argo CD bugs

**Looks like:** `kube-controller-manager`, `cloudnative-pg`, and `capi-*` lose leader election (`context deadline exceeded` on `/apis/coordination.k8s.io/v1/.../leases`), `argocd-repo-server` gets killed (`exitCode=137`) during concurrent `helm template` calls, and `etcd` reports `request timed out`.

**Why it fails:** Running full Boundary 01–04 parity (~5–7.5 GiB active RAM inside `kamarkat-local-default-control-plane` plus QEMU-emulated `amd64` containers) on a `~16 GiB / 10-vCPU` Docker Desktop VM alongside a second kind cluster or heavy build containers causes swap/page-cache thrashing and starves API heartbeats, eventually crashing `docker.sock` (`500` / `Docker Desktop is unable to start`).

**Instead:** Before patching timeouts or operators, inspect `docker stats --no-stream` and `docker system df`. Prune unused Docker images/build cache (`docker image prune -a`, `docker builder prune`) and avoid running parallel kind clusters or multi-core container builds concurrently with `kakt local up`.

---

## Stale Cilium `deleteQueue` after an unclean Docker Desktop restart

**Looks like:** After Docker Desktop restarts following a crash, pods remain in `STATUS: Unknown` and kubelet logs `plugin type="cilium-cni" failed (delete): client failed: deletion queue directory /var/run/cilium/deleteQueue has too many entries; aborting`.

**Why it fails:** Orphaned pod sandboxes cannot run CNI teardown while Cilium agent is dead, overflowing Cilium's CNI deletion queue.

**Instead:** Do not keep fighting half-dead sandboxes in a corrupted local cluster. Run `kakt local reset --name <name>` to remove only that instance cleanly and re-run `kakt local up` (all host-cached `kindest/node`, registry, and Gitea base images stay fast).

---

## CoreDNS internal rewrite regex missing trailing-dot FQDNs (`*.localtest.me.` → `127.0.0.1`)

**Looks like:** In-cluster pods (`kube-sbt`, `agentgateway`, `grafana`) still dial `127.0.0.1:443` even though `ConfigMap/coredns` carries `rewrite stop name regex ^(.*)\.localtest\.me$ cilium-gateway-hub-gateway.platform-ops.svc.cluster.local answer auto`.

**Why it fails:** CoreDNS normalizes incoming query names with a trailing dot (`id.localtest.me.`). A regex anchored with `$` without `\.?$` never matches, so CoreDNS falls through to public DNS (`1.1.1.1` → `127.0.0.1`). NodeLocal DNSCache (`cache 30`) also forwards external zones through CoreDNS and caches the stale `127.0.0.1` answer for 30s.

**Instead:** Anchor the rewrite in `manifests/hub-core-services/dns/templated-fields.yaml` as `^(.*)\.<escaped hubDomain>\.?$`. Keep the leading `{{` un-trimmed (not `{{-`) so the line keeps its `8`-space indentation after `template ANY AAAA { ... }`.

---

## Kyverno `platform-ops` exclusion, `agentgateway` cold-boot race, and Cilium Envoy `403` on `kube-sbt`

**Looks like:**
1. `ConfigMap/public-tls-trust` and Kyverno pod mutation never apply in `platform-ops` (`kube-sbt`).
2. `agentgateway` in `platform-edge` starts `CrashLoopBackOff` with `PolicyViolation: mutation is not applied` on `MutatingPolicy/inject-public-tls-trust`.
3. `kube-sbt` resolves `id.localtest.me` to `10.96.9.40`, completes TLS, and fails `GET /management/v1/orgs/me -> 403: Access denied` with `server: envoy` (`Zitadel` logs zero requests).

**Why it fails:**
1. `platform-kyverno` excludes its own `platform-ops` namespace in both `webhooks.namespaceSelector` and `resourceFilters`, so neither `GeneratingPolicy` nor `MutatingPolicy` touches `platform-ops`.
2. `agentgateway` in boundary `03` can create its initial Pod seconds before Kyverno finishes registering `kyverno-resource-mutating-webhook-cfg`. Kubernetes does not re-invoke admission webhooks when restarting a Pod container.
3. Under Cilium Gateway API, routing internally to Service `cilium-gateway-hub-gateway` preserves `kube-sbt`'s pod identity across Cilium Envoy (`reserved:ingress` -> `zitadel:8080`), so Cilium Envoy rejects `kube-sbt`'s egress against `NetworkPolicy/kube-sbt` (`443`-only external HTTPS rule).

**Instead:**
- Seed `public-tls-trust` directly into `cert-manager`, `platform-ops`, and `platform-edge` in `EnsureMkcertCA`, mount `public-tls-trust` via Helm `templated-fields.yaml` in `kube-sbt` and `api-gateway` (gated on `global.tls.caTrustConfigMap`), and keep Kyverno `GeneratingPolicy`/`MutatingPolicy` for operator-managed `grafana` (matching container by name, `failurePolicy: Fail`).
- Gate `CiliumNetworkPolicy/kube-sbt-internal-gateway` (`toEntities: [ingress, cluster, world]`, ports `443` and `8080`) on `global.dns.internalGatewayHost` in `manifests/hub-core-services/security/templates/public-tls-trust.yaml`.

---

## OpenBao `Certificate`s stuck in 1h backoff between `pki-signed` and `boundary04`

**Looks like:** All 15 ExternalSecrets and 52/54 Applications succeed, while `platform-argocd-principal-certs` (`argocd-agent-*`) and `support-agent` (`support-agent-client`) stay `Degraded` with `CertificateRequest` `unknown role: infrastructure-services` and `lastFailureTime` ~2 minutes after `pki-signed`.

**Why it fails:** `hub-operator` writes OpenBao PKI roles (`infrastructure-services`, `signing-keys`) during `OpenBaoAuthorizationReconciled` in `boundary04`, after `PhasePKISigned` has already run `clearFailedCertificateRequests`. Any `Certificate` requested before those roles exist fails and enters `cert-manager`'s 1-hour backoff.

**Instead:** `orchestrator.go` runs `clearFailedCertificateRequests` again at the end of `PhaseBoundary04` after `deployBoundaryN(4)` completes (`DatabaseRolesProvisioned` / `OpenBaoAuthorizationReconciled`). On an already-running cluster, deleting the failed `CertificateRequest` + `Certificate` lets Argo CD recreate and `cert-manager` reissue in ~5 seconds.

---

## Grafana keeping `client_id=some_id` after `grafana-oidc` syncs

**Looks like:** `/login/generic_oauth` redirects to `https://id.localtest.me/oauth/v2/authorize?client_id=some_id&...` even though `secret/grafana-oidc` holds the real `clientId`.

**Why it fails:** `manifests/hub-core-services/grafana/grafana.yaml` injects `GF_AUTH_GENERIC_OAUTH_CLIENT_ID` with `optional: true`, so `platform-deployment` starts before `grafana-oidc` exists. Without `secret.reloader.stakater.com/reload: "grafana-oidc"` on `spec.deployment.metadata.annotations`, nothing restarts Grafana when ESO writes `grafana-oidc`.

**Instead:** Keep `secret.reloader.stakater.com/reload: "grafana-oidc"` on `Grafana.spec.deployment.metadata.annotations` (`grafana.yaml`, shared across cloud and local).

---

## `kakt verify --accept` failing on `:443`, `workload-location=on-prem`, and 0 CAPI `Machine`s

**Looks like:** All cluster convergence checks pass, then acceptance reports `nothing accepts TLS on :443`, `home-lab.env not found`, or `1 module(s) applied and established nothing` on `management-state-backup-coverage`.

**Why it fails:** Unprivileged macOS processes get `EACCES` binding `127.0.0.1:80/443`, so `kakt local` forwards `:18080/:18443`; local kind nodes carry `workload-location=on-prem`; and a kind-only management cluster has `0` CAPI `Machine` objects until CAPD creates workload clusters.

**Instead:** `verify_accept.go` passes `LOCAL_GATEWAY_{HTTPS_PORT,HTTP_PORT,CA}` to `35-public-api-endpoints.sh`, `046-home-host-disk-headroom.sh` checks only non-`kind://` `on-prem` nodes, and `111-management-state-backup-coverage.sh` emits `inapplicable` when zero CAPI `Machine`s exist. Use `kakt local trust` (`ca`, `ports [--remove]`) when interactive browser access over `https://*.localtest.me` is desired.
