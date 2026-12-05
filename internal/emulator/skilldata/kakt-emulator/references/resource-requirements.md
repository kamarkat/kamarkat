# Machine Resource Requirements (`kakt emu` — Agent Sandbox Mode)

`kakt emu` runs without Docker, Kind, or a Linux VM by executing `envtest` (`kube-apiserver` + `etcd`), Go controllers/proxies, and sandbox child processes directly on the host OS (or inside an existing CI/agent container).

> `kakt emu` enforces disk/cache presence for `capabilities.lakehouse: true` (`CheckLakehousePrerequisites`) and a `60s` `envtest` startup bound (`ControlPlaneStartTimeout`), **not** a host RAM/CPU preflight or Linux cgroup limit (`PodRunner` executes child sandboxes as normal OS processes). Size the host or container using the budgets below.

---

## 1. Machine Allocation Summary

| Mode | Minimum (1 Sandbox) | Recommended (Concurrent / Dev Loop) | Docker Required? |
| :--- | :--- | :--- | :--- |
| **Base Sandbox Mode** (`capabilities.lakehouse: false`) | **1 GiB** free RAM, **2 vCPUs**, **500 MiB** free disk | **2–4 GiB** free RAM, **4 vCPUs**, **1–2 GiB** disk | **No** |
| **Lakehouse Mode** (`capabilities.lakehouse: true`) | **4 GiB** free RAM, **4 vCPUs**, **10 GiB** free disk *(plus two PostgreSQL >= 18 instances)* | **6–8 GiB** free RAM, **6–8 vCPUs**, **12–15 GiB** free disk | **No** *(only if you host PG 18 in Docker)* |

*(By comparison, full Cluster Parity Mode `kakt local` with Kind requires `16 GiB` Docker VM RAM, `8 vCPUs`, and `60 GB` virtual disk.)*

---

## 2. Live Measured Footprint (macOS `arm64`)

Measured on an Apple Silicon host running `kakt` + `envtest v1.35.0`:

### Control-Plane RSS Memory (Base Mode)

| Process | Cold Idle (`kakt emu up` default) | Active Sandbox Session (`credits`, `billing`, `openfga`, `mcp`, `observability`) |
| :--- | :--- | :--- |
| `kakt emu serve` | `~46 MiB` (`46,672 KiB`) | `~57 MiB` (`58,720 KiB`) |
| `etcd` (`envtest v1.35.0`) | `~23 MiB` (`23,920 KiB`) | `~35 MiB` (`36,096 KiB`) |
| `kube-apiserver` (`envtest v1.35.0`) | `~81 MiB` (`82,944 KiB`) | `~214 MiB` (`218,720 KiB`) |
| **Emulator Control-Plane Total** | **`~150 MiB` RSS** | **`~306 MiB` RSS** (`~1.0%` idle CPU) |

### Per-Sandbox Workload Overhead (`PodRunner`)
Add each concurrent `ModeService` / `ModeJob` child process spawned via `imageMap`:
- **Observed idle agent sandbox pod (Python `agent-sdk` + Node sidecar server):**
  - Python runtime process: `~56 MiB` RSS (`57,040 KiB`) idle
  - Node sidecar process: `~17 MiB` RSS (`17,872 KiB`) idle
  - **Total idle `kakt emu` + 1 sandbox + 1 sidecar:** **`~380 MiB` RSS**, `~1.1%` CPU, **`1.5 MiB`** instance state directory.
- **Active workload spikes (not bounded by cgroups):** Budget an extra **`256 MiB – 1.5 GiB` RAM** and **`1–2 CPU cores`** per active sandbox if the agent runs LLM graph execution alongside Vite/Expo/Next builds or test runners.

---

## 3. Additional Requirements for `capabilities.lakehouse: true`

Enabling the ADR-118 Iceberg lakehouse stack adds supervised JVM/Go/Rust processes and external databases:

