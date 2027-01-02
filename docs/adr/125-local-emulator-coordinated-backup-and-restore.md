# ADR-125: Coordinated Backup and Restore for the Local Emulator

**Date:** 2026-12-19
**Status:** Proposed
**Relates to:** ADR-039 (Platform Ownership Model), ADR-040 (Day-0 vs Day-1 Lifecycle Boundary), ADR-043 (Control Plane Authority Model), ADR-119 (Local Platform Emulator in Agent Sandbox Mode), ADR-120 (A Tenant Application Declares Its Databases), ADR-124 (Local Emulator Linux VM Runtime on Lima with a k3s Cluster Substrate)

## Context

The local emulator (`kakt emu`, ADR-119) and its Linux VM runtime (`kakt vm`, ADR-124) persist durable application state across multiple storage engines under `<stateDir>`:

- **PostgreSQL (`<stateDir>/postgres/`):** A multi-database, multi-role transactional cluster holding platform and declared application databases (ADR-120).
- **VersityGW POSIX object storage (`<stateDir>/s3/`):** S3 buckets, objects, and multipart state colocated on a single persistent filesystem under `data/`, `--sidecar` (`sidecar/`), and `--versioning-dir` (`versions/`), alongside `<stateDir>/s3/secrets/` containing only regeneratable local access keys (`access-key`, `secret-key`, `credentials`).
- **Emulator-managed durable state:** `<stateDir>/state/` (`openfga.json`, `lakehouse-openfga.json`, `gateway.json`, `modelsets.json`), `<stateDir>/workspaces/`, and `<stateDir>/github/` (when `capabilities.github` is enabled).
- **Published artefacts and Kubernetes state:** `<stateDir>/oci/` (packs and images pushed to the local registry), `<stateDir>/npm/` (locally published packages), `<stateDir>/analytics/` (published models), `<stateDir>/kagent/` (agent sessions), and `<stateDir>/etcd/` (Kubernetes objects such as agent definitions and Secrets, on `substrate: envtest`).
- **Metrics history (`<stateDir>/observability/store/`):** application metrics behind project insights, when `capabilities.observability` is enabled.

Existing local disk checkpoints (`kakt emu snapshot save|restore`) copy `PGDATA` and S3 directories for same-host rollback, but desktop consumers require portable, incremental, client-side encrypted backups that can restore onto a fresh machine without requiring matching physical `PGDATA` layouts or exposing plaintext data to untrusted cloud storage.

Because PostgreSQL stores metadata referencing objects in VersityGW, backing up or restoring the two stores independently leaves dangling references. At the same time, PostgreSQL's native backup tools cannot capture VersityGW's POSIX filesystem structures, and copying a live `PGDATA` directory without database-aware capture is unsafe.

## Decision

### 1. Quiescence boundary and one coordinated recovery point

The emulator exposes one coordinated backup and restore lifecycle (`kakt emu backup export` and `kakt emu backup restore`) rather than separate backup products or schedules for PostgreSQL and object storage.

- **Application-wide write barrier:** Before capture begins, `kakt emu` establishes a write barrier covering **all application-originated durable mutations** to both PostgreSQL and VersityGW—including HTTP/SDK requests, background jobs, controllers, and asynchronous workers. The barrier rejects or pauses new writes and waits for all in-flight durable writes to drain before capture starts.
- **PostgreSQL remains running during capture:** The quiescence barrier applies to application writers, not to PostgreSQL itself. PostgreSQL stays online while `pg_dumpall` and `pg_dump` execute.
- **Barrier duration:** The barrier remains held through `persistRuntimeState` (flushing in-memory OpenFGA/gateway state), PostgreSQL logical capture, and filesystem capture until the **local Restic snapshot commits**. Application writes resume immediately after the local snapshot commits; remote transfer never extends the quiescence window.

### 2. PostgreSQL logical capture and portability inventory

Because `pg_dumpall --globals-only` captures cluster-wide roles/tablespaces and `pg_dump -Fc` captures each database independently without cross-database snapshot synchronization, the application-wide write barrier is what makes the combined recovery point coherent.

