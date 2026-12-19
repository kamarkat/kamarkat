# Anti-Patterns vs Required Patterns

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
| Exporting a new `KAKT_*` endpoint in `instance.go` without updating `vars.go` | Register every new `${binding.KAKT_*}` key in `knownBindingCapabilities` in `internal/emulator/vars.go` alongside `Endpoints` / `EnvBindings` | `kakt emu up` rejects unregistered `${binding.KAKT_*}` references during config validation |