1. **Additional Processes & Configured JVM Heap Caps (`config.go` / `lakehouse_supervisor.go`):**
   - **Trino `484` (Java 25):** Default `-Xmx512m` (`lakehouse.trinoMemoryHeapMb: 512`), selective 7-plugin `plugin.dir` (cutting startup from >180s to ~5–15s on `-Xmx512m`). Allow ~`700–900 MiB` total process RSS including JVM metaspace/off-heap.
   - **OLake `v1.2.2` + Iceberg Java Writer (Java 17):** Default `-Xmx256m` (`lakehouse.olakeMemoryHeapMb: 256`); allow ~`350–450 MiB` RSS during ingestion runs.
   - **`versitygw` + `Lakekeeper 0.15.1` + PG-backed `OpenFGA` + OPA bridge:** lightweight native/embedded services (~`100–250 MiB` RSS combined at idle).
   - **Two PostgreSQL >= 18 servers (`wal_level=logical`):** Source DB + Analytics DB (hosting `lh_<id>_{src,ana,lk,fga}`); allow ~`256–512 MiB` RAM combined when running locally or in containers.
2. **First-time Source Build (`kakt emu fetch lakehouse`):**
   - Compiling OLake `v1.2.2` from pinned source via Go + Maven + JDK 17 temporarily uses extra CPU (all available cores) and network bandwidth; once built, `kakt emu up` reuses the cache offline.

---

## 4. Measured Disk Usage (`kakt` Binary, Shared Cache, Per-Instance State)

Measured on disk (`macOS arm64`):

| Path | Size on Disk | Lifetime & Scope |
| :--- | :--- | :--- |
| `kakt` CLI binary | `136 MiB` | Single host binary (includes embedded manifests, scripts, CRDs, skill bundle) |
| `~/.zero-ops/bin/envtest/v1.35.0/` (`kube-apiserver`, `etcd`) | `103 MiB` | Shared across all `kakt emu` instances |
| Per-instance state (`<BaseStateDir>/data/<name>/`) | `~344 KiB – 1.5 MiB` *(base)* | Ephemeral PKI, `kubeconfig`, pod workspaces; wiped cleanly by `kakt emu down` |
| Shared Lakehouse Cache (`~/Library/Caches/kakt-emu/cache/lakehouse` on macOS, `$XDG_CACHE_HOME/kakt-emu/cache/lakehouse` on Linux) | **`~6.6 GiB` total** | Preserved across `down` and `/__emu/reset`; required only when `capabilities.lakehouse: true` |

Breakdown of the **`~6.6 GiB`** shared lakehouse cache:
- `archives/`: `1.3 GiB` (pinned upstream tarballs: Trino, Lakekeeper, versitygw, JDK 25, JDK 17, Maven 3.9.9, Go, OLake source)
- `unpacked/`: `2.0 GiB`
- `built/` (`olake` + `olake-iceberg-java-writer-1.2.2.jar`): `294 MiB`
- Build caches retained for OLake source rebuilds: `gomodcache` (`1.6 GiB`) + `gocache` (`918 MiB`) + `m2-repository` (`501 MiB`)

---

## 5. Multi-Agent Concurrency & Container Caveats

- **Shared Host Port Space:** Every emulator instance binds control endpoints on `127.0.0.1:0` and `PodRunner` assigns disjoint `127.0.0.1` ports for `PORT`, `COMPUTER_APP_PORT`, `APP_SERVER_PORT`, and `localPortEnvs`. Use `--worktree` or distinct `--name <id>` per parallel agent so state directories and instance descriptors never collide.
- **No cgroup Enforcement:** Because `PodRunner` runs child processes directly on the host OS, a runaway child build inside one agent session can consume host RAM/CPU for other sessions.
- **Containerized / Linux CI Environments:** `envtest` (`ControlPlaneStartTimeout`) waits up to `60s`; under tight CPU limits (`< 2 vCPUs`) or slow overlay I/O, `kube-apiserver` startup or multiple simultaneous Trino/OLake JVMs can time out readiness probes.
