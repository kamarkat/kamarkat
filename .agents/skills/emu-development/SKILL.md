---
name: emu-development
description: Build, debug, and enhance `kakt emu` (Agent Sandbox Mode) — `internal/emulator/`, `internal/platform/`, `cmd/kakt/emu.go`, and shared reconciler binaries (`cmd/lakehouse-reconciler/`) — without breaking production parity, security invariants, offline caching, or cross-platform determinism. Use whenever adding or modifying emulator capabilities, platform service supervision, pinned artifacts, `envtest` CRDs/webhooks, `PodRunner`/`NetworkPolicyGuard`, OIDC/OPA/OpenFGA wiring, CNPG emulation, or `kakt emu` CLI subcommands.
---

# Emulator Development (`kakt emu` — Agent Sandbox Mode)

`kakt emu` runs **Agent Sandbox Mode** (ADR-119): a Dockerless single-process local platform emulator that boots real `kube-apiserver` + `etcd` (`envtest`), real Kamarkat Go reconcilers, RS256 OIDC, AgentGateway routing, userspace HTTP/CONNECT egress proxies, and supervised upstream platform binaries (`versitygw`, Lakekeeper, Trino, OLake, Postgres OpenFGA) on ephemeral loopback ports.

It is **not** a hollow HTTP mock, and it is **not** a fork of production platform logic. Every shortcut taken "just to make the emulator green" hides bugs until production deploy or fractures ownership between `internal/emulator/` and `internal/platform/`.

Before editing code, read `references/architecture-and-boundaries.md`, `references/resource-requirements.md`, and `references/traps.md`.

---

## Skill Boundaries (Do Not Conflate or Mirror)

Kamarkat carries separate skills for **platform contributors** vs **product/app teams**. They serve distinct purposes — **never treat them as mirrors or try to keep them in sync**:

| Skill | Audience & Purpose | Rule |
| :--- | :--- | :--- |
| `.agents/skills/emu-development/` *(this skill)* | **Platform team** building, debugging, and releasing `kakt emu` (`internal/emulator/`, `internal/platform/`, `cmd/kakt/`) | Platform architecture, reconciler ownership, build/embed/release mechanics, test tiers, and emulator contributor traps. |
| `internal/emulator/skilldata/kakt-emulator/` | **Product / app teams** consuming `kakt emu` in consumer repos (embedded into `kakt` for `kakt emu install-skill`) | Only app-facing configuration (`kamarkat-emu.yaml`), `KUBECONFIG`/TLS/proxy wiring, sandbox sizing, and troubleshooting. **Never** put `kamarkat` repo build, test, or release internals here; update only when a consumer-facing contract changes. |
| `.agents/skills/local-development/` | **Platform team** building `kakt local` (Cluster Parity Mode: Kind + CAPI + Argo CD) | Kind/Docker VM development; separate runtime model from host-process `kakt emu`. |

---

## Core Principles (Non-Negotiable Ground Assumptions)

### 1. Shared platform code runs identically in emulator and production
Reconciliation, idempotence checks, schema/namespace setup, lease locking, and drift repair belong in **`internal/platform/<capability>/`**, never trapped inside `internal/emulator/`.
- Production Jobs (`cmd/lakehouse-reconciler/main.go`) and the emulator (`internal/emulator/lakehouse_reconciler.go`) execute the **exact same Go reconciler package** (`internal/platform/lakehouse/`).
- Never implement a parallel "emulator-only" reconciler that fakes or drifts from what the cluster Job executes.

### 2. Real binaries and real protocols — never lookalikes or bypasses
- **Kubernetes**: Real `kube-apiserver` + `etcd` via `envtest` (`StartEnvtest` in `internal/emulator/apiserver.go`) with upstream CRD schemas, `ValidatingAdmissionPolicy`, and unmodified `EphemeralJob`/`PreviewAccess` controllers — never a hand-rolled JSON mock API.
- **Supervised capabilities**: Run upstream releases (or pinned source builds) behind real HTTP/REST/SQL/gRPC/replication protocols (`versitygw`, Lakekeeper + Postgres-backed OpenFGA, Trino + OPA bridge + HTTP query-event collector, source-built OLake, PostgreSQL 18 logical replication). Unenabled capabilities fail closed (`501 Not Implemented`).
- **Missing prerequisites refuse to start**: Both `kakt emu check-project` and `kakt emu up` call the **same** prerequisite validator (`CheckLakehousePrerequisites`). Never fall back to a lookalike component or cross-version JVM (`--add-opens`) when an upstream-supported runtime or database requirement is unmet.

