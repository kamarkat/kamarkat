# `kakt emu` Architecture & Boundaries

This reference maps where each responsibility lives across `internal/platform/`, `internal/emulator/`, `cmd/kakt/`, and `cmd/lakehouse-reconciler/`, how cache and per-instance state stay separate, and how to run cross-platform verification.

---

## 1. Cache vs Per-Instance State Layout

`kakt emu` separates **shared read-only upstream downloads/builds** from **ephemeral per-instance runtime state** so `kakt emu down` and `POST /__emu/reset` destroy instance state cleanly while preserving expensive downloads and source builds.

```
Shared Cache (`LakehouseCacheDir` & `~/.zero-ops/bin`)
─────────────────────────────────────────────────────
~/.zero-ops/bin/envtest/v1.35.0/{kube-apiserver,etcd}   (cached by EnvtestManager)
<lakehouse-cache>/                                      (~/Library/Caches/kakt-emu/cache/lakehouse on macOS,
                                                         $XDG_CACHE_HOME/kakt-emu/cache/lakehouse on Linux,
                                                         overridable by offlineCacheDir / KAKT_EMU_LAKEHOUSE_CACHE)
  archives/                                             Pinned .tar.gz archives (SHA-256 verified)
  unpacked/<id>-<ver>{,.sha256}                         Extracted releases + stamp
  built/olake-v1.2.2-<os>-<arch>{,.stamp}               Source-built `olake` binary + `olake-iceberg-java-writer-1.2.2.jar` (NO SNAPSHOT)

Per-Instance State (`<BaseStateDir>/data/<name>/`)      Wiped/recreated cleanly across instances
─────────────────────────────────────────────────────
  kubeconfig                                            Admin kubeconfig for envtest kube-apiserver
  pki/{ca.crt,ca-bundle.crt,server.crt,server.key,cacerts.p12}
  lakehouse/
    creds/*.json                                        0600 credential files (reconciler, executor, S3, etc.)
    trino-etc/{node,jvm,config,opa-access-control,resource-groups,http-event-listener}.properties
    trino-etc/catalog/<cat>.properties
    trino-plugins/                                      Symlinks to required Trino plugins ONLY
    trino-data/ & olake/{source,destination,streams}.json
    query-events.jsonl                                  Durable HTTP event-listener log

External Consumer Databases (when `capabilities.lakehouse: true`)
─────────────────────────────────────────────────────────────────
Source PostgreSQL 18 (`lakehouse.sourcePostgresUrl`)
  └── publication + OLake replication slot (`lh_<id>_*`)
Analytics PostgreSQL 18 (`lakehouse.analyticsPostgresUrl`)
  ├── lh_<id>_src  (source DB for local/CNPG tests)
  ├── lh_<id>_ana  (analytics target DB + CNPG Subscription)
  ├── lh_<id>_lk   (Lakekeeper catalog DB)
  └── lh_<id>_fga  (Lakekeeper's isolated PostgreSQL OpenFGA DB)
```

---

## 2. Package Ownership Map

| Component | Package / File | Responsibility & Invariant |
| :--- | :--- | :--- |
| **Shared ADR-118 §3 Reconciler** | `internal/platform/lakehouse/{reconciler,pg_slot}.go` | Lease-locked idempotent Lakekeeper project/warehouse/`_raw`/`tenants`/`*_staging`/domain namespace reconciler, baseline OpenFGA grants, drift repair, `PGSlotEnsurer` (`to_regclass`), `RedactSecrets` |
| **Production Job Entrypoint** | `cmd/lakehouse-reconciler/main.go` | In-cluster Job wrapper calling `internal/platform/lakehouse` directly |
| **Emulator Reconciler Adapter** | `internal/emulator/lakehouse_reconciler.go` | Adapts supervisor endpoints/credentials into `internal/platform/lakehouse.NewReconciler` |
| **CLI & Daemon Lifecycle** | `cmd/kakt/emu.go` + `internal/emulator/instance.go` | Shared prerequisite gate in `up`; canonical config hash reuse (`up` x2); graceful `SIGTERM` to `desc.PID` + `Stop()` DB teardown before `RemoveDescriptor` and `SIGKILL` fallback |
| **Pre-Flight Check Parity** | `internal/emulator/checkproject.go` + `lakehouse_prereqs.go` | Runs identical `CheckLakehousePrerequisites` used by `kakt emu up` (PG 18 version/WAL/role privs, separate Java 25 & 17, cached artifacts, projection allowlists) |
| **Pinned Artifacts & OLake Source Build** | `internal/emulator/lakehouse_artifacts.go` | Embedded SHA-256 pins; mirror URL overrides (`artifactMirrors` only, never user checksums); builds OLake `v1.2.2` from pinned commit with pinned Go/Maven/JDK 17 (`maven.compiler.release=17`), stripping `-SNAPSHOT` |
| **Control Plane & CRDs** | `internal/emulator/apiserver.go` + `cnpg_crds.go` + `emulator.go` | Real `envtest` (`ControlPlaneStartTimeout: 60s`); CRDs embedded from `operators/*/pkg/embedded` + CNPG `Publication`/`Subscription` from pinned chart 1.30.1 |
| **Service Supervisor** | `internal/emulator/lakehouse_supervisor.go` | Deterministic startup order: `versitygw` -> PG `OpenFGA` -> `Lakekeeper` -> Shared `Reconciler` -> Engine SA Grants -> `OPA` -> `Trino` -> `OLake`; reverse teardown + `/__emu/reset` + `restart-trino` |
| **Gitea** | `internal/emulator/gitea.go` + `gitea_artifacts.go` | Supervised upstream Gitea (`capabilities.gitea`, envtest only), SQLite and repositories under `<stateDir>/gitea/data`. Its `HOME` is private, because Gitea writes to `~/.ssh`. Backups and snapshots copy the data while it is suspended. No Actions runner |
| **OPA & Policy** | `internal/emulator/lakehouse_opa.go` + `lakehouse/{platform.rego,opa-bridge/**}` | Combines Lakekeeper `0.15.1` OPA bridge with ADR-118 §6 platform policy (`_raw` write block, `_staging` vs curated executor rules, no `SECURITY DEFINER`, no procedures/functions/session overrides) |
| **PKI & JVM Truststore** | `internal/emulator/tools.go` + `lakehouse_truststore.go` | Builds per-instance ECDSA Root CA + leaf cert + `ca-bundle.crt` + PKCS12 JVM truststores using pinned JDK `keytool` |
| **CNPG Emulation** | `internal/emulator/lakehouse_cnpg.go` | Reconciles CNPG `Publication`/`Subscription` CRs onto PG 18 (`status.applied`, `status.observedGeneration`), enforces column allowlists and `TRUNCATE` exclusion, owns `Recreate` & `Teardown` of all 4 `lh_<id>_*` DBs |
| **Desktop Linux VM & `k3s` Substrate** | `cmd/kakt/vm.go`, `internal/vm/`, `internal/emulator/k3s_substrate.go`, `scripts/build-vm-payload.sh` | Runs `kakt emu` inside a `3 GiB` Lima `vz` Ubuntu VM (`substrate: k3s`, `ephemeralJobs: false` -> Cilium/`sandboxed` omitted, `ValidatingAdmissionPolicy` refusal, SHA-256 stamp skip, `guest-gate`). **No OpenBao in `emu` / `k3s`:** Secrets come from `cfg.Secrets` (`upsertSecret`/`upsertK3sSecret`), `agent-vault`, `reconcileK3sKagentSecretsAndHelm`, and consumer stdin `kubectl apply -f -` (e.g. `waypoint-v2-llm`). Desktop disables `observability`, `analytics`, and `lakehouse` to fit `3 GiB`. |

