#!/bin/sh
# Platform-owned authoritative copy (universal-tenant ConfigMap `agent-vault-entrypoint`).
# Waypoint's duplicate copies were removed; this is the single source of truth.
set -e

MASTER_PASSWORD=$(head -c 32 /dev/urandom | base64 | tr -dc 'a-zA-Z0-9' | head -c 32)

cd /shared
export HOME=/shared
export XDG_DATA_HOME=/shared
export XDG_CONFIG_HOME=/shared

# Every sandbox calls the SDK sandbox port through this vault (passthrough, no
# injected internal token).
if [ -z "$WAYPOINT_SDK_BASE_URL" ]; then
  echo "FATAL: WAYPOINT_SDK_BASE_URL is required"
  exit 1
fi
# host:port of the SDK sandbox port, from the address the workload is given.
SDK_HOST=$(echo "$WAYPOINT_SDK_BASE_URL" | sed -e 's|^[^/]*//||' -e 's|/.*$||')

# The session's own renderer, when the session has an app preview, and its own
# pack server: each an exact in-cluster Service address (service.namespace),
# checked for its structure and never for how the Service is named, which is
# the chart's to decide. Both come from the SDK, not the workload, and what
# contains them is the allowlist of their exact ClusterIPs below. Anything else
# is refused here rather than registered.
RENDERER_HOST=""
if [ -n "$APP_RENDERER_URL" ]; then
  if ! echo "$APP_RENDERER_URL" | grep -Eq '^http://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.svc\.cluster\.local:[0-9]{1,5}$'; then
    echo "FATAL: APP_RENDERER_URL is not a renderer service address: $APP_RENDERER_URL"
    exit 1
  fi
  RENDERER_HOST=$(echo "$APP_RENDERER_URL" | sed -e 's|^http://||')
fi

# The session's own pack server, which the workload fetches its agent pack from.
if ! echo "$AGENT_SDK_PACK_URL" | grep -Eq '^http://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.svc\.cluster\.local:[0-9]{1,5}(/packs/[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)?/content$'; then
  echo "FATAL: AGENT_SDK_PACK_URL is not a pack server address: $AGENT_SDK_PACK_URL"
  exit 1
fi
PACK_HOST=$(echo "$AGENT_SDK_PACK_URL" | sed -e 's|^http://||' -e 's|/.*$||')

# Optional Kamarkat OpenTelemetry Collector (Grafana Alloy) endpoint.
# Routed strictly through agent-vault as a passthrough service (never bypassed
# via NO_PROXY) and restricted to an exact in-cluster Service address.
OTEL_HOST=""
if [ -n "$OTEL_EXPORTER_OTLP_ENDPOINT" ]; then
  if ! echo "$OTEL_EXPORTER_OTLP_ENDPOINT" | grep -Eq '^https?://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.svc\.cluster\.local:[0-9]{1,5}(/.*)?$'; then
    echo "FATAL: OTEL_EXPORTER_OTLP_ENDPOINT is not an in-cluster collector service address: $OTEL_EXPORTER_OTLP_ENDPOINT"
    exit 1
  fi
  OTEL_HOST=$(echo "$OTEL_EXPORTER_OTLP_ENDPOINT" | sed -e 's|^https\?://||' -e 's|/.*$||')
fi

# Private and cluster addresses are refused at dial time except the ones this
# sandbox needs (zero-ops ADR-052 §19): the SDK sandbox port, the session's own
# pack server and, with an app preview, the session's own renderer, each as its
# exact ClusterIP. Cloud metadata is always refused.
allow_ip() {
  ip=""
  tries=0
  while [ -z "$ip" ] && [ "$tries" -lt 30 ]; do
    ip=$(getent hosts "$1" | awk '{print $1; exit}')
    [ -n "$ip" ] || sleep 2
    tries=$((tries + 1))
  done
  if [ -z "$ip" ]; then
    echo "FATAL: cannot resolve $1 for the vault's network allowlist" >&2
    exit 1
  fi
  case "$ip" in *:*) echo "$ip/128" ;; *) echo "$ip/32" ;; esac
}
NETWORK_ALLOWLIST=$(allow_ip "${SDK_HOST%%:*}") || exit 1
NETWORK_ALLOWLIST="$NETWORK_ALLOWLIST,$(allow_ip "${PACK_HOST%%:*}")" || exit 1
if [ -n "$RENDERER_HOST" ]; then
  NETWORK_ALLOWLIST="$NETWORK_ALLOWLIST,$(allow_ip "${RENDERER_HOST%%:*}")" || exit 1
fi
if [ -n "$OTEL_HOST" ]; then
  NETWORK_ALLOWLIST="$NETWORK_ALLOWLIST,$(allow_ip "${OTEL_HOST%%:*}")" || exit 1
fi