### 3. Strict version, source, and checksum pinning (fail closed)
- Every upstream archive and source tarball is pinned by version/commit and SHA-256 checksum inside `internal/emulator/lakehouse_artifacts.go` (mirroring `internal/kakt-cli/binaries/`).
- Developers may override **mirror URLs or local tarball paths** via `lakehouse.artifactMirrors`, but **never checksums**. Every downloaded or mirrored file must pass the embedded SHA-256 pin before use.
- **Build source dependencies with pinned toolchains and clean release artifacts**: OLake `v1.2.2` compiles from pinned commit + tarball SHA-256 using pinned Go, Apache Maven, and Temurin JDK 17 (per upstream `pom.xml`), stripping `0.0.1-SNAPSHOT` so zero `SNAPSHOT` JARs are shipped or trusted.
- **Each component uses the runtime its upstream supports**: Pin separate JDK majors when components differ (e.g., Java 25 for Trino 484, Java 17 for OLake `v1.2.2`).

### 4. Cache-first everywhere; `up` validates offline, `fetch` downloads once
- **Every tool resolver checks cache first**: `envtest` (`ResolveEnvtestAssets` -> `EnvtestManager`), `kakt` helper tools (`internal/kakt-cli/binaries/`), and lakehouse artifacts (`archives/`, `unpacked/<id>-<ver>{,.sha256}`, `built/<bundle>{,.stamp}`) must skip network calls whenever verified cached bits match on disk.
- **`kakt emu up` does not download runtime artifacts**: It validates the shared cache (outside per-instance state directories) and fails fast with actionable instructions (`kakt emu fetch <cap>`) when anything is missing or corrupted.
- Preserve the shared artifact/build cache across `kakt emu down` and `/__emu/reset`.

### 5. Real TLS, real auth, and redacted diagnostics
- Per-instance ephemeral ECDSA Root CA + wildcard leaf certs (`ca.crt`, `ca-bundle.crt`) plus PKCS12 JVM truststores (`cacerts.p12`) generated from the pinned JDK's `cacerts` + instance CA. Never disable TLS certificate validation in Go, HTTP clients, or Java flags.
- Pass secrets through `0600` credential files in instance state — **never** secret environment variables (such as `ROOT_SECRET_ACCESS_KEY` or raw `POSTGRES_URL`s with passwords).
- Wrap returned errors and logs in `RedactSecrets` / `RedactErr` so credentials never leak on failure paths.

