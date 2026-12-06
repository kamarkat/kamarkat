# Plan: Generic Consumer Apps, Routing, Typed Variables, Postgres & Webhooks in `kakt emu`

**Implements:** [consumer-apps-request.md](./consumer-apps-request.md) (R1–R7) and the 2026-12-06 amendment to [ADR-119](../../../docs/adr/119-kakt-local-emulator-agent-sandbox-mode.md).

## Goals & Hard-Fail Invariants
1. **R1 — Zero consumer coupling:** Remove `upstreamBff`, `agentServeUrl`, `WAYPOINT_*` env exports, hard-coded `:3009`/`:3000` SDK assumptions, catch-all `*.svc.cluster.local:` routing, and every reference to Waypoint across `internal/emulator/`, `cmd/kakt/`, and ADR-119. Export canonical `KAKT_*` platform bindings. Reject legacy consumer-specific manifest keys (`KnownFields(true)`).
2. **R2 — Declared consumer `apps[]` with `--mode release|source`:**
   - Every app declares `name`, `artifact.release` (`@sha256:` image ref in `imageMap`), `artifact.source` (`command`, `workdir`, `env`), `ports[]`, `env`, `readiness` (HTTP or TCP + timeout), `dependsOn`, and `identity` (`ServiceAccount`).
   - Run apps in topological `dependsOn` order inside `cfg.Namespace` as real tenant `Pod` + `Service` objects managed by `PodRunner` (same SA projected tokens, `NetworkPolicyGuard` proxy, logs, and leak census).
   - `--mode` (`release` default for acceptance, `source` for development) feeds into `CanonicalHash()` so warm daemon reuse (`up` / `ensure`) never crosses modes.
   - Fail hard on any readiness failure (attaching app logs), cycle, missing dependency, missing `artifact.<mode>`, or busy preferred port.
3. **R3 — Declared `routes[]` & Kubernetes `Service` resolution:**
   - `routes[]` maps gateway HTTP paths (e.g. `/api/`, `/v1/webhooks/github`) to `target.app` + `target.port`, optional `stripPrefix`, and explicit auth policy (`injectToken`, `requireAuth`, `public`/`none`, `skipPaths`), plus optional OIDC `audience`/`azp`.
   - Unmatched routes return `404`; `/internal/*` stays `403`.
   - `PodRunner` resolves `*.svc.cluster.local:<port>` (plus `<svc>.<ns>` / `<svc>:<port>`) strictly against real Kubernetes `Service` objects in `envtest` backed by declared apps/platform endpoints. Internal-only app ports (`internal: true`) stay denied in `NetworkPolicyGuard`; undeclared cluster addresses remain unresolved and denied (`403` / fail-closed).
4. **R4 — Typed manifest variables & strict validation:**
   - Support `${repo}`, `${binding.<KAKT_NAME>}`, `${app.<name>.port.<port>}`, `${app.<name>.url}`, `${app.<name>.url.<port>}`, `${secret.<group>.<key>}`.
   - Fail `kakt emu up` / `LoadConfig` hard on syntax errors, missing referenced apps/ports/secrets/bindings, or missing `${repo}` base directory.
5. **R5 — Postgres without Docker (`capabilities.postgres` + `postgresUrl`):**
   - `capabilities.postgres: true` supervises a pinned native PostgreSQL `18.7.0` binary (fetched once via `kakt emu fetch postgres` with embedded SHA-256 verification across macOS/Linux `arm64`/`amd64`, zero Docker), runs `initdb` + `postgres` on `127.0.0.1:0`, exposes `KAKT_POSTGRES_URL`, and cleans up instance data on `down`/`reset`.
   - Supplying `postgresUrl` overrides supervised Postgres and preflight-checks reachability, failing `up` hard if unreachable.
6. **R6 — Local webhook routing & signed delivery:**
   - AgentGateway routes `/v1/webhooks/*` according to `routes[]` (unauthenticated/OIDC-free, preserving headers & raw body).
   - Add `POST /__emu/webhooks/<provider>` (and CLI `kakt emu webhook send`) to emit deterministic HMAC-SHA256-signed deliveries (`X-Hub-Signature-256`, `X-GitHub-Event`, `X-GitHub-Delivery`, custom headers) using a manifest secret into the declared gateway webhook path.
7. **R7 — Generic non-Waypoint sample consumer:**
   - Ship a minimal standalone sample consumer under the consumer skill reference (`internal/emulator/skilldata/kakt-emulator/references/sample-consumer.md` — two services: `gateway-api` backend + `worker-svc` service-to-service app, one `/api/` route, capability usage, both `release` and `source` modes) proven via tests with zero changes to emulator code and zero extra top-level folders.
