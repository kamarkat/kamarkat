# Contributor & Build/Test Resource Requirements (`kakt emu`)

Platform-engineering sizing reference for running `kakt emu`, building `kakt`, and executing macOS + Linux container test suites inside `kamarkat`. *(Product/app-team sandbox sizing lives separately in the consumer `kakt-emulator` skill.)*

## 1. Runtime Budgets (`kakt emu`)

- **Base Agent Sandbox Mode (`capabilities.lakehouse: false`, no Docker/Kind):**
  - **Minimum:** `1 GiB` free RAM, `2 vCPUs`, `500 MiB` free disk (`136 MiB` `bin/kakt` + `103 MiB` `envtest v1.35.0` + `~1.5 MiB` per instance).
  - **Recommended:** `2–4 GiB` free RAM, `4 vCPUs`, `1–2 GiB` disk for parallel sandboxes / agent builds.
  - **Measured live footprint (macOS `arm64`):** `~150 MiB` RSS cold idle (`kakt` `~46 MiB` + `etcd` `~23 MiB` + `kube-apiserver` `~81 MiB`); `~306 MiB` RSS warm control plane (`kakt` `~57 MiB` + `etcd` `~35 MiB` + `kube-apiserver` `~214 MiB`); `~380 MiB` total with 1 live Python `agent-sdk` (`~56 MiB`) + Node sidecar (`~17 MiB`).
- **Lakehouse Mode (`capabilities.lakehouse: true`):**
  - **Minimum:** `4 GiB` free RAM, `4 vCPUs`, `10 GiB` free disk (plus two PostgreSQL >= 18 instances with `wal_level=logical`).
  - **Recommended:** `6–8 GiB` free RAM, `6–8 vCPUs`, `12–15 GiB` disk.
  - **JVM caps & measured disk cache:** Trino 484 defaults to `-Xmx512m` (Java 25); OLake writer defaults to `-Xmx256m` (Java 17). Shared cache on disk is **`~6.6 GiB`** (`archives` `1.3 GiB`, `unpacked` `2.0 GiB`, `built` `294 MiB`, `gomodcache` `1.6 GiB`, `gocache` `918 MiB`, `m2-repository` `501 MiB`).

## 2. Contributor Build & Test Headroom

- **`make build` (`embed` + `go build`):** Fast (<15s warm); ~`500 MiB` RAM.
- **Core non-lakehouse `go test` (`internal/platform/...`, `cmd/kakt/...`, `PodRunner`/`PodProxy`/`envtest` tests):** `~1–2 GiB` RAM, completes in ~15–35s.
- **Full live lakehouse + Linux container validation:** Keep at least **`6–8 GiB`** allocated to the Docker Linux VM when running two containerized PG 18 instances + Trino + Lakekeeper + OLake tests inside `golang:1.26-bookworm`.