---

## 3. Startup, Readiness, and Teardown Chain

1. **Pre-flight (`CheckLakehousePrerequisites`)**:
   - Validates `sourcePostgresUrl` & `analyticsPostgresUrl` (`>= 180000`, `wal_level=logical`, `CREATEDB`, `REPLICATION`, `pg_create_subscription` on analytics).
   - Resolves Java 25 and Java 17 independently (no cross-version JVM fallback).
   - Verifies cached archives and source-built `olake` + `olake-iceberg-java-writer-1.2.2.jar` (`!strings.Contains(jar, "SNAPSHOT")`).
2. **Supervisor `Start()` order**:
   `versitygw` -> Analytics PG DBs (`_src`, `_ana`, `_lk`, `_fga`) -> Postgres `OpenFGAEngine` (`_fga`) -> `Lakekeeper` (serving + migrating `_lk` & `_fga`) -> `Reconciler.Reconcile` -> Engine SA OpenFGA assignments (`opa-bridge`, `trino-catalog`, `olake`) -> `OPA` -> `Trino` (selective `plugin.dir`, `waitTrinoReady` probing `/v1/info` + `/v1/statement` `SELECT 1`) -> CNPG Slot/Pub/Sub readiness -> `OLake`.
3. **Teardown (`kakt emu down` & `/__emu/reset`)**:
   - `StopProcess` sends `SIGTERM` to `desc.PID` (up to `30s` for lakehouse), giving `serve`'s `defer` time to run `emu.Stop()` (stop child process groups -> `CNPG.Teardown` dropping `lh_<id>_{src,ana,lk,fga}` + slots/pubs/subs -> shutdown HTTP servers -> `envtest.Stop()`) before `RemoveDescriptor`.

---

## 4. Verification Discipline

### Local macOS & Boundary Gates
```bash
make build
go test -count=1 ./internal/platform/... ./cmd/kakt/...
```
Requires `TestNoLocalReplaceOrCrossModuleRequires` and `TestOperatorAndEmulatorBoundaries` in `internal/platform/module_boundaries_test.go` to pass (`internal/emulator` may import only `operators/<op>/{api,pkg}/...`).

### Cross-Platform Live Stack Testing (`darwin/arm64` + `linux/arm64`)
- Start two separate PostgreSQL 18 instances (`wal_level=logical`; plus a third with `wal_level=replica` for negative Check 8 testing).
  - Note for host-macOS tests targeting two Dockerized PG 18 containers: the `analytics` container's `CREATE SUBSCRIPTION` resolves `sourcePostgresUrl` inside its own network namespace, so forward `127.0.0.1:<srcPort>` inside the `analytics` container to `<srcContainerIP>:5432` (or use container bridge IPs directly when running tests inside a Linux container on the same Docker network).
- Run `go test -timeout 25m -count=1 -v ./internal/emulator/...` with `KAKT_EMU_TEST_SOURCE_PG_URL`, `KAKT_EMU_TEST_ANALYTICS_PG_URL`, and `KAKT_EMU_TEST_LAKEHOUSE_CACHE`.
- Verify CLI lifecycle Check 1 (`check-project`, `up`, 2nd `up` `reused: true`, `down`, and `SELECT datname FROM pg_database WHERE datname LIKE 'lh_%'` returns 0 rows) and Check 8 (`missing JVM`, `wal_level=replica`, `SHA-256 tamper` -> `up` exits `1`).
- Finish with `./scripts/validate/preflight/99-tenant-identifiers.sh`.