### 6. Clean lifecycle ownership, isolation, and zero leaked state
- **All listeners bind `127.0.0.1:0`**: Parallel worktrees and concurrent tests must never collide on fixed ports or shared global state dirs.
- **Database isolation across parallel instances**: Services sharing consumer PostgreSQL servers (e.g., Lakekeeper, OLake, Lakekeeper's OpenFGA, CNPG publications/subscriptions/slots) must namespace every DB, slot, publication, and subscription with the instance ID (`lh_<id>_*`), requiring only `CREATEDB` and `REPLICATION` (plus `pg_create_subscription` on analytics).
- **Graceful teardown must outlast child cleanup**: `StopProcess` (`kakt emu down`) must signal `desc.PID` directly so `emu.Stop()` completes ordered process shutdown and drops every instance database/slot/publication **before** removing the descriptor or falling back to `SIGKILL` on `-pgid`.

### 7. Respect Go module, CRD, and tenant-identifier boundaries
- `module_boundaries_test.go` (`internal/platform/module_boundaries_test.go`) enforces that `internal/emulator` and root packages import **only** `operators/<op>/api/...` or `operators/<op>/pkg/...` (never internal operator reconcilers) and `go.mod` files contain no local `replace` or intra-repo module `require`.
- Never hand-copy upstream CRDs (`cnpg_crds.go`): derive or embed them from the exact pinned upstream chart/version.
- Never place tenant or product names (such as consumer app names) inside `internal/`, `cmd/`, or `manifests/` (ADR-047); preflight `99-tenant-identifiers.sh` rejects them.
- Keep consumer-facing docs in `internal/emulator/skilldata/kakt-emulator/` scoped purely to product/app usage; update them only when an actual consumer contract (flags, config schema, endpoints, prerequisites, or sandbox runtime behaviour) changes — never mirror platform internals from this skill into `skilldata/`.

---

## Development Workflow

Follow this sequence for any emulator enhancement or bugfix:

1. **Place code in the right layer before writing a line:**
   - **Shared cluster/platform logic** (reconcilers, Postgres slot/publication management, secret redaction): `internal/platform/<cap>/` + thin Job binary under `cmd/<tool>/`, called by a small wrapper in `internal/emulator/`.
   - **Daemon & Kubernetes substrate**: `internal/emulator/{apiserver,emulator,instance,podrunner,netproxy,oidc,gateway,openfga,ports}.go`.
   - **Supervised capability runtime**: `internal/emulator/<cap>_*.go` (pins/fetch, prereqs, truststore, supervisor, OPA/policy, events, CNPG).
   - **CLI & preflight parity**: `cmd/kakt/emu.go` + `internal/emulator/checkproject.go`.
2. **Verify upstream mechanics directly before coding against them:**
   - Inspect the exact pinned chart, `pom.xml`, REST endpoints, or JAR/binary flags (`javap`, `helm template`, upstream source) rather than guessing property names, query parameter casing, or HTTP status codes.
3. **Wire readiness to real functional probes, not just listening sockets:**
   - A JVM/HTTP server binding its port or returning `200 /v1/info` does not mean internal workers, informers, or catalogs are ready to serve requests. Probe a real functional endpoint before returning from `Start()`.
4. **Verify on BOTH `darwin/arm64` and `linux/arm64` (containers):**
   - Subtle differences in `/usr/libexec/java_home`, loopback interface routing (`node.internal-address=127.0.0.1`), `cp -a` overlay speed, container CPU contention during `envtest` startup, and plugin initialization timing only surface when running both platforms against real dependencies.
5. **Generate embeds and run the appropriate verification tier (CI `pr-validate.yaml` does NOT run `./internal/emulator/...`):**
   - `internal/platform/embedded/{manifests,scripts,_operators}` is git-ignored build output. Raw `go build` / `go test` fails on a fresh checkout — or silently compiles stale embedded assets — unless `./scripts/package/embed-platform-assets.sh` (`make embed` / `make build`) runs first.
   ```bash
   # Tier 1: Fast gate (~15-35s, no PG 18 required) — embeds, CLI, module boundaries, non-lakehouse emulator tests
   make build
   go test -count=1 ./internal/platform/... ./cmd/kakt/...
   go test -count=1 ./internal/emulator -run '^(TestEmulatorEndToEndAgentSandboxMode|TestInstallSkillNamedBundle|TestPodProxyAllowsOwnLocalPortsAndBlocksOthers|TestPodRunnerConcurrentPodLocalSidecarPortsAndProxy|TestCNPGReplicationCRDsLoadedAndRegistered|TestEmulatorOpenFGAIntegration|TestFindAvailablePortStepsPastBusyPort|TestResolveNamedPortsDisjointAcrossConcurrentRequests|TestDetectWorktreeName|TestResolveEnvtestAssetsKubebuilderOverride)$'
   ./scripts/validate/preflight/99-tenant-identifiers.sh

   # Tier 2: Full lakehouse + cross-OS gate (required when touching lakehouse, PG, Trino, OLake, OpenFGA, or CNPG)
   # Run against two PostgreSQL >= 18 servers (wal_level=logical) on BOTH darwin/arm64 and linux/arm64
   go test -timeout 20m -count=1 -v ./internal/emulator/...
   ```
6. **Know how `kakt emu` binaries actually ship locally vs to users:**
   - **Local workstation:** `make build` writes `./bin/kakt`. Note that `Makefile`'s `install` target currently references unset `$(BINARY_NAME)` (while defining `KAKT_BINARY=kakt`), so test `./bin/kakt` directly or copy `bin/kakt` to `/usr/local/bin/kakt` (or pass `make install BINARY_NAME=kakt`).
   - **Customer / Homebrew CLI binaries (`release` skill):** `kakt release publish` (`-rc.N`) publishes OCI charts **only** and uploads **no CLI binaries**. Updated `kakt emu` binaries only ship via a **stable** release (`kakt release publish --stable --version X.Y.Z` on clean committed `main` → `.github/workflows/publish-platform-charts.yml` → `scripts/package/build-cli.sh`). If `skilldata/kakt-emulator/` changed for a consumer contract update, consumers pick it up after running `kakt emu install-skill` with the updated `kakt`.

---

## Anti-Patterns vs Required Patterns

| Anti-Pattern | Required Pattern | Why |
| :--- | :--- | :--- |
| Implementing reconciliation or drift repair only inside `internal/emulator/` | Put reconciliation in `internal/platform/<cap>/`; wrap it in both `cmd/<reconciler>/` and `internal/emulator/` | Emulator and production Jobs must execute identical logic |
| Allowing developer config to override SHA-256 checksums (`artifactChecksums`) | Allow `artifactMirrors` URL/path overrides only; verify every byte against embedded SHA-256 pins | Prevents silently running unverified or drifted upstream binaries |
| Shipping `*-SNAPSHOT.jar` from upstream Maven builds or forcing Java 25 with `--add-opens` | Strip `-SNAPSHOT` cleanly; pin each upstream-supported JDK major separately (citation in code/ADR) | Avoids unsupported JVM flags and mutable snapshot builds |
| Sharing an in-memory OpenFGA across isolated capabilities or leaving DBs behind on `down` | Provision dedicated `lh_<id>_fga` alongside `lh_<id>_lk`; tear down cleanly within generous `StopProcess` timeout | Prevents cross-capability auth leakage and stale Postgres DBs |
| Checking only `/v1/info` `200` or `/ui/api/stats` for Trino readiness | Decode `/v1/info` with `Starting` defaulted `true` AND execute a real `SELECT 1` `/v1/statement` probe | Eliminates transient `SERVER_STARTING_UP` failures on first client query |
| Sending `SIGTERM` to `-pgid` and `SIGKILL` after 5s on `kakt emu down` | Signal `desc.PID`, run `emu.Stop()` (closing supervisors + dropping DBs), then remove descriptor (30s timeout for lakehouse) | Ensures child processes & PG DBs/slots are cleanly dropped on `down` |
| Loading all ~55 unused Trino connector plugins in `trino-server` | Symlink only required plugins into per-instance `trino-plugins/` and set `plugin.dir` | Cuts container JVM startup from >180s to ~5s within capped heaps |
| Importing `operators/<op>/internal/...` from `internal/emulator` | Import only `operators/<op>/api/...` or `operators/<op>/pkg/...` (verified by `module_boundaries_test.go`) | Preserves controller encapsulation |
| Using `sed` / `trino-cli` or disabling TLS verification (`--insecure`, trusting all certs) | Talk HTTP/REST directly; wire `ca-bundle.crt` + PKCS12 truststores everywhere | Keeps security parity and drops unused dependencies |

---

## References

| File | When to read |
| :--- | :--- |
| `references/architecture-and-boundaries.md` | Package ownership map, supervisor start/stop order, cache vs instance layout, cross-platform Linux + macOS PG 18 verification setup |
| `references/resource-requirements.md` | Machine CPU/RAM/disk budgets, measured RSS/cache numbers, and contributor build/test headroom |
| `references/traps.md` | Concrete failure catalogue from building `kakt emu` (Trino `SERVER_STARTING_UP`, plugin bloat, `StopProcess` `SIGKILL` DB leaks, Lakekeeper `returnUuids`/warehouse refs, CNPG status schema, `envtest` informer races) |

---

## Standards

- Never invent mocks for subsystems governed by real controllers or upstream releases.
- Never claim cross-platform compatibility without live runs on both macOS and Linux containers (and verify `0` leaked DBs/processes after `down`).
- Keep secrets in `0600` files, never env vars, CLI output, or error strings (`RedactSecrets`).
- Keep `emu-development/` (`platform` audience) and `skilldata/kakt-emulator/` (`product/app` audience) strictly separated by purpose; never leave stale platform notes in `references/` or leak platform internals into `skilldata/`.
