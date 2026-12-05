# Spec: `capabilities.lakehouse` in `kakt emu`

**Status:** Ready to build. ADR-118 and the ADR-119 amendment were accepted on 2026-12-04.
**Implements, locally:** ADR-118 (the spoke runs a governed Iceberg lakehouse), under ADR-119 (Agent Sandbox Mode).
**Serves:** Waypoint ADR-070 (governed data products) and ADR-073 (measured evidence).
**Under:** ADR-119 as amended 2026-12-04 (§3, §4, §5, Ownership).

## Principle

The lakehouse is emulated with the **real engines**, never with lookalikes.

- Trino, Lakekeeper and OLake run as their upstream programs, as supervised child processes.
- OpenFGA and OPA run in-process, from their real Go libraries.
- The emulator replaces only what a developer host lacks: Kubernetes controllers it doesn't run (CNPG, ArgoCD), the cloud object store, and kernel or network enforcement.

**Rejected:**
- a Trino stand-in (an SQL parser over SQLite, or registered query results);
- a Go reimplementation of Lakekeeper's REST and management APIs;
- a replication pump in place of OLake.

These would make Waypoint's checks pass against the emulator's own code. ADR-070's IO-plan gate, its Trino-SQL pipelines and its Iceberg snapshot semantics are only meaningful against the real engines.

**No fallback.** If a prerequisite is missing (a JVM, logical replication, a pinned artifact), `capabilities.lakehouse` fails to start with an error naming it, and `check-project` reports `unsupported`. Nothing degrades silently.

## Components

