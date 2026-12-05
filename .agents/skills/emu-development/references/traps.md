# Emulator Development Traps (Patterns & Anti-Patterns)

Every entry below was encountered and debugged live while building and certifying `kakt emu` on macOS `arm64` and Linux `arm64`.

## Contents

- [Duplicating platform reconciliation inside `internal/emulator`](#duplicating-platform-reconciliation-inside-internalemulator)
- [Accepting developer checksum overrides or shipping `SNAPSHOT` JARs](#accepting-developer-checksum-overrides-or-shipping-snapshot-jars)
- [Probing Trino `/v1/info` or `/ui/api/stats` instead of SQL readiness](#probing-trino-v1info-or-uiapistats-instead-of-sql-readiness)
- [Loading all ~55 unused Trino connector plugins](#loading-all-55-unused-trino-connector-plugins)
- [`kakt emu down` `SIGKILL`ing the daemon before `Stop()` drops Postgres DBs](#kakt-emu-down-sigkilling-the-daemon-before-stop-drops-postgres-dbs)
- [`CREATE PUBLICATION FOR TABLE` before migrations run (`SQLSTATE 42P01`)](#create-publication-for-table-before-migrations-run-sqlstate-42p01)
- [Guessing Lakekeeper `0.15.1` query parameters and OPA action names](#guessing-lakekeeper-0151-query-parameters-and-opa-action-names)
- [Guessing CNPG 1.30.1 status fields on generated CRDs](#guessing-cnpg-1301-status-fields-on-generated-crds)
- [Letting Trino bind container eth0 IP instead of `127.0.0.1`](#letting-trino-bind-container-eth0-ip-instead-of-127001)
- [Default 20s `envtest` start timeout & webhook informer races in containers](#default-20s-envtest-start-timeout--webhook-informer-races-in-containers)
- [`EphemeralJob` `ModeJob` vs `ModeService` in `PodRunner` tests](#ephemeraljob-modejob-vs-modeservice-in-podrunner-tests)
- [`cp -a` on multi-GB caches & wrong YAML URL casing in CLI tests](#cp--a-on-multi-gb-caches--wrong-yaml-url-casing-in-cli-tests)

---

## Duplicating platform reconciliation inside `internal/emulator`

**Looks like:** Writing the project/warehouse/namespace/slot reconciler directly in `internal/emulator/lakehouse_reconciler.go` for fast iteration.

**Why it fails:** The production Kubernetes Job and the emulator immediately diverge. Bugs fixed in one (missing `?returnUuids=true`, `managed-access` drift, pre-migration tables) fail silently in the other, and ownership reviews reject emulator-only platform code.

**Instead:** Put the shared logic in `internal/platform/<capability>/` (`reconciler.go`, `pg_slot.go`), expose a minimal `cmd/<reconciler>/main.go` entrypoint, and keep `internal/emulator/` as a thin adapter.

---

## Accepting developer checksum overrides or shipping `SNAPSHOT` JARs

**Looks like:** Adding `artifactChecksums` alongside `artifactMirrors` in `kamarkat-emu.yaml`, or packaging `mvn package` output `olake-iceberg-java-writer-0.0.1-SNAPSHOT.jar` directly from OLake's `pom.xml`.

**Why it fails:** User-supplied checksums defeat artifact integrity verification, and `-SNAPSHOT` JARs produce mutable, non-reproducible build outputs.

**Instead:** Allow mirror URL/path overrides only (`artifactMirrors`), always checked against embedded pins. During source builds, strip `-SNAPSHOT` cleanly to produce `olake-iceberg-java-writer-1.2.2.jar`, pin the exact Go/Maven/JDK versions (citing `destination/iceberg/olake-iceberg-java-writer/pom.xml` `<maven.compiler.release>17</maven.compiler.release>`), and reject any filename containing `SNAPSHOT` in `verifyBuiltOLake`.

---

## Probing Trino `/v1/info` or `/ui/api/stats` instead of SQL readiness

**Looks like:** Waiting for HTTP `200` on `/v1/info` with `starting == false`, or adding a follow-up check on `/ui/api/stats` (`activeWorkers >= 1`).

**Why it fails:**
1. `/v1/info` can decode `starting: false` on a partial read (zero value of `bool`), OR Trino's `ServerInfo` reports `starting: false` ~0.5–2s before `StatementResource` finishes node scheduler registration, causing immediate client queries to fail with `SERVER_STARTING_UP: Trino server is still initializing`.
2. `/ui/api/stats` requires Web UI session authentication and returns non-200 even after `======== SERVER STARTED ========`, hanging readiness until timeout.

**Instead:** Initialize `Starting: true` before decoding `/v1/info` with `decErr == nil`, then execute a real `POST /v1/statement` `SELECT 1` probe (polling `nextUri` to completion) in `waitTrinoReady` so Trino readiness proves SQL execution is live past `SERVER_STARTING_UP`.

---

## Loading all ~55 unused Trino connector plugins

**Looks like:** Running Trino with the unpacked archive's default `plugin/` directory (`cassandra`, `bigquery`, `clickhouse`, `druid`, `snowflake`, `geospatial`, etc.).

**Why it fails:** Under resource-capped heaps (`-Xmx512m`) in Linux containers, loading ~55 unused connector JARs burns 100–180+ seconds just initializing plugins and repeatedly hits startup deadlines.

**Instead:** Create an instance-scoped `trino-plugins/` directory containing symlinks only to the plugins the emulator uses (`iceberg`, `opa`, `http-event-listener`, `resource-group-managers`, `session-property-managers`, `memory`, `jmx`) and set `plugin.dir` in `config.properties` (`linkTrinoPlugins` in `lakehouse_supervisor.go`). Boot time drops to ~5–15 seconds.

---

## `kakt emu down` `SIGKILL`ing the daemon before `Stop()` drops Postgres DBs

**Looks like:** Running `kakt emu down` prints `stopped <name>` cleanly, yet `SELECT datname FROM pg_database WHERE datname LIKE 'lh_%'` still shows `lh_<id>_src`, `_ana`, `_lk`, `_fga`.

**Why it fails:** `StopProcess` was sending `SIGTERM` to `-desc.PGID` (hitting children concurrently), waiting only **5 seconds**, and then sending `SIGKILL` to `-desc.PGID` while `emu.Stop()` was still shutting down JVM subprocesses, `envtest`, and `CNPG.Teardown`. Meanwhile `serve`'s defer also removed the instance descriptor before `emu.Stop()` ran.

**Instead:** Send `SIGTERM` to `desc.PID` directly so `emu.Stop()` runs ordered teardown (subprocesses -> `CNPG.Teardown` dropping all 4 DBs & replication objects -> HTTP -> `envtest`), wait up to `30s` when lakehouse endpoints are present before falling back to `SIGKILL` on `-pgid`, and call `RemoveDescriptor` **after** `emu.Stop()` in `cmd/kakt/emu.go`.

---

## `CREATE PUBLICATION FOR TABLE` before migrations run (`SQLSTATE 42P01`)

**Looks like:** Running `EnsureOLakeSlotAndPublication` during initial `Start()` with declared projection tables fails immediately with `ERROR: relation "public.orders" does not exist (SQLSTATE 42P01)`.

**Why it fails:** On day 0 startup, the consumer app has not created or migrated its source schema yet, while PostgreSQL refuses `FOR TABLE` for nonexistent relations.

**Instead:** In `PGSlotEnsurer` (`internal/platform/lakehouse/pg_slot.go`), filter declared tables through `SELECT to_regclass($1)::text`. When no tables exist yet, create an empty publication `WITH (publish = 'insert, update, delete', publish_via_partition_root = true)` and reconcile tables into it idempotently on subsequent cycles via `ALTER PUBLICATION ... ADD TABLE`.

---

## Guessing Lakekeeper `0.15.1` query parameters and OPA action names

**Looks like:** Querying Lakekeeper `/catalog/v1/{wh}/namespaces?return_uuids=true`, passing bare catalog names to OPA, suffix-matching `__staging`, or blocking `"SetSystemProperty"` in Rego.

**Why it fails:**
- Lakekeeper `0.15.1` expects **`?returnUuids=true`** (camelCase), requires `<project-id>/<warehouse-name>` on `/catalog/v1/config` for non-default projects, and requires explicit `Bearer` OAuth2 credentials on Trino & OLake + `security_admin` / `describe` / `operator` assignments for `oidc~sa:opa-bridge`.
- Trino `484` emits `"SetSystemSessionProperty"` (not `"SetSystemProperty"`) for `SET SESSION ...`.
- Namespace conventions use single underscores (`_raw`, `sales_staging`), not double underscores (`__staging`).
- When unsure of a config key, route, or JSON payload, inspect the extracted JAR/binary directly (`javap`, `unzip`) or upstream source rather than guessing.

---

## Guessing CNPG 1.30.1 status fields on generated CRDs

**Looks like:** Re-copying CNPG `Publication`/`Subscription` CRDs manually or writing `status.phase = "Ready"` into controller updates fails kube-apiserver schema validation at runtime.

**Why it fails:** Pinned CNPG `1.30.1` CRDs declare `status.applied` (`bool`), `status.message`, and `status.observedGeneration` — there is no `status.phase` field.

**Instead:** Generate/embed CRDs straight from the pinned chart (`cnpg_crds.go`), never hand-copy them, and match the generated schema exactly (`setCNPGStatus` in `lakehouse_cnpg.go`).

---

## Letting Trino bind container eth0 IP instead of `127.0.0.1`

**Looks like:** Inside Linux containers, Trino logs `Memory info update request to http://172.20.0.5:<port>/v1/memory has not returned` and queries stall even though `discovery.uri=http://127.0.0.1:<port>`.

**Why it fails:** By default Trino announces the container's non-loopback `eth0` IP (`node.internal-address-source=IP`) instead of `127.0.0.1`.

**Instead:** Always set `node.internal-address=127.0.0.1` in `node.properties` (`renderTrinoConfigs` in `lakehouse_supervisor.go`) so every Trino internal HTTP client stays on loopback.

---

## Default 20s `envtest` start timeout & webhook informer races in containers

**Looks like:** Tests pass reliably on Apple Silicon macOS but intermittently fail inside Docker Linux VMs with:
1. `unable to start the controlplane ... timeout waiting for process kube-apiserver to start` right after heavy JVM tests.
2. `expected PreviewAccess webhook to reject duplicate (jobRef, port)` right after creating `p1`.

**Why it fails:** `envtest.Environment` defaults `ControlPlaneStartTimeout` to `20s`, which cold-start I/O in containers can exceed; similarly, `Client.Create(pa1)` returns before controller-runtime's informer cache has indexed `p1` for `ValidatingWebhook` overlap checks.

**Instead:** Set `ControlPlaneStartTimeout: 60 * time.Second` and `ControlPlaneStopTimeout: 30 * time.Second` in `StartEnvtest` (`apiserver.go`), and poll manager cache `Get` for `p1` before testing duplicate creation in `emulator_test.go`.

---

## `EphemeralJob` `ModeJob` vs `ModeService` in `PodRunner` tests

**Looks like:** Creating an `EphemeralJob` in `emulator_test.go` with `Mode: ModeJob` to test long-running sandbox HTTP/sidecar servers causes pods to exit immediately with missing `PORT` or fail label lookups on `compute.nutgraf.in/ephemeraljob-name`.

**Why it fails:** `ephemeraljob_controller.go` only carries `compute.nutgraf.in/ephemeraljob-name` and `spec.ports` onto the created `Pod` in `ModeService` (which also requires `IdleTimeoutSeconds > 0`), whereas `ModeJob` creates a `batch/v1` `Job` whose pod template omits both (`Ports` are documented as ignored in `Job` mode).

**Instead:** Use `Mode: ModeService`, `IdleTimeoutSeconds > 0`, and non-empty `Ports` for long-running sandbox/sidecar fixtures, and attach `emu.PodRunner.Logs(ns, p.Name)` in test timeout helpers so child tracebacks surface immediately.

---

## `cp -a` on multi-GB caches & wrong YAML URL casing in CLI tests

**Looks like:** Negative CLI tests for Check 8 stall for minutes copying the lakehouse cache (`~4–5 GiB` unpacked), or `kakt emu check-project` reports `sourcePostgresUrl is not configured` despite `kamarkat-emu.yaml` existing on disk.

**Why it fails:**
1. Copying `unpacked/` inside Docker overlay filesystems copies gigabytes unnecessarily; JDK archive filenames start with `OpenJDK*` rather than `temurin-jdk-*`.
2. YAML tags in `LakehouseConfig` (`internal/emulator/config.go`) are **`sourcePostgresUrl`** and **`analyticsPostgresUrl`** (`Url`, not `URL`), and `kakt emu up` requires `--config kamarkat-emu.yaml`.

**Instead:** Build isolated negative-test `BADCACHE` directories using symlinks for untouched archives/unpacked dirs (sub-second setup), pass `--config kamarkat-emu.yaml`, and check both `unpacked/temurin-jdk-*` and `archives/OpenJDK*` when simulating missing JDKs.
