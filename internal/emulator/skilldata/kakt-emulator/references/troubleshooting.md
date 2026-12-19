# Troubleshooting and Control Endpoints

## Common symptoms, causes, and fixes

| Symptom | Cause | Fix |
|---|---|---|
| `ValidatingAdmissionPolicy` rejects `EphemeralJob` image | Image uses a mutable tag (e.g. `:latest`) instead of `@sha256:...`, or lacks a matching `imageMap` entry in `kamarkat-emu.yaml`. | Pin the image ref with `@sha256:<64-hex>` and map that exact string in `kamarkat-emu.yaml` `imageMap`. |
| `PodSecurity` (`enforce=restricted`) rejects Pod | Pod sets `privileged: true` or violates restricted security context in tenant namespace. | Remove privileged flags and use restricted Pod fields; tenant namespaces enforce `restricted`. |
| `serviceAccountToken: Forbidden: must not be specified when serviceAccountName is not set` | ServiceAccount/Pod creation specifies a projected `serviceAccountToken` without `serviceAccountName`, or the SA admission defaulted wrongly. | Ensure `ServiceAccount` exists in the namespace and set `serviceAccountName` explicitly on the Pod/workload spec. |
| `reading default/-config` or `configmaps "-config" not found` | Tenant namespace is missing the `app-id` label (or falls back to `default` / empty `appId`), so `<appId>-config` ConfigMap lookup fails. | Set `appId` and `namespace` in `kamarkat-emu.yaml` (the emulator auto-labels `<namespace>` with `app-id`) or label your namespace `app-id=<id>` and create `<appId>-config`. |
| `409` / `PreviewTargetInUse` when creating `PreviewAccess` | Another active `PreviewAccess` already claims the same `(jobRef, port)`. | Reuse or delete the existing `PreviewAccess`, or run `POST $KAKT_EMU_URL/__emu/reset` between tests. |
| `501 Not Implemented` on `/credits` or `/billing` or Gateway route | `capabilities.credits` or `capabilities.billing` is `false` in `kamarkat-emu.yaml`, or the route is unimplemented (e.g. Gotenberg PDF rendering). | Enable `capabilities.credits: true` / `capabilities.billing: true` in `kamarkat-emu.yaml` and restart, or skip unimplemented PDF routes. |
| `403 Forbidden` on pod-local loopback (`http://127.0.0.1:4100/...`, `adr-106-egress-deny-private`) or `EADDRINUSE` across concurrent pods | `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` routed a pod-local HTTP/WebSocket client through `PodProxy` on an unallocated static port, or two concurrent pods both tried to bind the same hardcoded port (e.g. `:4100`). | Pass `trust_env=False` / `proxy=None` on in-pod loopback HTTP/WebSocket clients talking to child sidecars, honor per-pod port overrides (`COMPUTER_APP_PORT`, `APP_SERVER_PORT`, or `imageMap.<ref>.localPortEnvs`), and avoid fixed static ports in `imageMap` (`localPorts` works only for single-session images). |
| `403 Forbidden` on `/internal/*` or `?force=true` or egress proxy (`adr-106-egress-deny-private`, `adr-106-undeclared-cluster-service`, `sandbox-deny-internal-port`) | Intentional guard: Gateway blocks external `/internal/*` and `?force=true` overdrafts via CEL; `NetworkPolicyGuard` denies private/metadata IPs (`169.254.169.254`), `internal: true` app ports, undeclared `*.svc.cluster.local` targets, or unlisted FQDNs. | Keep internal calls off public Gateway routes; declare cluster services in `apps[]` (without `internal: true` for cross-service ports) and add required external domains to `CiliumNetworkPolicy` (`toFQDNs`) or `allowedEgressHosts`. |
| `SSL: CERTIFICATE_VERIFY_FAILED` calling external HTTPS / LLMs | `SSL_CERT_FILE` points only to `ca.crt` (missing public root CAs) instead of combined `ca-bundle.crt`. | Point `SSL_CERT_FILE` to `<stateDir>/ca-bundle.crt` (`kakt emu env` sets this automatically when present) and keep `NODE_EXTRA_CA_CERTS` on `ca.crt`. Never disable TLS verify. |
| `Read-only file system: '/workspace'` in sandbox child process | Host-OS child process tried to write to `/workspace` directly (which does not exist or is read-only on macOS/host) instead of a writable workspace dir. | Configure `WORKSPACE_ROOT` / `AGENT_SDK_SKILLS_RUNTIME_BASE` (or temp workdir) in `imageMap` `env` / `workdir`. |
| Unresolved variable or app startup failure on `kakt emu up` | Manifest `${...}` reference is missing/typoed, preferred port is busy, `postgresUrl` is unreachable, or an `apps[]` service failed its readiness check. | Check the explicit reference/app/log tail in the `kakt emu up` error output (`__emu/logs/{ns}/app-<name>`), ensure `kakt emu fetch postgres` ran if using `capabilities.postgres`, and verify `${binding.<KAKT_NAME>}` keys. |
| `lakehouse prerequisites failed` (`wal_level`, `CREATEDB`, missing Java 17/25, or checksum mismatch) | `capabilities.lakehouse: true` shares strict validation across `up` and `check-project` without silent lookalikes or `--add-opens` fallback. | Run `kakt emu fetch lakehouse`, verify `wal_level=logical` and `CREATEDB`/`REPLICATION` on both PostgreSQL 18 servers, keep JDK 25 and JDK 17 separate, and configure `lakehouse.artifactMirrors` only for alternate mirror URLs (checked against embedded SHA-256 pins). |
| OPA rejects `SECURITY DEFINER`, procedure, table function, or executor DDL | ADR-118 §6 platform policy blocks unsafe operations for application principals and restricts `executor` writes outside `_staging`. | Use `SECURITY INVOKER` views, avoid procedures/table functions outside `maintenance`, and limit executor writes to `_staging` tables or curated `CTAS`/`MERGE`/`DELETE`. |

