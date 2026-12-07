#!/usr/bin/env bash
# scope: spoke
# ADR-120: per-application tenant databases, poolers and cross-database/cross-tenant isolation, LIVE.
# The rendered half is preflight/120-tenant-databases.sh; both gate ADR-120.
# Read-only against Postgres state (runs SELECT 1 and failed CONNECT checks via probe pods).
validate_adr120_tenant_databases() {
    section "ADR-120: tenant application databases & CONNECT isolation (live, spoke)"

    ensure_spoke_kubeconfig || {
        pending "spoke cluster is not reachable yet"
        return 0
    }

    local appdbs_json
    appdbs_json=$(kc get appdatabases.nutgraf.in -A -o json) || appdbs_json='{"items":[]}'

    local target_count
    target_count=$(printf '%s' "$appdbs_json" | python3 -c '
import json, os, sys
spoke = os.environ.get("SPOKEPOOL_NAME", "")
items = json.load(sys.stdin).get("items", [])
matched = [i for i in items if not spoke or i.get("spec", {}).get("clusterName") == spoke]
print(len(matched))
')
    if [[ "$target_count" -eq 0 ]]; then
        inapplicable "no AppDatabase declarations target spoke ${SPOKEPOOL_NAME:-any}"
        return 0
    fi

    local tdbs_json poolers_json grants_json secrets_json pods_json
    tdbs_json=$(kc_spoke get tenantdatabases.nutgraf.in -o json) || tdbs_json='{"items":[]}'
    poolers_json=$(kc_spoke -n platform-data get poolers.postgresql.cnpg.io -o json) || poolers_json='{"items":[]}'
    grants_json=$(kc_spoke get grants.postgresql.sql.crossplane.io -o json) || grants_json='{"items":[]}'
    secrets_json=$(kc_spoke get secrets -A -o json) || secrets_json='{"items":[]}'
    pods_json=$(kc_spoke get pods -A -o json) || pods_json='{"items":[]}'

    local report
    report=$(python3 - "$SPOKEPOOL_NAME" <<'PY' "$appdbs_json" "$tdbs_json" "$poolers_json" "$grants_json" "$secrets_json" "$pods_json"
import json, sys

spoke = sys.argv[1]
appdbs = [i for i in json.loads(sys.argv[2]).get("items", []) if not spoke or i.get("spec", {}).get("clusterName") == spoke]
tdbs = {i["metadata"]["name"]: i for i in json.loads(sys.argv[3]).get("items", [])}
poolers = {i["metadata"]["name"]: i for i in json.loads(sys.argv[4]).get("items", [])}
grants = {i["metadata"]["name"]: i for i in json.loads(sys.argv[5]).get("items", [])}
secrets_all = json.loads(sys.argv[6]).get("items", [])
secrets = {(s["metadata"]["namespace"], s["metadata"]["name"]): s for s in secrets_all}
pods_all = json.loads(sys.argv[7]).get("items", [])

def ok(m): print("OK\t" + m)
def bad(m): print("BAD\t" + m)

pooler_app_secrets = [
    f'{s["metadata"]["namespace"]}/{s["metadata"]["name"]}'
    for s in secrets_all
    if s["metadata"]["name"].endswith("-pooler-app")
]
if pooler_app_secrets:
    bad(f"legacy pooler-app Secret(s) exist on spoke: {pooler_app_secrets}")
else:
    ok("no legacy *-pooler-app Secret exists on spoke")

probes = []
for adb in appdbs:
    sp = adb["spec"]
    name = f'{sp["scopeId"]}-{sp["dbKey"]}'
    ns = f'tenant-{sp["scopeId"]}'
    tdb = tdbs.get(name)
    if not tdb:
        bad(f"TenantDatabase {name} missing on spoke for Hub AppDatabase")
        continue
    conds = {c["type"]: c["status"] for c in tdb.get("status", {}).get("conditions", [])}
    st = tdb.get("status", {})
    if conds.get("Ready") == "True" and st.get("databaseReady") and st.get("roleReady") and st.get("grantsReady") and st.get("poolerReady") and st.get("credentialsBackedUp"):
        ok(f"TenantDatabase {name} Ready (db/role/grants/pooler/credentials)")
    else:
        bad(f"TenantDatabase {name} not ready: conds={conds} status={st}")

    p = poolers.get(sp["poolerName"])
    if not p:
        bad(f"Pooler {sp['poolerName']} missing in platform-data")
    else:
        params = p.get("spec", {}).get("pgbouncer", {}).get("parameters", {})
        inst = p.get("status", {}).get("instances", 0)
        if params.get("max_prepared_statements") == "200" and inst >= 1:
            ok(f"Pooler {sp['poolerName']} running ({inst} instance(s)) with max_prepared_statements=200")
        else:
            bad(f"Pooler {sp['poolerName']} invalid: instances={inst} max_prepared_statements={params.get('max_prepared_statements')}")

    g = grants.get(f'{sp["databaseName"]}-connect')
    if not g:
        bad(f"Grant {sp['databaseName']}-connect missing")
    else:
        fp = g.get("spec", {}).get("forProvider", {})
        if fp.get("revokePublicOnDb") is True and fp.get("privileges") == ["CONNECT"] and fp.get("role") == sp["dbRoleName"]:
            ok(f"Grant {sp['databaseName']}-connect revokes PUBLIC and grants {sp['dbRoleName']} CONNECT")
        else:
            bad(f"Grant {sp['databaseName']}-connect invalid: {fp}")

    sec = secrets.get((ns, sp["credentialsSecretName"]))
    req_keys = {"username", "password", "database", "host", "port", "sslmode", "url"}
    if not sec:
        bad(f"Secret {ns}/{sp['credentialsSecretName']} missing")
        continue
    data = sec.get("data", {})
    missing_keys = sorted(req_keys - set(data.keys()))
    if missing_keys:
        bad(f"Secret {ns}/{sp['credentialsSecretName']} missing keys {missing_keys}")
        continue
    ok(f"Secret {ns}/{sp['credentialsSecretName']} has direct fields + url")
    probes.append({
        "ns": ns,
        "scopeId": sp["scopeId"],
        "appId": sp["appId"],
        "dbKey": sp["dbKey"],
        "secret": sp["credentialsSecretName"],
        "databaseName": sp["databaseName"],
    })

# Emit probe tuples to run live psql checks via kubectl exec from each tenant's pod.
ns_pods = {}
for p in pods_all:
    ns = p["metadata"]["namespace"]
    phase = p.get("status", {}).get("phase")
    ready = any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions", []))
    if phase == "Running" and ready:
        ns_pods.setdefault(ns, []).append(p["metadata"]["name"])

for pr in probes:
    candidates = ns_pods.get(pr["ns"], [])
    if not candidates:
        bad(f"no Ready pod in {pr['ns']} to test live Postgres connectivity for {pr['dbKey']}")
        continue
    print(f'PROBE\t{pr["ns"]}\t{candidates[0]}\t{pr["secret"]}\t{pr["scopeId"]}\t{pr["appId"]}\t{pr["dbKey"]}\t{pr["databaseName"]}')
PY
)

    local -a probe_lines=()
    local line
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        case "$line" in
            OK*)    pass "$(printf '%s' "$line" | cut -f2-)" ;;
            BAD*)   hard_fail "$(printf '%s' "$line" | cut -f2-)" ;;
            PROBE*) probe_lines+=("$line") ;;
            *)      note "$line" ;;
        esac
    done <<< "$report"

    # Helper to read decoded secret field from spoke
    _sec_val() {
        kc_spoke -n "$1" get secret "$2" -o "jsonpath={.data.$3}" | base64 -d
    }

    # Test direct + pooled url + cross-DB refusal + cross-tenant refusal
    local p_line p_ns p_pod p_sec p_scope p_app p_key p_db
    for p_line in "${probe_lines[@]}"; do
        IFS=$'\t' read -r _ p_ns p_pod p_sec p_scope p_app p_key p_db <<< "$p_line"
        local u pw h pt db url
        u=$(_sec_val "$p_ns" "$p_sec" "username")
        pw=$(_sec_val "$p_ns" "$p_sec" "password")
        h=$(_sec_val "$p_ns" "$p_sec" "host")
        pt=$(_sec_val "$p_ns" "$p_sec" "port")
        db=$(_sec_val "$p_ns" "$p_sec" "database")
        url=$(_sec_val "$p_ns" "$p_sec" "url")

        if kc_spoke -n "$p_ns" exec "$p_pod" -- sh -c "PGPASSWORD='$pw' PGSSLMODE=require psql -h '$h' -p '$pt' -U '$u' -d '$db' -Atc 'SELECT 1'" | grep -qx "1"; then
            pass "$p_ns ($p_key) direct session SELECT 1 succeeded"
        else
            hard_fail "$p_ns ($p_key) direct session SELECT 1 failed from pod $p_pod"
        fi

        if kc_spoke -n "$p_ns" exec "$p_pod" -- sh -c "psql '$url' -Atc 'SELECT 1'" | grep -qx "1"; then
            pass "$p_ns ($p_key) pooled url query SELECT 1 succeeded"
        else
            hard_fail "$p_ns ($p_key) pooled url query SELECT 1 failed from pod $p_pod"
        fi

        # Cross-database & cross-tenant refusal against every other probe DB
        local o_line o_ns o_pod o_sec o_scope o_app o_key o_db
        for o_line in "${probe_lines[@]}"; do
            IFS=$'\t' read -r _ o_ns o_pod o_sec o_scope o_app o_key o_db <<< "$o_line"
            [[ "$p_db" == "$o_db" ]] && continue
            if kc_spoke -n "$p_ns" exec "$p_pod" -- sh -c "PGPASSWORD='$pw' PGSSLMODE=require psql -h '$h' -p '$pt' -U '$u' -d '$o_db' -Atc 'SELECT 1'" >/dev/null 2>&1; then
                hard_fail "$p_ns role $u connected to forbidden database $o_db (expected permission denied)"
            else
                pass "$p_ns role $u refused CONNECT on $o_db"
            fi
        done
    done
}