- **Capture:**
  - Capture global roles and tablespaces with `pg_dumpall --globals-only`.
  - Dynamically discover all non-template databases (`SELECT datname FROM pg_database WHERE NOT datistemplate`) rather than hardcoding a fixed database inventory, and dump each with `pg_dump -Fc`.
  - Write a PostgreSQL inventory (`pg-inventory.json`) recording the exact server-reported `server_version` and `server_version_num` (never a synthesized version string), each database's name, owner, encoding, locale (`LC_COLLATE`, `LC_CTYPE`), installed extension names and versions, and any tablespace definitions or non-default tablespace dependencies.
- **Restore portability contract:**
  - On restore, validate `pg-inventory.json` against the target PostgreSQL cluster before restoring data.
  - Missing extensions in the fresh target cluster fail the restore with an explicit incompatibility error rather than skipping silently.
  - Non-default tablespace dependencies fail restore unless explicitly remapped or satisfied on the target host.

### 3. Complete `<stateDir>` durable-state inventory

Every path under `<stateDir>` is explicitly classified so restore neither loses uncaptured durable state nor carries stale runtime artifacts across machines. Durable means what an instance keeps across `kakt emu down` and `kakt emu up`:

- **Durable (backed up and restored):**
  - PostgreSQL logical capture (`globals.sql`, per-database `*.dump`, `pg-inventory.json`)
  - `<stateDir>/s3/data/`, `<stateDir>/s3/sidecar/`, `<stateDir>/s3/versions/`
  - `<stateDir>/state/openfga.json`, `<stateDir>/state/lakehouse-openfga.json`, `<stateDir>/state/gateway.json`, `<stateDir>/state/modelsets.json`, `<stateDir>/state/modes.json`
  - `<stateDir>/state/ports.json` (stored agent definitions name platform endpoints by port, so a restored instance prefers the same ports)
  - `<stateDir>/workspaces/`
  - `<stateDir>/github/` (when `capabilities.github` is enabled), without its `tokens/`, `shims/` and `work/`
  - `<stateDir>/gitea/data/` (when `capabilities.gitea` is enabled), copied while Gitea is suspended. It includes the key its database encrypts values with
  - `<stateDir>/oci/` and `<stateDir>/npm/`
  - `<stateDir>/analytics/`, without its `cube-app/`, `cubestore/`, `tokens/` and `work/`
  - `<stateDir>/kagent/ateapi/` and `<stateDir>/kagent/secrets/` (agent sessions and the identities they are bound to), without each session's temporary folder (`actors/*/*/rootfs/scratch`) and the regenerated `golden/*/rootfs`
  - `<stateDir>/etcd/` (`substrate: envtest`), copied while etcd is briefly suspended so the copy is one etcd can recover from. On `substrate: k3s` the Kubernetes datastore belongs to k3s and is not under `<stateDir>`.
  - `<stateDir>/observability/store/`, without its `cache/`, `snapshots/`, `tmp/` and lock files. The store keeps its data across restarts for the platform's default 15 days (ADR-078). Before capture it writes in-memory samples to disk and is suspended until the local snapshot commits. ADR-078's decision not to back up metrics applies to clusters, not to the emulator, which holds the only copy of a desktop user's history.