## `/__emu/*` diagnostic & fault-injection API

All routes live on `$KAKT_EMU_URL`:

| Endpoint | Purpose |
|---|---|
| `GET /__emu/health` | Liveness/readiness check (`200`). |
| `GET /__emu/status` | Live instance descriptor JSON (`mode`, `appModes`, `appStatuses` with `pid`, `logFile`, `stale`, `staleReason`, ports, and endpoints). |
| `GET /__emu/urls` | Current user-facing & platform URLs (`gatewayUrl`, `control`, `githubWebUrl`, `appUrls`, `databases`). |
| `GET /__emu/events` | Stream/inspect recorded admission, auth, and `NetworkPolicyGuard` denial events. |
| `GET /__emu/apps/{name}/logs` (`?tail=200&follow=true`) | Tail or stream persistent stdout/stderr logs for a declared app (`<stateDir>/logs/apps/<app>.log`). |
| `GET /__emu/logs/{ns}/{pod}` | Fetch stdout/stderr captured from Process Workload Runner sandbox executions (`<stateDir>/logs/pods/<ns>/<pod>.log`) or kagent Actors (`<stateDir>/logs/actors/<ns>/<actor>.log`). |
| `GET /__emu/logs/actors/{ns}/{name}` / `GET /__emu/actors/{ns}/{name}/logs` (`?tail=200&follow=true`) | Tail or stream persistent kagent Actor stdout/stderr logs (including exited Actors and crashed golden warmup containers). |
| `GET /__emu/actors` | List kagent Actors and persisted Actor log files across `<stateDir>/logs/actors/`. |
| `GET /__emu/census` | Check for leaked `EphemeralJob` / `PreviewAccess` resources (`"clean": true`). |
| `POST /__emu/reset` | Delete transient test workloads inside the running instance. |
| `POST /__emu/apps/{name}/restart` | Restart one declared `apps[]` workload on its preserved ports/routes without stopping other apps or platform state. |
| `POST /__emu/apps/{name}/mode` / `POST /__emu/mode` | Switch one declared app (or the entire instance) live between `release` and `source` (`{"mode":"source"}`). |
| `GET /__emu/github/access` / `POST .../grant\|revoke` | Inspect, grant, or revoke GitHub App installation/repo ACLs (emitting signed `installation` / `installation_repositories` webhooks). |
| `GET /__emu/github/status` / `POST /__emu/github/repos/{owner}/{repo}/sync` | Check emulated branch `HEAD` vs local checkout (`dirty`, `inSync`) and push a chosen local commit into the stand-in repo. |
| `POST /__emu/sandboxes/{name}/recycle` | Stop one session sandbox (`?namespace=...&podOnly=true` optional) while preserving its durable workspace directory. |
| `POST /__emu/apply` | Incrementally apply a changed `kamarkat-emu.yaml` (`409` on immutable changes such as `capabilities.*` toggles or `namespace`). |
| `POST /__emu/snapshot?name=<snap>` / `GET /__emu/snapshot` | Save or list full on-disk snapshots under `<stateDir>/snapshots/<snap>/`. |
| `POST /__emu/restore?name=<snap>` | Restore a saved on-disk snapshot across Postgres `PGDATA`, GitHub, Analytics, Gateway, OpenFGA, and workspaces (`404` if unknown). |
| `identity_token_renewal_failed` (`/api` / `/__emu/events`) | Check `/__emu/events?kind=identity_token_renewal_failed` or daemon logs if `KAKT_IDENTITY_TOKEN_FILE` renewal fails (e.g. deleted `ServiceAccount`). |
| `POST /__emu/faults` | Inject cluster/autoscaler fault conditions (`"reason": "NotTriggerScaleUp"` or `"TriggeredScaleUp"`) for negative testing. |
| `POST /__emu/auth/token` | Mint RS256 OIDC JWT for local integration tests (`subject`, `azp`, `tenantId`). |
| `POST /__emu/webhooks/{name}` | Deliver a deterministic HMAC-signed webhook payload via AgentGateway to a declared `webhooks[]` route. |
| `GET /__emu/lakehouse/status` | Lakehouse process states (`versitygw`, `lakekeeper`, `trino`, `olake`) and last redacted §3 reconciliation result. |
| `POST /__emu/lakehouse/reconcile` | Trigger an immediate Lease-locked ADR-118 §3 lakehouse reconciliation and drift repair pass. |
| `POST /__emu/lakehouse/restart-trino` | Restart Trino only without clearing `query-events.jsonl` or Lakekeeper state. |
| `GET`/`POST /__emu/lakehouse/query-events` | Query or ingest Trino HTTP event listener JSONL records (`?traceToken=...&queryId=...`). |
| `/__emu/mcp` | Built-in emulator MCP endpoint when `capabilities.platformMcp: true`. |
