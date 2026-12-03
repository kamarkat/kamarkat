#!/usr/bin/env bash
# End-to-end validation for Cluster Parity Mode (`kakt local`).
# Development only — CLI usage and flags live at:
#   https://docs.kamarkat.in/cli/local (kamarkat-docs/cli/local.mdx)
#
# Behavior on failure (C4):
# - Exits non-zero cleanly (never masked by continue-on-error)
# - Captures cluster and container diagnostics under
#   ~/.kamarkat/local/<name>/diagnostics/<timestamp>/
# - Leaves the cluster running for inspection unless --cleanup-on-failure is set

set -euo pipefail

INSTANCE_NAME="e2e"
PROFILE="minimal"
CLEANUP_ON_FAILURE="false"
KAKT_BIN="${KAKT_BIN:-}"

while [[ $# -gt 0 ]]; do
    case "$1" in
        --name)
            INSTANCE_NAME="$2"
            shift 2
            ;;
        --profile)
            PROFILE="$2"
            shift 2
            ;;
        --cleanup-on-failure)
            CLEANUP_ON_FAILURE="true"
            shift
            ;;
        *)
            echo "Unknown argument: $1" >&2
            echo "See https://docs.kamarkat.in/cli/local (kamarkat-docs/cli/local.mdx) for kakt local options." >&2
            exit 2
            ;;
    esac
done

KAMARKAT_HOME_DIR="${KAMARKAT_HOME:-$HOME/.kamarkat}"
INSTANCE_DIR="${KAMARKAT_HOME_DIR}/local/${INSTANCE_NAME}"
TS="$(date -u +%Y%m%dT%H%M%SZ)"
DIAG_DIR="${INSTANCE_DIR}/diagnostics/${TS}"
VERIFY_LOG="$(mktemp -t kakt-local-verify.XXXXXX)"
TMP_BIN=""

cleanup_tmp() {
    rm -f "$VERIFY_LOG"
    if [[ -n "$TMP_BIN" ]]; then
        rm -f "$TMP_BIN"
    fi
}
trap cleanup_tmp EXIT

if [[ -z "$KAKT_BIN" ]]; then
    if command -v kakt >/dev/null 2>&1; then
        KAKT_BIN="$(command -v kakt)"
    else
        TMP_BIN="$(mktemp -t kakt-local-e2e.XXXXXX)"
        go build -o "$TMP_BIN" ./cmd/kakt
        KAKT_BIN="$TMP_BIN"
    fi
fi

dump_diagnostics() {
    mkdir -p "$DIAG_DIR"
    echo "[local-e2e] Dumping failure diagnostics to $DIAG_DIR ..." >&2
    cp -f "$VERIFY_LOG" "${DIAG_DIR}/verify-output.log" 2>/dev/null || true
    cp -rf "${INSTANCE_DIR}/state.json" "${DIAG_DIR}/instance-state.json" 2>/dev/null || true
    if [[ -d "${INSTANCE_DIR}/gitops/.state" ]]; then
        cp -rf "${INSTANCE_DIR}/gitops/.state" "${DIAG_DIR}/bootstrap-state" 2>/dev/null || true
    fi
    if [[ -d "${KAMARKAT_HOME_DIR}/run/state" ]]; then
        cp -rf "${KAMARKAT_HOME_DIR}/run/state" "${DIAG_DIR}/run-state" 2>/dev/null || true
    fi

    docker ps -a > "${DIAG_DIR}/docker-ps.txt" 2>&1 || true
    for cname in "kamarkat-local-${INSTANCE_NAME}-control-plane" "kakt-local-gitea-${INSTANCE_NAME}" "kakt-local-registry-${INSTANCE_NAME}"; do
        docker logs --tail=200 "$cname" > "${DIAG_DIR}/${cname}.log" 2>&1 || true
    done

    local kc="${INSTANCE_DIR}/kubeconfig"
    if [[ -f "$kc" ]]; then
        kubectl --kubeconfig="$kc" get nodes -o wide > "${DIAG_DIR}/nodes.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get pods -A -o wide > "${DIAG_DIR}/pods.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get pods -A --field-selector=status.phase!=Running,status.phase!=Succeeded -o wide \
            > "${DIAG_DIR}/non-ready-pods.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get applications.argoproj.io -A > "${DIAG_DIR}/applications.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get externalsecrets.external-secrets.io -A > "${DIAG_DIR}/externalsecrets.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get certificates.cert-manager.io -A > "${DIAG_DIR}/certificates.txt" 2>&1 || true
        kubectl --kubeconfig="$kc" get events -A --sort-by='.lastTimestamp' | tail -n 150 > "${DIAG_DIR}/events.txt" 2>&1 || true
        if command -v cilium >/dev/null 2>&1; then
            KUBECONFIG="$kc" cilium status > "${DIAG_DIR}/cilium-status.txt" 2>&1 || true
        fi
        # Collect logs of failing/non-Ready pods
        mkdir -p "${DIAG_DIR}/pod-logs"
        kubectl --kubeconfig="$kc" get pods -A --no-headers 2>/dev/null | awk '$4 != "Running" && $4 != "Completed" {print $1, $2}' | \
        while read -r ns pod; do
            [[ -z "$ns" || -z "$pod" ]] && continue
            kubectl --kubeconfig="$kc" -n "$ns" logs "$pod" --all-containers --tail=200 \
                > "${DIAG_DIR}/pod-logs/${ns}__${pod}.log" 2>&1 || true
        done
    fi
}

on_error() {
    local rc=$?
    dump_diagnostics
    if [[ "$CLEANUP_ON_FAILURE" == "true" ]]; then
        echo "[local-e2e] --cleanup-on-failure set; tearing down instance ${INSTANCE_NAME}..." >&2
        "$KAKT_BIN" local down --name "$INSTANCE_NAME" || true
    else
        echo "[local-e2e] Diagnostics saved to: ${DIAG_DIR}" >&2
        echo "[local-e2e] Cluster left up for inspection. Tear down with: kakt local down --name ${INSTANCE_NAME}" >&2
    fi
    exit "$rc"
}

trap on_error ERR

echo "[local-e2e] Starting instance ${INSTANCE_NAME} (profile=${PROFILE})..."
"$KAKT_BIN" local up --name "$INSTANCE_NAME" --profile "$PROFILE"

echo "[local-e2e] Verifying convergence and acceptance..."
"$KAKT_BIN" local run --name "$INSTANCE_NAME" -- \
    "$KAKT_BIN" verify --kubeconfig "${INSTANCE_DIR}/kubeconfig" \
    --gitops-dir "${INSTANCE_DIR}/gitops" --accept 2>&1 | tee "$VERIFY_LOG"

echo "[local-e2e] Tearing down instance ${INSTANCE_NAME}..."
"$KAKT_BIN" local down --name "$INSTANCE_NAME"

# Confirm down left no residual containers or instance state (C4).
residual_containers="$(docker ps -a --format '{{.Names}}' | grep -E "^(kamarkat-local-${INSTANCE_NAME}-control-plane|kakt-local-(gitea|registry)-${INSTANCE_NAME})$" || true)"
if [[ -n "$residual_containers" ]]; then
    echo "[local-e2e] ERROR: residual containers left after down: $residual_containers" >&2
    exit 1
fi
if [[ -d "$INSTANCE_DIR" ]]; then
    echo "[local-e2e] ERROR: instance directory still exists after down: $INSTANCE_DIR" >&2
    exit 1
fi

echo "[local-e2e] ✓ Local parity E2E passed and left zero residue"