- **Marked by a workload (excluded from backup, not restored):** the contents of any folder holding a `CACHEDIR.TAG` file with the standard signature. A workload marks its own folders; the platform names none of them.
- **Regeneratable (excluded from backup; recreated before workloads start):**
  - `<stateDir>/s3/secrets/` (`StartS3` regenerates fresh keys and re-wires every consumer secret before application workloads start)
  - `<stateDir>/gitea/secrets/` and `<stateDir>/gitea/conf/` (access tokens and the administrator's password are issued again after a restore)
  - `<stateDir>/pki/`, `<stateDir>/kubeconfig`, `<stateDir>/k3s-kagent-secrets/`, `<stateDir>/state/openfga.token`, `<stateDir>/instance.json`
- **Ephemeral runtime state (excluded from backup and not restored):**
  - `<stateDir>/postgres/` physical `PGDATA` (rebuilt cleanly via `initdb` and `pg_restore --create`)
  - `<stateDir>/logs/`, `<stateDir>/snapshots/` (same-host local checkpoints)

After the local snapshot commits, `kakt` reads back what it holds. If it holds any path excluded above, or anything in a folder marked `CACHEDIR.TAG`, the snapshot is removed and the backup fails before anything is copied to the remote.

### 4. Restic engine, pin, local repository lifecycle, and credential lifecycle

`kakt` pins and supervises a **released upstream `restic` CLI binary** (never a `-dev` build) with verified upstream provenance and SHA-256 checksums, cached offline like `versitygw` and `embedded-postgres`:

- **Single snapshot:** Both the PostgreSQL capture directory and the durable filesystem paths are committed into one Restic snapshot. `kakt` introduces no custom chunker, custom manifest format, or custom cryptographic protocol.
- **Host-managed local repository:** The local Restic repository lives in **host-managed persistent storage outside the VM's replaceable instance-state generation** (owned and passed explicitly by the desktop consumer, never placed inside `<stateDir>` and never chosen arbitrarily by `kakt`). This ensures VM recreation, guest OS updates, or staged restores cannot destroy the local backup repository.
- **Two-phase transfer via `restic copy`:** Local backup commits to the host-managed local Restic repository; remote transfer uses `restic copy` with Restic's `rclone` backend. Snapshot enumeration (`restic snapshots`) and restore (`restic restore`) operate through Restic rather than inspecting remote provider files directly. `kakt` contains no cloud-provider or OAuth logic.
- **Unified recovery secret:** Local and remote Restic repositories use one shared high-entropy recovery secret owned by the consumer (stored in the host OS keychain for unattended local/scheduled runs and entered by the user on fresh-machine recovery; never persisted in plaintext in the remote destination). Password rotation updates repository keys (`restic key`) on both local and remote repositories so existing snapshots remain recoverable.
- **Ephemeral `rclone` configuration:** Consumer-supplied `rclone` configuration reaches the supervised `restic` process only through an ephemeral `0600` file or descriptor outside `<stateDir>`, is redacted from all logs (`RedactSecrets`), and is never included in the backup snapshot.
- **OAuth lifecycle:** OAuth authorization, refresh-token storage, client-ID continuity, and reauthorization remain the consumer's responsibility (see Waypoint ADR-084).

### 5. Crash-safe, staged publication of restored state

`kakt emu backup restore` refuses a running instance unless `--restart` is given, which stops it, restores, and starts it again with the same configuration, also when the restore was refused. It never overwrites live instance state in place and never assumes a directory rename over a non-empty directory is atomic:

1. **Isolated staging:** Restore the Restic snapshot into a fresh, isolated generation directory outside the active instance directory.
2. **Clean database initialization:** Initialize a clean PostgreSQL cluster in staging, apply `globals.sql`, validate `pg-inventory.json`, and recreate/restore each database via `pg_restore --create`. Stop PostgreSQL cleanly before publication.
3. **Filesystem restore and validation:** Restore every durable path of §3, including `oci/` and `etcd/`, into staging, and validate both PostgreSQL and VersityGW completeness.
4. **Platform-supported crash-safe publication:** Activate the restored generation using a platform-supported crash-safe generation switch (for example, `fsync`-committed generation directories and an atomic active-generation pointer on the guest/host filesystem), keeping the previous instance state intact until the new generation is ready. On startup after interruption or power loss during publication, `kakt` deterministically resolves the committed generation and cleans up incomplete staging generations.
5. **Credential regeneration and service startup:** Regenerate `s3/secrets/` and runtime PKI/kubeconfig, then start application services only after publication is complete.

### 6. Verification contract

- `restic check` verifies repository structural integrity on schedule.
- `restic check --read-data` verifies stored packfile data at higher I/O cost and is scheduled separately rather than required on every incremental backup.
- Isolated restore tests validate full recovery into a clean emulator instance; a passing `restic check` alone is not treated as proof of application recoverability.

### 6a. Amendment (2026-12-25, Proposed): Git and release artifacts recover together

With Gitea as the default repository host (ADR-119 amendment 2026-12-25) and release artifacts in the platform
OCI registry (waypoint ADR-069 §5 amendment), a recovery point must hold a repository and the artifacts its
releases name, consistently.

- **Separate components, one transaction.** Gitea and the OCI registry are captured as two components of the
  one recovery point §1 defines, under its write barrier, each with its own consistency rule:
  - **Gitea:** suspended for its capture, so its database and repositories are copied at one moment (§3).
  - **OCI registry:** blobs are captured before the manifests that reference them, so every captured manifest
    has its blobs.
- **Restore order:** OCI blobs, then OCI manifests, then Gitea's data, then PostgreSQL, then services start.
- **Verification after restore,** before the instance reports ready:
  - every blob's content matches its digest;
  - every release the product's database records resolves to a manifest whose digest matches the record;
  - Gitea's repositories pass `git fsck`, and each repository's recorded host and credentials are present.
- **Credentials are issued again.** Deploy tokens and access tokens are not restored from the copy
  (`<stateDir>/gitea/secrets/` is excluded, §3); the credential lifecycle (ADR-126 §3) issues them again after
  restore, before the git proxy serves.
- **Excluded:** runner job environments and workspaces, and build caches. Only state needed to reproduce and
  recover the platform is captured.
- **Recovery readiness** is claimed only after an isolated restore test passes these checks (§6).

**Acceptance criteria**
1. A recovery point taken while a release is being pushed restores either with that release fully present or
   with it absent; never a manifest without its blobs.
2. After restore, every recorded release resolves by digest, and an altered blob is detected.
3. After restore, the git proxy serves fetches only once credentials are issued again.

### 7. Alternatives Considered

- **Replacing PostgreSQL with PGlite:** Rejected. `kakt emu` requires concurrent multi-language TCP clients, multi-role/multi-DB isolation, and `wal_level=logical` for lakehouse capabilities.
- **Physical PostgreSQL backup (`pg_basebackup`):** Rejected for consumer fresh-machine portability across hosts and builds.
- **Custom chunking and encryption manifest in `kakt`:** Rejected. Duplicates Restic's native repository, deduplication, and encryption guarantees.
- **In-place restore or unguarded directory rename:** Rejected. Risks mixed old/new PostgreSQL and S3 state on crash or power loss.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Local Restic repository and snapshots | Local Restic repository directory | `kakt emu backup` | `restic` CLI | `kakt emu backup`, `restic copy` | Day-1+ |
| PostgreSQL logical capture (`globals.sql`, `*.dump`, `pg-inventory.json`) | Capture payload inside Restic snapshot | `kakt emu backup` | `pg_dumpall`, `pg_dump`, `pg_restore` | `kakt emu backup restore` | Day-1+ |
| Durable emulator state (the §3 durable paths other than PostgreSQL, including `oci/` and `etcd/`) | Active instance generation directory | `kakt emu` | `kakt emu backup` | `versitygw`, `kakt emu` | Day-1+ |
| Regeneratable runtime credentials (`s3/secrets/`, `pki/`, `kubeconfig`) | Excluded from backup; generated on active instance | `kakt emu` (`StartS3`, PKI) | `kakt emu` startup | `versitygw`, platform/app secrets | Day-1+ |

## Consequences

### Positive

- One coordinated recovery point across PostgreSQL, VersityGW, and durable emulator state without dangling object references.
- Deduplicated, encrypted, incremental backups using a released upstream Restic binary without custom cryptography or chunking code in `kakt`.
- Application write quiescence is bounded to local capture rather than remote cloud upload duration.
- Crash-safe generation publication prevents partial or interrupted restores from corrupting an existing working instance.

### Negative

- Adds a pinned released `restic` binary (and `rclone` when remote `restic copy` is used) to the emulator's cached/packaged toolchain.
- Requires an explicit write-quiescence barrier across all supervised writers during local capture.
- VersityGW `--sidecar` and `--versioning-dir` remain upstream-experimental features; backing them up consistently does not change their upstream maturity status.

## Impact

- Adds `kakt emu backup export` and `kakt emu backup restore` (and corresponding `kakt vm` pass-through / control endpoints) to `cmd/kakt/` and `internal/emulator/`.
- Exposes `Backup() BackupProvider` on `environment.Environment` (`internal/platform/environment/`) so every target (`TargetEnvtest`, `TargetK3s`, `TargetCloud`) shares one compile-time backup contract while varying implementation per environment.
- Pins a released `restic` version in `internal/emulator/` alongside existing SHA-256-pinned binaries (`versitygw`, `embedded-postgres`).
- Leaves existing local checkpointing (`kakt emu snapshot save|restore`) intact for same-host rollback.

## References

- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-043: Control Plane Authority Model
- ADR-078: The Observability Capability
- ADR-119: Local Platform Emulator in Agent Sandbox Mode
- ADR-120: A Tenant Application Declares Its Databases
- ADR-124: Local Emulator Linux VM Runtime on Lima with a k3s Cluster Substrate
