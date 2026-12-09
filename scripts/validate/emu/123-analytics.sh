#!/usr/bin/env bash
# ADR-123 Stage 1: the analytics capability in `kakt emu`, end to end, against
# the acceptance list the product team set (write facts, submit a model set,
# query it, scope enforced, two model sets side by side, refresh, start
# reliably) and the follow-up's three needs (any organisation on a declared
# host, both watermark bounds, the landing transaction id).
#
# Standalone: it starts its own emulator with `kakt emu run` and tears it down.
# Needs `kakt emu fetch postgres` and `kakt emu fetch analytics` first, and
# psql, kubectl and curl on PATH. Logic in the sibling .py; it emits OK/BAD.
#
#   KAKT=./bin/kakt scripts/validate/emu/123-analytics.sh
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
KAKT="${KAKT:-kakt}"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/kakt-analytics-XXXXXX")"
trap 'rm -rf "$WORK"' EXIT

for t in psql kubectl curl python3; do
    command -v "$t" >/dev/null || { echo "BAD	$t is not on PATH"; exit 1; }
done

# One pinned stand-in image for every workload: it records its variables.
PROBE="example.invalid/analytics-probe@sha256:$(printf '0%.0s' {1..64})"

app() {
    # A declared workload that only records the variables the platform gave it.
    cat <<EOF
  - name: $1
    identity: $1
    artifact:
      release: $PROBE
      source:
        command: ["sh", "-c", "{ env | grep '^ANALYTICS_' || true; } > \"\$ENV_OUT.tmp\" && mv \"\$ENV_OUT.tmp\" \"\$ENV_OUT\"; exec sleep 86400"]
    env:
      ENV_OUT: "$WORK/$1.env"
EOF
}

{
    cat <<EOF
name: analytics-validate
namespace: tenant-example-shop
platformNamespace: platform-ops
tenantId: local_tenant
appId: 01M1ZRP9AFG2D0M9MA5N81KJX3
mode: release
imageMap:
  "$PROBE":
    command: ["sh", "-c", "{ env | grep '^ANALYTICS_' || true; } > \"\$ENV_OUT.tmp\" && mv \"\$ENV_OUT.tmp\" \"\$ENV_OUT\"; exec sleep 86400"]
capabilities:
  observability: false
  platformMcp: false
  analytics: true
analytics:
  ingestionWorkload: ingest
  callingWorkloads: [reader]
  retentionDays: 3
  idempotencyHorizonDays: 3
  builders:
    - workload: builder
  sourceRepositories:
    - host: github.com
      anyOrganisation: true
  limits:
    queryConcurrency: 2
    queryTimeoutSeconds: 30
    connections: 5
apps:
EOF
    app ingest
    app reader
    app builder
    app bystander
} > "$WORK/kamarkat-emu.yaml"

# The retention ceiling, through the same declaration check `up` makes.
ceiling() {
    sed -e "s/retentionDays: 3/retentionDays: $1/" -e "s/idempotencyHorizonDays: 3/idempotencyHorizonDays: $1/" \
        "$WORK/kamarkat-emu.yaml" > "$WORK/ceiling-$1.yaml"
    "$KAKT" emu check-project "$WORK" --config "$WORK/ceiling-$1.yaml" 2>/dev/null | python3 -c '
import json, sys
findings = json.load(sys.stdin)
ok = any(f["feature"] == "analytics/config" and f["status"] == "supported" for f in findings)
print("accepted" if ok else " ".join(f["note"] for f in findings if f["status"] == "unsupported"))'
}
c400=$(ceiling 400); c801=$(ceiling 801)
pre=$(
    [[ "$c400" == accepted ]] && echo "OK	a 400-day retention and idempotency horizon is accepted, under tenant local_tenant and app 01M1ZRP9AFG2D0M9MA5N81KJX3" || echo "BAD	400 days: $c400"
    [[ "$c801" == *"between 1 and 800"* ]] && echo "OK	the ceiling is 800 days, and 801 is refused naming it" || echo "BAD	801 days: $c801"
)

out="$pre"$'\n'$("$KAKT" emu run --config "$WORK/kamarkat-emu.yaml" --mode release -- \
    python3 "$HERE/123-analytics.py" "$WORK" "$KAKT" "$ROOT/internal/platform/analytics/testdata/sample" 2>&1) || true

fails=0
while IFS= read -r line; do
    case "$line" in
        OK*)  echo "  ✅ ${line#OK	}" ;;
        BAD*) echo "  ❌ ${line#BAD	}"; fails=$((fails + 1)) ;;
        *)    echo "     $line" ;;
    esac
done <<< "$out"
grep -q '^DONE' <<< "$out" || { echo "  ❌ the validation did not finish"; fails=$((fails + 1)); }
[[ $fails -eq 0 ]]
