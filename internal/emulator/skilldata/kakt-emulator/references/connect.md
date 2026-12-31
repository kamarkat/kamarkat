# Connecting Applications, SDKs, and Sandboxes

## 1. Isolate environment variables

Never overwrite global shell init files with emulator endpoints. Pick one of:

- **One-shot command:** `kakt emu run -c kamarkat-emu.yaml -- pnpm test`
- **Scoped subshell against running daemon (`kakt emu up` / `ensure`):**

```bash
(
  eval "$(kakt emu env --name default)"
  curl -fsS "$KAKT_EMU_URL/__emu/health"
  kubectl get namespaces
)
```

> Watch for `.env` precedence: frameworks (Vite, Next, tsx `--env-file`, dotenv) may load a local `.env` that overrides `KAKT_GATEWAY_URL` or `KUBECONFIG` unless your runner clears conflicting keys or injects `apps[].env` explicitly.

## 2. Exported environment contract

`kakt emu env` exports these core variables:

| Variable | Purpose |
|---|---|
| `KAKT_ENV` / `KAKT_IN_CLUSTER` / `KAKT_EMU_MODE` | Set to `emulated`, `false`, and active mode (`release` or `source`). |
| `KUBECONFIG` / `KAKT_KUBECONFIG` / `KAKT_K8S_NAMESPACE` | Path to per-instance kubeconfig, API endpoint, and tenant namespace. |
| `KAKT_EMU_URL` / `KAKT_EMU_INSTANCE` | HTTP base URL for `/__emu/*` control routes and instance name. |
| `KAKT_OIDC_ISSUER_URL` / `KAKT_OIDC_JWKS_URL` / `KAKT_OIDC_ORG_ID` / `KAKT_ID_TOKEN_AUDIENCE` | Local RS256 OIDC issuer, JWKS endpoint, tenant org ID, and configured token audience (`KAKT_OIDC_CLIENT_ID=<appId>-sdk`). |
| `KAKT_GITHUB_API_URL` / `KAKT_GITHUB_WEB_URL` / `KAKT_GITHUB_SOURCE_HOST` | Present when `capabilities.github: true`; REST/GraphQL/Git/Releases base, OAuth/Install web base, and canonical source host trusted by analytics provenance. |
| `KAKT_GITHUB_TOKEN_<NAME>_FILE` | Present for each entry in `github.tokens[]`; `0600` file holding an installation token proactively renewed before `expires_at` (and synced to `secretName`/`secretKey` when set). |
| `KAKT_GITEA_URL` / `KAKT_GITEA_ADMIN_FILE` | Present when `capabilities.gitea: true`; the local Gitea's HTTPS address (trust `KAKT_CA_BUNDLE`) and a `0600` file with `<user>:<password>` for signing in to its web pages. |
| `KAKT_GITEA_TOKEN_<NAME>_FILE` | Present for each entry in `gitea.tokens[]`; `0600` file holding the user's access token. It stays valid across restarts and is replaced after a restored backup. |
| `KAKT_YOUTUBE_API_URL` / `KAKT_YOUTUBE_EMBED_URL` | Present when `capabilities.youtube: true`; the YouTube stand-in's Google OAuth and Data API base (`/o/oauth2/v2/auth`, `/token`, `/revoke`, `/youtube/v3/...`, resumable `/upload/youtube/v3/videos`) and its player origin (`/iframe_api`, `/embed/{id}`, `/watch?v={id}`). Validations inspect and control it under `$KAKT_EMU_URL/__emu/youtube/` (accounts, channels, uploads, fail-processing, quota reset, an account revoking a project). |
| `KAKT_YOUTUBE_CLIENT_<NAME>_FILE` | Present for each entry in `youtube.projects[]`; the project's OAuth client in Google's `client_secret.json` shape (`installed`), stable across restarts. |
| `KAKT_STANDIN_<NAME>_URL` | Present for each entry in `standIns[]`; local HTTP Bearer-checking stand-in URL. Tests inspect the last received `Authorization` header via `GET $KAKT_EMU_URL/__emu/standins/{name}`. |
| `KAKT_GATEWAY_URL` / `KAKT_CALLBACK_PUBLIC_BASE_URL` | Local AgentGateway endpoint serving declared `routes[]` and enforcing JWT/headers/CEL rules. |
| `KAKT_PREVIEW_ACCESS_URL` / `KAKT_PREVIEW_HOST_URL` | PreviewAccess API and preview proxy host (`preview.localhost`). |
| `KAKT_S3_ENDPOINT` / `KAKT_WORKSPACE_SYNC_URL` | In-memory S3 endpoint and `/checkpoint`, `/flush`, `/restore` sync service. |
| `KAKT_AGENT_VAULT_URL` / `KAKT_AGENT_VAULT_SECRET_NAME` | Local agent-vault `/v1/*` API and secret name. |
| `NODE_EXTRA_CA_CERTS` / `SSL_CERT_FILE` / `KAKT_CA_BUNDLE` | TLS trust paths (`KAKT_CA_CERT` + combined `KAKT_CA_BUNDLE`, also exported as standard `NODE_EXTRA_CA_CERTS`/`SSL_CERT_FILE`). |
| `KAKT_POSTGRES_URL` | Present when `capabilities.postgres: true` (supervised native PG 18.7) or `postgresUrl` is set. |
| `KAKT_CREDITS_URL` / `KAKT_BILLING_URL` | Present when `capabilities.credits` / `capabilities.billing` are enabled. |
| `KAKT_OPENFGA_API_URL` / `KAKT_OPENFGA_API_TOKEN` | Present when `capabilities.openfga` is enabled (`KAKT_OPENFGA_MAX_TUPLES_PER_WRITE=100`); unreachable from sandboxes. |
| `KAKT_TRINO_URL` / `KAKT_TRINO_CA_BUNDLE` / `KAKT_TRINO_TRUSTSTORE_PATH` | Present when `capabilities.lakehouse` is enabled (`KAKT_LAKEKEEPER_*`, `KAKT_OPA_URL`, `KAKT_RECONCILER_CREDENTIALS_FILE`, `KAKT_EXECUTOR_CREDENTIALS_FILE`). |
| `KAKT_OTEL_EXPORTER_OTLP_ENDPOINT` / `KAKT_MCP_URL` | OTLP receiver (counts payloads only) and `/__emu/mcp` endpoint. |
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `OTEL_EXPORTER_OTLP_PROTOCOL` / `OTEL_TRACES_EXPORTER` | Injected into an app declaring `telemetry.otlp`: its own receiver, whose address is its identity. Metrics are stored with `cluster`, `tenant`, `app`, `namespace`, `pod` and `workload` set by the emulator; resource attributes are dropped, and only data-point attributes become labels. Traces get `501`. |
| `OBSERVABILITY_QUERY_URL` / `OBSERVABILITY_QUERY_TOKEN` | Injected into an app declaring `telemetry.query`: the application query route (vmauth). Read paths only (`query`, `query_range`, `series`, `labels`, label values), limited to the instance namespace; other paths and tokens are refused. |
| `ANALYTICS_*` | Injected into the workloads an `analytics:` declaration names: the ingestion workload gets `ANALYTICS_DB_*` (password as a `0600` file), calling workloads `ANALYTICS_CUBE_URL` and `ANALYTICS_TOKEN_FILE`, builders `ANALYTICS_REGISTRY`, `ANALYTICS_SIGNING_URL` and `ANALYTICS_SIGNING_TOKEN_FILE`. See `analytics.md`. |