AGENT_VAULT_MASTER_PASSWORD="$MASTER_PASSWORD" \
AGENT_VAULT_NETWORK_ALLOWLIST="$NETWORK_ALLOWLIST" \
  /usr/local/bin/agent-vault server \
  --host 0.0.0.0 --port 14321 --mitm-port 14322 &
SERVER_PID=$!

for i in $(seq 1 30); do
  if wget -qO- http://localhost:14321/health >/dev/null 2>&1; then
    break
  fi
  sleep 1
done

REGISTER_RESP=$(wget -qO- \
  --post-data='{"email":"sandbox@soloz.io","password":"sandbox-pw-123"}' \
  --header='Content-Type: application/json' \
  http://localhost:14321/v1/auth/register)
TOKEN=$(echo "$REGISTER_RESP" | sed 's/.*"token":"\([^"]*\)".*/\1/')

if [ -z "$TOKEN" ]; then
  LOGIN_RESP=$(wget -qO- \
    --post-data='{"email":"sandbox@soloz.io","password":"sandbox-pw-123"}' \
    --header='Content-Type: application/json' \
    http://localhost:14321/v1/auth/login)
  TOKEN=$(echo "$LOGIN_RESP" | sed 's/.*"token":"\([^"]*\)".*/\1/')
fi

if [ -z "$TOKEN" ]; then
  echo "FATAL: registration and login both failed"
  kill "$SERVER_PID"
  exit 1
fi

wget -qO- --post-data='{"name":"sandbox"}' \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/vaults >/dev/null 2>&1

GIT_CRED_BODY='{"vault":"sandbox","credentials":{"GITHUB_TOKEN":"'"$AGENTREGISTRY_GITHUB_TOKEN"'","GIT_USERNAME":"x-access-token"}}'
wget -qO- --post-data="$GIT_CRED_BODY" \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/credentials >/dev/null 2>&1

if [ -n "$AGENTREGISTRY_TAVILY_API_KEY" ]; then
  TAVILY_CRED_BODY='{"vault":"sandbox","credentials":{"TAVILY_API_KEY":"'"$AGENTREGISTRY_TAVILY_API_KEY"'"}}'
  wget -qO- --post-data="$TAVILY_CRED_BODY" \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/credentials >/dev/null 2>&1
fi

if [ -n "$AGENTREGISTRY_RUNPOD_AUTH" ]; then
  RUNPOD_CRED_BODY='{"vault":"sandbox","credentials":{"RUNPOD_AUTH":"'"$AGENTREGISTRY_RUNPOD_AUTH"'"}}'
  wget -qO- --post-data="$RUNPOD_CRED_BODY" \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/credentials >/dev/null 2>&1
fi

if [ -n "$AI_GATEWAY_API_KEY" ]; then
  AI_GATEWAY_CRED_BODY='{"vault":"sandbox","credentials":{"AI_GATEWAY_KEY":"'"$AI_GATEWAY_API_KEY"'"}}'
  wget -qO- --post-data="$AI_GATEWAY_CRED_BODY" \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/credentials >/dev/null 2>&1
fi

wget -qO- --post-data='{"services":[{"name":"github-api","host":"api.github.com","auth":{"type":"bearer","token":"GITHUB_TOKEN"}},{"name":"github-git","host":"github.com","auth":{"type":"basic","username":"GIT_USERNAME","password":"GITHUB_TOKEN"}}]}' \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1

if [ -n "$AGENTREGISTRY_TAVILY_API_KEY" ]; then
  wget -qO- --post-data='{"services":[{"name":"tavily","host":"api.tavily.com","auth":{"type":"bearer","token":"TAVILY_API_KEY"}}]}' \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1
fi

if [ -n "$AGENTREGISTRY_RUNPOD_AUTH" ]; then
  wget -qO- --post-data='{"services":[{"name":"runpod","host":"api.runpod.ai","auth":{"type":"bearer","token":"RUNPOD_AUTH"}}]}' \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1
fi

if [ -n "$AI_GATEWAY_API_KEY" ]; then
  AI_HOST=$(echo "${AI_GATEWAY_BASE_URL:-https://api.deepseek.com}" | sed -e 's|^[^/]*//||' -e 's|/.*$||' -e 's|:.*$||')
  wget -qO- --post-data='{"services":[{"name":"ai-gateway","host":"'"$AI_HOST"'","auth":{"type":"bearer","token":"AI_GATEWAY_KEY"}}]}' \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1
fi

# The pack server: allowed, with nothing injected (agent-vault "passthrough").
if ! wget -qO- --post-data='{"services":[{"name":"agent-pack","host":"'"$PACK_HOST"'","auth":{"type":"passthrough"}}]}' \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1; then
  echo "FATAL: could not register the pack server $PACK_HOST"
  kill "$SERVER_PID"
  exit 1
fi

# The renderer: allowed, with nothing injected (agent-vault "passthrough").
# Lives in this pod's vault only, so it ends with the session's pod.
if [ -n "$RENDERER_HOST" ]; then
  if ! wget -qO- --post-data='{"services":[{"name":"app-renderer","host":"'"$RENDERER_HOST"'","auth":{"type":"passthrough"}}]}' \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1; then
    echo "FATAL: could not register the renderer $RENDERER_HOST"
    kill "$SERVER_PID"
    exit 1
  fi
fi

# Kamarkat Grafana Alloy OTLP receiver: routed strictly through agent-vault
# (never bypassed via NO_PROXY). When WAYPOINT_TENANT_ID is supplied by the
# trusted SDK, agent-vault injects the authoritative `X-Scope-OrgID` header so
# the sandbox workload cannot spoof another tenant's telemetry partition.
if [ -n "$OTEL_HOST" ]; then
  if [ -n "$WAYPOINT_TENANT_ID" ]; then
    if ! echo "$WAYPOINT_TENANT_ID" | grep -Eq '^[a-zA-Z0-9._-]{1,128}$'; then
      echo "FATAL: WAYPOINT_TENANT_ID contains invalid characters"
      kill "$SERVER_PID"
      exit 1
    fi
    TENANT_CRED_BODY='{"vault":"sandbox","credentials":{"WAYPOINT_TENANT_ID":"'"$WAYPOINT_TENANT_ID"'"}}'
    wget -qO- --post-data="$TENANT_CRED_BODY" \
      --header='Content-Type: application/json' \
      --header="Authorization: Bearer $TOKEN" \
      http://localhost:14321/v1/credentials >/dev/null 2>&1
    OTEL_SVC_BODY='{"services":[{"name":"otel-collector","host":"'"$OTEL_HOST"'","auth":{"type":"api-key","key":"WAYPOINT_TENANT_ID","header":"X-Scope-OrgID"}}]}'
  else
    OTEL_SVC_BODY='{"services":[{"name":"otel-collector","host":"'"$OTEL_HOST"'","auth":{"type":"passthrough"}}]}'
  fi
  if ! wget -qO- --post-data="$OTEL_SVC_BODY" \
    --header='Content-Type: application/json' \
    --header="Authorization: Bearer $TOKEN" \
    http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1; then
    echo "FATAL: could not register the OTLP collector $OTEL_HOST"
    kill "$SERVER_PID"
    exit 1
  fi
fi

# The SDK sandbox port: allowed with nothing injected (agent-vault "passthrough").
# Sandboxes authenticate directly with their pod-bound identity token.
if ! wget -qO- --post-data='{"services":[{"name":"waypoint-sdk","host":"'"$SDK_HOST"'","auth":{"type":"passthrough"}}]}' \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/vaults/sandbox/services >/dev/null 2>&1; then
  echo "FATAL: could not register the SDK host $SDK_HOST"
  kill "$SERVER_PID"
  exit 1
fi

AGENT_RESP=$(wget -qO- \
  --post-data='{"name":"sandbox-agent","role":"no-access","vaults":[{"vault_name":"sandbox","vault_role":"proxy"}]}' \
  --header='Content-Type: application/json' \
  --header="Authorization: Bearer $TOKEN" \
  http://localhost:14321/v1/agents)
AGENT_TOKEN=$(echo "$AGENT_RESP" | sed 's/.*"av_agent_token":"\([^"]*\)".*/\1/')

if [ -z "$AGENT_TOKEN" ]; then
  echo "FATAL: agent creation failed: $AGENT_RESP"
  kill "$SERVER_PID"
  exit 1
fi

wget -qO- http://localhost:14321/v1/mitm/ca.pem > /shared/agent-vault-ca.pem

PROXY_URL="http://${AGENT_TOKEN}:sandbox@localhost:14322"
cat > /shared/proxy.env <<ENVEOF
export HTTPS_PROXY="${PROXY_URL}"
export HTTP_PROXY="${PROXY_URL}"
export NO_PROXY="localhost,127.0.0.1,waypoint-postgres,waypoint-redis,oranger-serve,business-builders-serve,product-builders-serve"
export NODE_USE_ENV_PROXY=1
export OPENCLAW_PROXY_URL="${PROXY_URL}"
export SSL_CERT_FILE=/shared/agent-vault-ca.pem
export NODE_EXTRA_CA_CERTS=/shared/agent-vault-ca.pem
export REQUESTS_CA_BUNDLE=/shared/agent-vault-ca.pem
export CURL_CA_BUNDLE=/shared/agent-vault-ca.pem
export GIT_SSL_CAINFO=/shared/agent-vault-ca.pem
export DENO_CERT=/shared/agent-vault-ca.pem
ENVEOF

touch /shared/ready

wait "$SERVER_PID"
