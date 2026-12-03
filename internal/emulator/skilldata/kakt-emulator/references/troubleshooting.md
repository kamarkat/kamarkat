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
| `403 Forbidden` on `/internal/*` or `?force=true` or egress proxy (`adr-106-egress-deny-private`) | Intentional guard: Gateway blocks external `/internal/*` and `?force=true` overdrafts via CEL; `NetworkPolicyGuard` denies private/metadata IPs (`169.254.169.254`), blocked port `3000`, or unlisted FQDNs. | Keep internal calls off public Gateway routes; add required external domains to `CiliumNetworkPolicy` (`toFQDNs`) or `allowedEgressHosts` (and use allowed ports such as `3009` / sidecar ports rather than blocked `:3000`). |
| `SSL: CERTIFICATE_VERIFY_FAILED` calling external HTTPS / LLMs | `SSL_CERT_FILE` points only to `ca.crt` (missing public root CAs) instead of combined `ca-bundle.crt`. | Point `SSL_CERT_FILE` to `<stateDir>/ca-bundle.crt` (`kakt emu env` sets this automatically when present) and keep `NODE_EXTRA_CA_CERTS` on `ca.crt`. Never disable TLS verify. |
| `Read-only file system: '/workspace'` in sandbox child process | Host-OS child process tried to write to `/workspace` directly (which does not exist or is read-only on macOS/host) instead of a writable workspace dir. | Configure `WORKSPACE_ROOT` / `AGENT_SDK_SKILLS_RUNTIME_BASE` (or temp workdir) in `imageMap` `env` / `workdir`. |
| App reports missing definition server URL / stale endpoint despite `kakt emu env` | App's `.env` file takes precedence over exported process environment, or `AGENT_SERVE_URL` wasn't forwarded. | Pass emulator vars with override priority or set `agentServeUrl` in `kamarkat-emu.yaml` / process command. |

## `/__emu/*` diagnostic & fault-injection API

All routes live on `$KAKT_EMU_URL`:

| Endpoint | Purpose |
|---|---|
| `GET /__emu/health` | Liveness/readiness check (`200`). |
| `GET /__emu/status` | Live instance descriptor JSON (ports, namespaces, capabilities). |
| `GET /__emu/events` | Stream/inspect recorded admission, auth, and `NetworkPolicyGuard` denial events. |
| `GET /__emu/logs/{ns}/{pod}` | Fetch stdout/stderr captured from Process Workload Runner sandbox executions. |
| `GET /__emu/census` | Check for leaked `EphemeralJob` / `PreviewAccess` resources (`"clean": true`). |
| `POST /__emu/reset` | Delete transient test workloads inside the running instance. |
| `POST /__emu/snapshot` / `POST /__emu/restore` | Save and restore emulator state within the active runtime. |
| `POST /__emu/faults` | Inject cluster/autoscaler fault conditions (`"reason": "NotTriggerScaleUp"` or `"TriggeredScaleUp"`) for negative testing. |
| `POST /__emu/auth/token` | Mint RS256 OIDC JWT for local integration tests (`subject`, `azp`, `tenantId`). |
| `/__emu/mcp` | Built-in emulator MCP endpoint when `capabilities.platformMcp: true`. |