Inspect what was stored with `GET $KAKT_EMU_URL/__emu/observability/series?match[]=...` (also `query`, `labels`, `status`): the emulator's unscoped view, for tests only. `POST /__emu/reset` clears it.

Consumer manifests map `KAKT_*` platform bindings to application-specific env names via `${binding.<KAKT_NAME>}` (and inter-service addresses via `${app.<name>.url}` or Kubernetes `Service` DNS).

## 3. Trusting TLS certificates cleanly

The emulator generates an ephemeral per-instance CA (`ca.crt`) and builds a combined `ca-bundle.crt` containing system root CAs plus `ca.crt`:

| Runtime / tool | Environment variable | File pointed to by `kakt emu env` | Why |
|---|---|---|---|
| Node.js (`undici`, `fetch`, `https`) | `NODE_EXTRA_CA_CERTS` | `ca.crt` | Appends the emulator CA onto Node's built-in root trust store. |
| Python (`httpx`, `requests`, `ssl`), OpenSSL, Go TLS overrides | `SSL_CERT_FILE` | `ca-bundle.crt` (fallback `ca.crt` if bundle missing) | Replaces default trust bundle, so keeping system roots inside `ca-bundle.crt` ensures calls to external HTTPS endpoints (e.g. LLM gateways) still validate alongside emulator TLS endpoints. |
| `curl` against emulator HTTPS routes | `--cacert "$NODE_EXTRA_CA_CERTS"` | `ca.crt` | Validates self-signed local endpoints without `-k`. |