| ADR-118 component | Pin | In `kakt emu` |
|---|---|---|
| Lakekeeper OSS | 0.15.1 | Upstream binary, child process |
| OpenFGA (Lakekeeper's store) | 1.14.x, as ADR-118 §1 | In-process, a **second** `OpenFGAEngine` backed by its own instance-named Postgres DB created/dropped alongside Lakekeeper's (Waypoint ADR-074: isolation by instance) |
| Trino | 484 | Upstream server distribution on Temurin JDK 25 (its required minimum), child process |
| OPA + Lakekeeper `authz/opa-bridge/policies` + ADR-118 §6 platform policy | OPA verified with the bridge; policies from Lakekeeper 0.15.1 | In-process `opa/v1/rego`, serving OPA's HTTP decision API to Trino's OPA plugin |
| OLake Go | 1.2.2 | Upstream Go driver and its Java Iceberg writer on Temurin JDK 17 (`maven.compiler.release=17`, base image `eclipse-temurin:17-jre-noble`), child process |
| `shared-cnpg` (source) and `analytics-cnpg` (projection) | PostgreSQL 18 | Two consumer-provided PostgreSQL 18 servers (see *PostgreSQL*) |
| Object storage (Hetzner Object Storage in production) | — | An S3-compatible server meeting *Object storage* below |
| The lakehouse reconciliation (ADR-118 §3) | Kamarkat's own implementation | The same implementation, run by the emulator |

## Platform service supervisor

ADR-119 §4's Process Workload Runner runs Pods and Jobs that Kamarkat controllers create. Lakehouse components are platform services, not tenant workloads. The supervisor reuses the runner's machinery (process groups, logs, restart, shutdown), and adds:

- **Artifacts:** each component is fetched once from its upstream release source:
  - Lakekeeper: GitHub releases (`v0.15.1` publishes `aarch64-apple-darwin`, `aarch64-unknown-linux-gnu`, `x86_64-unknown-linux-gnu`; no `x86_64-apple-darwin` release binary is published upstream);
  - OLake (`v1.2.2`): `datazip-inc/olake` GitHub releases publish zero binary assets (`olake` binary + `olake-iceberg-java-writer.jar` + `resources/spec.json` live in upstream source / `olakego/source-postgres:v1.2.2`); package or fetch a pinned tarball from a release mirror or build from tag `v1.2.2`;
  - Trino: Maven Central / GitHub Releases (`484`);
  - `versitygw`: GitHub releases (`v1.11.0`);
  - the JDKs: Adoptium Temurin 25 (Trino 484) and Temurin 17 (OLake 1.2.2).

  Each artifact is pinned by version **and** SHA-256 in an embedded manifest (see *Artifact pins*). A checksum mismatch refuses to start.
- **Cache:** artifacts are cached outside instance state, so `reset` doesn't fetch again.
- **Offline use:** `kakt emu fetch lakehouse` prefetches everything, for sandboxes without network access.
- **Process limits:** each process gets a declared memory ceiling (for example JVM `-Xmx`) and a readiness probe on its real endpoint. A component that isn't ready within its deadline fails `up` with its log tail.
- **Order:**
  1. S3, PostgreSQL checks, OpenFGA, OPA;
  2. Lakekeeper;
  3. the reconciliation;
  4. Trino;
  5. OLake.

  Shutdown runs in reverse.
- **Rendering:** configuration is rendered from the same templates the spoke charts use, never written by hand per component. This covers Trino's catalogs, resource groups, impersonation rules and event listeners, and Lakekeeper's settings.
- **One JDK per component, as upstream supports it.** Trino and OLake's writer each get the JDK their release targets, pinned separately. No `--add-opens` or other flags that make a component run on a JDK its upstream doesn't support.
- **JVM trust:** Java ignores `SSL_CERT_FILE` and `NODE_EXTRA_CA_CERTS`. The supervisor generates a PKCS12 truststore (the JDK's `cacerts` plus the instance CA) under `<stateDir>/pki/`, and points every JVM at it (`javax.net.ssl.trustStore`, plus Trino's catalog and S3 TLS properties). Verification is never disabled.
- **Secrets:** credentials go to files under the instance's state directory, mode 0600. They are never passed in arguments or the environment of a logged process (ADR-118 §3).

ADR-119 was amended (2026-12-04):
- §3: `capabilities.lakehouse`;
- §4: the platform service supervisor, beside the Process Workload Runner and `NetworkPolicyGuard`;
- §5: JVM truststore generation;
- Ownership: the consumer-provided PostgreSQL 18 servers, and the artifact cache outside instance state.

## Configuration

```yaml
capabilities:
  lakehouse: true            # off by default
lakehouse:
  sourcePostgresUrl: ...     # shared-cnpg equivalent; wal_level=logical
  analyticsPostgresUrl: ...  # analytics-cnpg equivalent; a separate server
  dataDeclarations:          # the spoke-catalog data declaration (ADR-118 §2), one per application
    - app: my-app            # parameterised; no tenant identifiers in platform code (ADR-047)
      tenantId: ...
      publication: { tables: { <table>: [<column>, ...] } }
  memory: { trino: 3Gi, lakekeeper: 512Mi, olake: 1Gi }
```

- **Shared prerequisite check:** one check, used by both `up` and `check-project` (when the project's `kamarkat-emu.yaml` enables the capability), reports:
  - a missing JDK;
  - uncached or mismatched artifacts;
  - PostgreSQL versions and `wal_level`;
  - a missing `CREATEDB` right.

  Both commands give identical `unsupported` diagnostics.
- **Validation:** the configuration is validated with the same schema as a `spoke-catalog` data declaration.
- **Environment for consumers:**
  - Trino: `TRINO_URL` (HTTPS) and its CA bundle;
  - Lakekeeper: `LAKEKEEPER_URL` and `LAKEKEEPER_CATALOG_URL`;
  - the application's catalog name;
  - credential files for the reconciler and the executor (Zitadel machine identities from the emulator's OIDC issuer).

  No administration credential is ever exported.

## PostgreSQL

- **Two servers,** mirroring `shared-cnpg` and `analytics-cnpg`. Both are provided by the consumer, like `postgresUrl` today. Both must run PostgreSQL 18, and the source must have `wal_level=logical`; otherwise the capability refuses to start, naming the setting.
- **Per-instance isolation:** parallel instances (`--worktree`) can share the two servers. Each instance creates its own databases on them (source, projection, Lakekeeper metadata), named from the instance's canonical name. It also prefixes its publications, subscriptions and slots the same way, and drops all of them on `down` and `reset`. The server role therefore needs `CREATEDB` and `REPLICATION`.
- **CNPG emulation:** only the `publications` and `subscriptions` CRDs, generated from the pinned CNPG 1.30.1 chart at build time (never copied by hand), are loaded into envtest. A bounded emulator controller applies them to the servers with `CREATE`/`DROP PUBLICATION` and `SUBSCRIPTION`, honouring reclaim policy `delete`, root-partition publishing and the column lists. PostgreSQL performs the replication itself.
- **Lakekeeper's metadata** is a database on the analytics server, owned by its own role.
- **Replication roles** (ADR-118 §5) are created as declared. `pg_hba` scoping can't be checked against a consumer's server, so it is `partial`.

## Object storage

The existing `MemoryS3` serves only a JSON listing and can't carry Iceberg. The lakehouse needs an S3-compatible server that provides:
- SigV4 authentication;
- ListObjectsV2 (XML) with prefixes and continuation;
- ranged GETs;
- multipart uploads;
- conditional writes (`If-None-Match`, `If-Match`);
- `DeleteObjects`;
- path-style addressing over TLS from the instance CA.

**Selection:** `versitygw` `v1.11.0` with its POSIX backend (`--sidecar <stateDir>/s3-meta --object-lock-mode flock`), pinned by version and checksum.
- *macOS APFS (`Darwin_arm64`) verification (2026-12-04):* passed SigV4 enforcement, TLS with self-signed CA, `ListObjectsV2` prefixes + continuation tokens, ranged `GET`, multipart upload, 12-way concurrent `If-None-Match: *` (1 winner, 11 `412 PreconditionFailed`), `If-Match` update + stale `412` rejection, `DeleteObjects`, zero custom xattrs when using `--sidecar`, and clean `<stateDir>` deletion of `.vgwlocks/` + sidecar + data.
- *Remaining pre-build check:* repeat the same suite on a Linux sandbox filesystem plus Lakekeeper storage-profile validation, Trino Iceberg writes/`MERGE`, and OLake writer end-to-end.

If any of these fails, the choice comes back for review; nothing is patched around it. Hand-rolling S3 inside `MemoryS3` is out of scope.

## Fidelity per ADR-118 section

`supported` means the same behaviour as a spoke, through the real engine. `partial` means the behaviour holds, but the enforcement mechanism differs, and the real check stays in `kakt local` or cluster acceptance.

| ADR-118 | Emulator | Waypoint ADR-070/073 calls it backs |
|---|---|---|
| §1 Components and pins | supported (pinned upstream artifacts) | Everything below |
| §1 Network privacy | partial: loopback listeners and the HTTP egress proxy; PostgreSQL and S3 traffic bypass the proxy | — |
| §2 Fixed resources: Project, Warehouse, `_raw`, `tenants`, static catalog, OPA mapping | supported | The reconciler's namespace layout (tenant, project, domain, layer) |
| §2 Enabling an application restarts Trino | supported (the supervisor restarts Trino) | — |
| §3 Lakehouse reconciliation: idempotence, `Lease`, drift repaired and reported, deactivation, redaction | supported (envtest `Lease`; same implementation). It runs on `up`, on a declaration change and on an interval, standing in for the ArgoCD sync hook | — |
| §4 Table ownership | supported | No two reconcilers own one table |
| §5 Projection, publication and subscription with column lists, no truncate | supported (real PostgreSQL logical replication) | `_raw` contains only allowlisted columns |
| §5 OLake slot owned by the reconciliation; OLake's start-up check | supported (real OLake) | — |
| §5 `pg_hba` scoping; slot invalidation at `max_slot_wal_keep_size`; rebuilding `analytics-cnpg` | partial | — |
| §6 `oidc~<sub>` impersonation, only by application backends | supported (Trino's impersonation rules; emulator OIDC) | Queries run as the verified user |
| §6 Permission contract, Managed Access off, baseline grants | supported (real Lakekeeper and OpenFGA) | Reconciler grants, `_inputs` views, executor `_staging` |
| §6 `SECURITY DEFINER` refused, `SECURITY INVOKER` checked as caller | supported | Curated and `_inputs` views |
| §6 Procedures, file import and functions refused; the executor operation policy | supported (real OPA policy) | The executor is limited to `_staging`, `CREATE OR REPLACE TABLE … AS SELECT`, `MERGE`, `DELETE` |
| §7 Query limits, resource groups, no caller overrides | supported (real Trino resource groups) | Session limits and project tags set by the backend |
| §8 Query-event records with the client trace token | supported (Trino built-in `trino-http-event-listener` plugin (`event-listener.name=http`) with `log-created=true` and `log-completed=true`, sending JSON `QueryCreatedEvent`/`QueryCompletedEvent` containing `context.traceToken` to the emulator collector backed by `<stateDir>/lakehouse/query-events.jsonl`; not the in-memory `EventLog` ring). Retention is the application's declared resolution window plus margin, records survive Trino restarts, and only `reset`/`down` clear them | Recovering a query id by trace token (ADR-070 §10) |
| §8 OpenLineage to console | supported (supervisor log); delivery to Loki is partial | — |
| §8 Maintenance procedures under the maintenance identity | supported | Attributing commits by `trino_user` |
| §8 Snapshot retention minimum | supported | Snapshots pinned by `FOR VERSION AS OF` stay readable within the resolution window |
| §9 Capacity | partial (not measured) | — |
| §10 Retiring a source, deactivating, purging | supported, except retained WAL alerts (partial) | — |
| §11.13 CNPG backup and restore | not emulated | — |

`check-project` reports these rows, as it does for other capabilities.

## Acceptance

Run on a developer host and inside an agent sandbox, with `capabilities.lakehouse: true`.

**Platform (ADR-118 §11, the `supported` rows):**
1. `up` starts every component in order. `reset` restores a clean lakehouse. A second `up` with the same configuration is a no-op.
2. Re-running the reconciliation changes nothing. A concurrent run waits on the `Lease`. Injected drift is repaired and reported. Nothing in its logs or status contains a credential.
3. The projection and `_raw` contain only allowlisted columns. Inserts, updates and deletes replicate, and truncate isn't published. OLake refuses to start without its slot and publication.
4. The executor reads `_raw`; users and the reconciler can't write it. The reconciler can't create a Project or Warehouse, or change grants at the `tenants` root, the Warehouse, the Project or `_raw`. Application principals are refused procedures, table functions and function creation.
5. Lakekeeper refuses `SECURITY DEFINER`. An `INVOKER` view denies an unauthorized `oidc~<sub>`.
6. A caller can't change the impersonated user, session limits or resource-group tags.
7. A query-event record with its trace token survives a Trino restart.
8. **Missing prerequisites:** with no JVM, a source without `wal_level=logical`, or an artifact whose checksum doesn't match, `up` refuses with the named cause, and `check-project` reports `unsupported`.

**Waypoint end-to-end (ADR-070, ADR-073), live in the browser through Waypoint on `dev:emu`:**
9. Activating a business release whose definition declares a data product makes Waypoint's reconciler:
   - create the project's namespaces under `tenants`;
   - create its `_inputs` `SECURITY INVOKER` views and grants;
   - leave the release's plan recorded.
10. An operation:
    - builds its input manifest;
    - pins every base table with `FOR VERSION AS OF`;
    - passes Trino's `EXPLAIN (TYPE IO)` gate;
    - writes its `_staging` table, commits with `MERGE`, and records the manifest and resulting snapshot ids.

    A statement whose IO plan reads outside the manifest is refused.
11. An ADR-073 experiment is inspected from snapshots: the same measurement read twice, across a later commit, returns the same value.

## Out of scope

- Production-scale performance.
- Hetzner Object Storage specifics.
- Multi-instance `analytics-cnpg`.
- CNPG backup and restore.
- Kernel-level network enforcement. These stay with `kakt local` and cluster acceptance (ADR-118 §11).

## Open items, decided before the build

Decided (2026-12-04):
- **S3:** `versitygw` `v1.11.0` (POSIX `--sidecar` + `--object-lock-mode flock`); macOS APFS S3/locking suite passed; Linux sandbox + Lakekeeper/Trino/OLake integration checks remain before final sign-off.
- **JDKs:** Adoptium Temurin `25.0.5+100000002.0.LTS` for Trino 484 (`air.java.version` 25.0.1); Adoptium Temurin `17.0.21+100000002` for OLake 1.2.2 (`maven.compiler.release=17`, `eclipse-temurin:17-jre-noble`); each pinned separately.
- **Query events:** Trino 484 built-in `trino-http-event-listener` (`event-listener.name=http`, `log-created=true`, `log-completed=true`), preserving `QueryContext.traceToken` in JSON POSTs to `<stateDir>/lakehouse/query-events.jsonl`; retention as in the fidelity table.

### Artifact pins (verified 2026-12-04)

| Artifact | Platform | Version / Asset | SHA-256 |
|---|---|---|---|
| `trino-server` | all (JVM) | `484` / `trino-server-484.tar.gz` | `4b2d05f2e52fcc156b2f137cabc886353e5dde782d12bf71e290ffc13463b81a` |
| `olake-source` | source | `v1.2.2` (`4a8fd2432e89a13d743d08a4934ba3d9ddd8a59a`) | `fca9ed6739ca115fedf9d494361a3b7d99cee325e9efd45394acca5a5a033d8f` |
| `go-toolchain` | darwin/arm64 | `go1.26.11` / `go1.26.11.darwin-arm64.tar.gz` | `e3a42e67a7a8acf450ebada2b074c7ca863000ca514907b7185b45e8f5cdff57` |
| `go-toolchain` | darwin/amd64 | `go1.26.11` / `go1.26.11.darwin-amd64.tar.gz` | `394baae971332f2bc783d6e2004ae57101479bd3b06ed8209a3fe3570d4ce498` |
| `go-toolchain` | linux/arm64 | `go1.26.11` / `go1.26.11.linux-arm64.tar.gz` | `6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e` |
| `go-toolchain` | linux/amd64 | `go1.26.11` / `go1.26.11.linux-amd64.tar.gz` | `9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec` |
| `apache-maven` | all (JVM) | `3.9.9` / `apache-maven-3.9.9-bin.tar.gz` | `7a9cdf674fc1703d6382f5f330b3d110ea1b512b51f1652846d9e4e8a588d766` |
| `lakekeeper` | darwin/arm64 | `v0.15.1` / `lakekeeper-aarch64-apple-darwin.tar.gz` | `6c034d4511c682723a35565016e2a4d20838353d614c1e32f88b24d81e4ff044` |
| `lakekeeper` | linux/arm64 | `v0.15.1` / `lakekeeper-aarch64-unknown-linux-gnu.tar.gz` | `75ae321291e114ef3a11bc5b67e3899c38051b648d6b26994477aa16b14a81e6` |
| `lakekeeper` | linux/amd64 | `v0.15.1` / `lakekeeper-x86_64-unknown-linux-gnu.tar.gz` | `450da6b37afce87a6e40ee94467def0664b5e879f5a8a2296b43c5a3e1796c33` |
| `versitygw` | darwin/arm64 | `v1.11.0` / `versitygw_v1.11.0_Darwin_arm64.tar.gz` | `678555913e0eb574f38d1daef36fcc584392e9ae2bb966ee6d3d6bbab1e14c31` |
| `versitygw` | darwin/amd64 | `v1.11.0` / `versitygw_v1.11.0_Darwin_x86_64.tar.gz` | `1a2b405a3c2e4d771510d528c2b1ea364d382b2afe1e3b08f0295a16613a6674` |
| `versitygw` | linux/arm64 | `v1.11.0` / `versitygw_v1.11.0_Linux_arm64.tar.gz` | `8bd88019511c288de3ce2e5f0efb86f4092a98f7067371a1a8fa461ec0cc161b` |
| `versitygw` | linux/amd64 | `v1.11.0` / `versitygw_v1.11.0_Linux_x86_64.tar.gz` | `1f075c9dc92fef232f5b3c7465711ddc5e1b062b2b6df4a3bd246a4be5b35b52` |
| Temurin JDK 25 | darwin/arm64 | `25.0.5+100000002.0.LTS` / `OpenJDK25U-jdk_aarch64_mac_hotspot_25.0.5.1_2.tar.gz` | `248353ea41be39d5d2c1c67c7ce0ae4d1668966aacd0c5308464bc1be42f677b` |
| Temurin JDK 25 | darwin/amd64 | `25.0.5+100000002.0.LTS` / `OpenJDK25U-jdk_x64_mac_hotspot_25.0.5.1_2.tar.gz` | `b4b96fb7b9babd1b4faab1238e1835d0d7dd77b0690d220643c749a9ac00db36` |
| Temurin JDK 25 | linux/arm64 | `25.0.5+100000002.0.LTS` / `OpenJDK25U-jdk_aarch64_linux_hotspot_25.0.5.1_2.tar.gz` | `c37879e0d08eeb1baa69fcbb7758cd455b7b1c0ceab1e2a136ccb1713c530984` |
| Temurin JDK 25 | linux/amd64 | `25.0.5+100000002.0.LTS` / `OpenJDK25U-jdk_x64_linux_hotspot_25.0.5.1_2.tar.gz` | `760f91b22c3efc9bd1b64ff950598231be82928cc807e30691a0e7a2995a62c0` |
| Temurin JDK 17 | darwin/arm64 | `17.0.21+100000002` / `OpenJDK17U-jdk_aarch64_mac_hotspot_17.0.21.1_2.tar.gz` | `2a88ccb044a8fb00957be93245da6357c11b55717511509d147cbcc5d93b2109` |
| Temurin JDK 17 | darwin/amd64 | `17.0.21+100000002` / `OpenJDK17U-jdk_x64_mac_hotspot_17.0.21.1_2.tar.gz` | `63a1469b52a8063a9f70e539f815093f3a33ef71e6f901b5f43545dbe4e72858` |
| Temurin JDK 17 | linux/arm64 | `17.0.21+100000002` / `OpenJDK17U-jdk_aarch64_linux_hotspot_17.0.21.1_2.tar.gz` | `1d808f4b558e9de63d8ba3ead21ffc8b9de204894eff3c19d52c1480aa17cc58` |
| Temurin JDK 17 | linux/amd64 | `17.0.21+100000002` / `OpenJDK17U-jdk_x64_linux_hotspot_17.0.21.1_2.tar.gz` | `0b0ac5eab6db6abaec68c9913bcddb31321e5da411c45073d520d9c125e6f7b4` |

Built from pinned source (`4a8fd2432e89a13d743d08a4934ba3d9ddd8a59a`) with `go1.26.11`, `apache-maven-3.9.9`, and Temurin `17.0.21+100000002` (`destination/iceberg/olake-iceberg-java-writer/pom.xml` `<maven.compiler.release>17</maven.compiler.release>`), producing non-SNAPSHOT `olake-iceberg-java-writer-1.2.2.jar`.
