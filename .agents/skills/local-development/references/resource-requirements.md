# Host and Docker Resource Requirements (`kakt local`)

These numbers are empirically measured from running the **`minimal`** profile on a **`15.84 GiB` / `10-vCPU`** Docker Desktop VM (single-node `kindest/node:v1.36.4`, Cilium CNI, CAPI core `v1.13.7`, Argo CD, Crossplane, Kyverno, ESO, 5 CNPG PostgreSQL 18 clusters, OpenBao, Zitadel, and observability stack).

> `internal/kakt-cli/local/` currently enforces only `kubelet` disk eviction thresholds (`config.go`), **not** a host Docker RAM or CPU preflight check. Verify these budgets manually before debugging slow Helm renders or controller restarts.

---

## 1. Docker VM Allocation Table

| Resource | Bare Minimum (Solo Run) | Recommended | Measured Basis (`minimal` profile) |
| :--- | :--- | :--- | :--- |
| **Docker VM RAM** | **`16 GiB`** *(no other kind clusters or heavy builds running)* | **`20–24 GiB`** *(on a 32 GiB+ host)* | Initial `minimal` `docker stats` baseline measured **`~11.1 GiB`** (`10.78 GiB` kind control plane + `274.7 MiB` Gitea + `24.86 MiB` registry; see settled 54-app footprint below) |
| **Docker VM CPUs** | **`8 vCPUs`** | **`10–12 vCPUs`** | Kubernetes requests `4675m` (`8100m` limits); measured **`270%`** CPU idle after convergence and **`550–698%`** (`~5.5–7.0` cores) during Boundary 01–04 Helm renders and DB initialization |
| **Docker Virtual Disk** | **`60 GB`** free | **`80–100 GB`** virtual disk | Inside the kind node `/` + `/var`: **`45 GB`** used during a run (`126 GB` virtual overlay); host base images take `~3.9 GB` plus per-instance persistent local volumes |

---

## 2. Live Measured Breakdown (Post-`finalize`, `minimal` profile)

### Container Memory & CPU (`docker stats`, W1 initial baseline)
- `kamarkat-local-default-control-plane`: **`10.78 GiB`** RAM (`270.56%` CPU idle after convergence; up to `698%` CPU during concurrent boundary syncs)
- `kakt-local-gitea-default`: **`274.7 MiB`** RAM
- `kakt-local-registry-default`: **`24.86 MiB`** RAM
- **Total active stack (W1 baseline):** **`~11.1 GiB`** (captured before multi-arch CI builds landed for `kube-sbt`, `auth-proxy`, and `grafana`; settled full-54-app pod totals follow below)

### Kubernetes Node Allocatable Reservations (`kubectl describe node`)
- **CPU:** `4675m` (`46%` of 10 cores) requests / `8100m` (`81%`) limits
- **Memory:** `10,930 MiB` (`10.67 GiB`, `67%`) requests / `23,446 MiB` (`22.9 GiB`, `144%`) limits

### Settled Pod Footprint (`kubectl top pods -A`, all 54 Applications healthy)
With multi-arch CI images live (`kube-sbt`, `auth-proxy`, `grafana` running alongside CoreDNS, Cilium, CAPI, OpenBao, Zitadel, 5 CNPG clusters, and observability), total measured pod memory across all namespaces settled at **`8876.0 MiB` (`8.67 GiB`)**:
- `kube-system`: **`3878.0 MiB`**
- `platform-ops`: **`2032.0 MiB`**
- `platform-observability`: **`1469.0 MiB`**
- `platform-data`: **`564.0 MiB`**
- `platform-identity`: **`260.0 MiB`**
- `platform-capi`: **`200.0 MiB`**
- `platform-local-infra`: **`184.0 MiB`**
- `cert-manager`: **`173.0 MiB`**
- `cnpg-system`: **`77.0 MiB`**
- `platform-edge`: **`20.0 MiB`**
- `local-path-storage`: **`19.0 MiB`**

Total VM budget (`minimal` profile, solo on `15.84 GiB` / 10-CPU `aarch64` Docker Desktop VM) remains ~**`11.1 GiB`** including Docker container overhead (`kamarkat-local-default-control-plane` + Gitea + registry); Target host per Decision A1 is **32 GiB RAM / ~24 GiB Docker allocation** to preserve headroom for workload clusters (`CAPD`).

### Real CAPI Core Controller Overhead (`platform-capi`, `kubectl top pods`)
Running real CAPI `v1.13.7` core + `kubeadm` bootstrap/control-plane controllers (Decision 1) adds:
- **Steady-state (`152–200 MiB` total):**
  - `capi-controller-manager`: `13m` CPU, `45Mi`
  - `capi-kubeadm-bootstrap-controller-manager`: `5m` CPU, `39Mi`
  - `capi-kubeadm-control-plane-controller-manager`: `10m` CPU, `41Mi`
  - `capi-operator-controller-manager`: `7m` CPU, `27Mi`
- **Initial reconcile peak:** **`191 MiB`** (`53Mi` + `37Mi` + `45Mi` + `56Mi`)

---

## 3. Architecture & Concurrency Effects

1. **No concurrent kind clusters on a 16 GiB Docker VM:**
   When a second kind cluster (`~3.2–3.4 GiB` RAM, `~200–290%` CPU) and multi-core Go test containers ran concurrently on the `15.84 GiB` / `10-vCPU` VM, the host paged/thrashed (`198 GB` container block reads, active swap), causing `context deadline exceeded` leader-election losses (`kube-controller-manager`, `cloudnative-pg`, `capi-*`), `argocd-repo-server` liveness kills (`exitCode=137`), `kube-apiserver` TLS handshake timeouts, and `docker.sock` failure (`Error response from daemon: Docker Desktop is unable to start`). Running `kamarkat-local-default` solo on the same `15.84 GiB` VM resolved all stability failures.
2. **Apple Silicon (`linux/arm64`) QEMU overhead:**
   Until all bundle images publish native `linux/arm64` manifests, single-manifest `linux/amd64` images (including `postgres-partman:18` across 5 CNPG clusters, plus `hub-operator`) execute via QEMU/Rosetta inside the Linux VM, increasing CPU demand and memory overhead compared to `amd64` hosts or full multi-arch builds.
3. **`full` profile headroom:**
   The measurements above cover the `minimal` profile; workloads that enable additional services or spoke clusters (`Phase 3` CAPD) require more than `16 GiB` VM RAM.

---

## 4. Pre-Flight Checklist Before `kakt local up`

Run these quick checks on `~16 GiB` laptops before starting a cluster:

```bash
# Check Docker VM limits and ensure no competing heavy containers/clusters are running
docker info --format 'CPUs={{.NCPU}} MemTotal={{.MemTotal}}'
docker stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}'

# Check reclaimable images/build cache before disk or page cache thrashes
docker system df
docker image prune -a -f
docker builder prune -f
```