**Never** bypass TLS with `NODE_TLS_REJECT_UNAUTHORIZED=0`, `PYTHONHTTPSVERIFY=0`, `verify=False`, or `curl -k`.

## 4. Verify control-plane & gateway identity first

Run these three checks inside your scoped env before investigating application failures:

```bash
# 1. Control-plane health
curl -fsS "$KAKT_EMU_URL/__emu/health"

# 2. Real envtest Kubernetes API connectivity
kubectl get ns "$KAKT_K8S_NAMESPACE" --show-labels

# 3. Mint an RS256 OIDC JWT and verify against AgentGateway
TOKEN=$(curl -fsS -X POST "$KAKT_EMU_URL/__emu/auth/token" \
  -H 'Content-Type: application/json' \
  -d '{"subject":"user-1","azp":"kakt-gateway","tenantId":"local"}' | jq -r '.token // .access_token')
curl -fsS -H "Authorization: Bearer $TOKEN" "$KAKT_GATEWAY_URL/"

# Or mint a caller token scoped to an app declaring backendDependencies
CALLER_TOKEN=$(kakt emu token --caller partner-hook --kind service --target api)
```

Managed `apps[]` processes automatically receive caller/callee OIDC variables when involved in `backendDependencies` or `callers[]`:
- **Callee apps:** `OIDC_ISSUER_URL`, `OIDC_JWKS_URL`, `OIDC_ORG_ID`, `OIDC_PROJECT_ID`, `OIDC_CLIENT_ID`, and `OIDC_ALLOWED_AZP` (`<clientId>=<callerAppId>:<user|service>`, omitted when no caller targets the app).
- **Caller apps:** `OIDC_SERVICE_CLIENT_ID`, `OIDC_SERVICE_CLIENT_SECRET`, `OIDC_BACKEND_AUDIENCE_SCOPES`, and `OIDC_BACKEND_PROJECT_ID_<APP>` (access tokens obtained from `$OIDC_ISSUER_URL/oauth/v2/token` omit `at_hash`).

## 5. Sandbox subprocess environment (`EphemeralJob` / Process Workload Runner)

Processes launched by `EphemeralJobReconciler` via `imageMap` automatically receive:

- `KAKT_IDENTITY_TOKEN_FILE`: path to projected Kubernetes `ServiceAccount` JWT (verifiable via Kubernetes `TokenReview`). Matches the pod's projected audience and `expirationSeconds` (`600s` default on `EphemeralJob`s, `3600s` fallback otherwise) and is automatically renewed atomically in place at half-life (`ttl / 2`) with the same `sub`, audience, and `Pod` binding (`identity_token_renewal_failed` event and stderr log if renewal fails).
- `NODE_EXTRA_CA_CERTS` (`ca.crt`) and `SSL_CERT_FILE` (`ca-bundle.crt`).
- `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY` routed through the emulator's userspace `NetworkPolicyGuard`.

Because sandbox processes execute on the host OS rather than inside a writable container rootfs:

- Ensure host-writable directories are configured for workspace/skills paths (do not hardcode writes to `/workspace` on macOS/Linux hosts; use configured `WORKSPACE_ROOT` or temp dirs).
- Keep the host sidecar/dev ports expected by `PreviewAccess` and workspace-sync aligned with `kamarkat-emu.yaml` (`allowedEgressHosts` and non-blocked ports).
