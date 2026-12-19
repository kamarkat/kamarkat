# Development Workflow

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
   - **Local workstation:** `make build` writes `./bin/kakt`. Note that `Makefile`'s `install` target currently references unset `$(BINARY_NAME)` (while defining `KAKT_BINARY=kakt`) and copies to `/usr/local/bin/`, whereas `PATH` often resolves `kakt` to `~/.local/bin/kakt`. Test `./bin/kakt` directly or atomically replace the active binary (`TARGET=$(command -v kakt) && cp bin/kakt "$TARGET.tmp" && mv "$TARGET.tmp" "$TARGET"`).
   - **Customer / Homebrew CLI binaries (`release` skill):** `kakt release publish` (`-rc.N`) publishes OCI charts **only** and uploads **no CLI binaries**. Updated `kakt emu` binaries only ship via a **stable** release (`kakt release publish --stable --version X.Y.Z` on clean committed `main` → `.github/workflows/publish-platform-charts.yml` → `scripts/package/build-cli.sh`). If `skilldata/kakt-emulator/` changed for a consumer contract update, consumers pick it up after running `kakt emu install-skill` with the updated `kakt`.
