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

> Watch for `.env` precedence: frameworks (Vite, Next, tsx `--env-file`, dotenv) may load a local `.env` that overrides `AGENT_GATEWAY_URL`, `KUBECONFIG`, or `AGENT_SERVE_URL` unless your runner loads shell env with override priority or clears conflicting keys first.

## 2. Exported environment contract

`kakt emu env` exports these core variables:

| Variable | Purpose |
|---|---|
| `WAYPOINT_ENV` / `IN_CLUSTER` | Set to `emulated` and `false` respectively. |
| `KUBECONFIG` / `K8S_NAMESPACE` | Path to per-instance kubeconfig and tenant namespace. |
| `KAKT_EMU_URL` / `KAKT_EMU_INSTANCE` | HTTP base URL for `/__emu/*` control routes and instance name. |
| `OIDC_ISSUER_URL` / `OIDC_JWKS_URL` | Local RS256 OIDC issuer & JWKS endpoints (`OIDC_SERVICE_CLIENT_ID=<appId>-sdk`). |
| `AGENT_GATEWAY_URL` / `CALLBACK_PUBLIC_BASE_URL` | Local AgentGateway endpoint enforcing JWT/headers/CEL rules. |
| `PREVIEW_ACCESS_URL` / `PREVIEW_HOST_URL` | PreviewAccess API and preview proxy host (`preview.localhost`). |
| `S3_ENDPOINT` / `WORKSPACE_SYNC_URL` | In-memory S3 endpoint and `/checkpoint`, `/flush`, `/restore` sync service. |
| `AGENT_VAULT_URL` / `AGENT_VAULT_SECRET_NAME` | Local agent-vault `/v1/*` API and secret name. |
| `NODE_EXTRA_CA_CERTS` / `SSL_CERT_FILE` | TLS trust paths (see below). |
| `CREDITS_URL` / `PROVIDER_BILLING_BASE_URL` | Present when `capabilities.credits` / `capabilities.billing` are enabled. |
| `OPENFGA_API_URL` / `OPENFGA_API_TOKEN` (+ `FGA_API_*`) | Present when `capabilities.openfga` is enabled (`OPENFGA_MAX_TUPLES_PER_WRITE=100`); unreachable from sandboxes. |
| `TRINO_URL` / `TRINO_CA_BUNDLE` / `TRINO_TRUSTSTORE_PATH` / `TRINO_TRUSTSTORE_PASSWORD` | Present when `capabilities.lakehouse` is enabled; points JVMs/Python at the instance PKCS12 truststore + Trino coordinator (`NetworkPolicyGuard` blocks sandbox egress to lakehouse ports). |
| `LAKEKEEPER_URL` / `LAKEKEEPER_CATALOG_URL` / `OPA_URL` / `TRINO_QUERY_EVENTS_URL` / `LAKEHOUSE_CATALOG` | Lakehouse catalog, OPA bridge (`trino.allow` + `trino_platform.allow`), and file-backed query-event collector (`query-events.jsonl`). |
| `RECONCILER_CREDENTIALS_FILE` / `EXECUTOR_CREDENTIALS_FILE` | Mode-`0600` JSON credential files for trusted application reconciler/executor workloads (never S3 root or PG replication secrets). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` / `KAMARKAT_MCP_URL` | OTLP receiver and `/__emu/mcp` endpoint. |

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
kubectl get ns "$K8S_NAMESPACE" --show-labels

# 3. Mint an RS256 OIDC JWT and test AgentGateway
TOKEN=$(curl -fsS -X POST "$KAKT_EMU_URL/__emu/auth/token" \
  -H 'Content-Type: application/json' \
  -d '{"subject":"user-1","azp":"local-bff","tenantId":"local"}' | jq -r '.token // .access_token')
curl -fsS -H "Authorization: Bearer $TOKEN" "$AGENT_GATEWAY_URL/api/test"
```

## 5. Sandbox subprocess environment (`EphemeralJob` / Process Workload Runner)

Processes launched by `EphemeralJobReconciler` via `imageMap` automatically receive:

- `KAKT_IDENTITY_TOKEN_FILE`: path to projected Kubernetes `ServiceAccount` JWT (verifiable via Kubernetes `TokenReview`).
- `NODE_EXTRA_CA_CERTS` (`ca.crt`) and `SSL_CERT_FILE` (`ca-bundle.crt`).
- `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY` routed through the emulator's userspace `NetworkPolicyGuard`.

Because sandbox processes execute on the host OS rather than inside a writable container rootfs:

- Ensure host-writable directories are configured for workspace/skills paths (do not hardcode writes to `/workspace` on macOS/Linux hosts; use configured `WORKSPACE_ROOT` or temp dirs).
- Keep the host sidecar/dev ports expected by `PreviewAccess` and workspace-sync aligned with `kamarkat-emu.yaml` (`allowedEgressHosts` and non-blocked ports).
