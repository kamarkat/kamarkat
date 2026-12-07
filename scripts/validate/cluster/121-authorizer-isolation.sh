#!/usr/bin/env bash
# scope: spoke
# ADR-121: per-application OpenFGA authorizer isolation, live on the spoke.
# The rendered half is preflight/121-authorizer-isolation.sh; both gate ADR-121.
# Read-only on platform configuration; creates and verifies test tuples inside
# declaring probe applications' OpenFGA stores, then verifies persistence across restart.
validate_adr121_authorizer_isolation() {
    section "ADR-121: per-application OpenFGA isolation (live, spoke)"

    ensure_spoke_kubeconfig || {
        pending "spoke cluster is not reachable yet"
        return 0
    }

    local apps_json
    apps_json=$(kc get ainativesaas.nutgraf.in -A -o json) || apps_json='{"items":[]}'

    local discovery
    discovery=$(python3 - "$SPOKEPOOL_NAME" <<'PY' "$apps_json"
import json, sys

spoke = sys.argv[1]
items = json.loads(sys.argv[2]).get("items", [])
found = []
for i in items:
    sp = i.get("spec", {})
    if spoke and sp.get("clusterName") != spoke:
        continue
    fga = (sp.get("capabilities") or {}).get("openfga") or {}
    workloads = fga.get("workloads") or []
    if not fga.get("key") or not workloads:
        continue
    scope_id = f'{sp["tenantId"]}-{sp["appId"]}'
    found.append({
        "name": i["metadata"]["name"],
        "scopeId": scope_id,
        "ns": f"tenant-{scope_id}",
        "appId": sp["appId"],
        "workloads": workloads,
    })

print(json.dumps(found))
PY
)

    local count
    count=$(printf '%s' "$discovery" | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')
    if [[ "$count" -eq 0 ]]; then
        inapplicable "no AINativeSaaS declarations on spoke ${SPOKEPOOL_NAME:-any} declare capabilities.openfga"
        return 0
    fi

    local pods_json secrets_json cms_json deps_json jobs_json
    pods_json=$(kc_spoke get pods -A -o json) || pods_json='{"items":[]}'
    secrets_json=$(kc_spoke get secrets -A -o json) || secrets_json='{"items":[]}'
    cms_json=$(kc_spoke get configmaps -A -o json) || cms_json='{"items":[]}'
    deps_json=$(kc_spoke get deployments -A -o json) || deps_json='{"items":[]}'
    jobs_json=$(kc_spoke get jobs -A -o json) || jobs_json='{"items":[]}'

    local plan
    plan=$(python3 - <<'PY' "$discovery" "$pods_json" "$secrets_json" "$cms_json" "$deps_json" "$jobs_json"
import base64, json, sys

apps = json.loads(sys.argv[1])
pods = json.loads(sys.argv[2]).get("items", [])
secrets = {(s["metadata"]["namespace"], s["metadata"]["name"]): s for s in json.loads(sys.argv[3]).get("items", [])}
cms = {(c["metadata"]["namespace"], c["metadata"]["name"]): c for c in json.loads(sys.argv[4]).get("items", [])}
deps = {(d["metadata"]["namespace"], d["metadata"]["name"]): d for d in json.loads(sys.argv[5]).get("items", [])}
jobs = {(j["metadata"]["namespace"], j["metadata"]["name"]): j for j in json.loads(sys.argv[6]).get("items", [])}

def ok(m): print("OK\t" + m)
def bad(m): print("BAD\t" + m)

probes = []
for a in apps:
    ns, app_id, allowed = a["ns"], a["appId"], set(a["workloads"])
    dep_name = f"{app_id}-openfga"
    job_name = f"{app_id}-openfga-migrate"
    dep = deps.get((ns, dep_name))
    if not dep or (dep.get("status", {}).get("readyReplicas") or 0) < 1:
        bad(f"{ns}/{dep_name}: OpenFGA Deployment not Ready")
        continue
    ok(f"{ns}/{dep_name}: OpenFGA Deployment Ready")

    job = jobs.get((ns, job_name))
    if not job or (job.get("status", {}).get("succeeded") or 0) < 1:
        bad(f"{ns}/{job_name}: OpenFGA migrate Job has not succeeded")
    else:
        ok(f"{ns}/{job_name}: OpenFGA migrate Job succeeded")

    cm = cms.get((ns, dep_name))
    data = (cm or {}).get("data") or {}
    api_url = data.get("OPENFGA_API_URL", "")
    max_tuples = data.get("OPENFGA_MAX_TUPLES_PER_WRITE", "")
    if not api_url or max_tuples != "100":
        bad(f"{ns}/{dep_name}: ConfigMap missing OPENFGA_API_URL or OPENFGA_MAX_TUPLES_PER_WRITE=100 (got url={api_url!r} max={max_tuples!r})")
        continue
    ok(f"{ns}/{dep_name}: ConfigMap exports OPENFGA_API_URL and OPENFGA_MAX_TUPLES_PER_WRITE=100")

    srv_sec = secrets.get((ns, f"{app_id}-openfga-server-token"))
    cli_sec = secrets.get((ns, f"{app_id}-openfga-token"))
    if not srv_sec or not cli_sec:
        bad(f"{ns}: missing OpenFGA server or client token Secret")
        continue
    srv_tok = base64.b64decode((srv_sec.get("data") or {}).get("OPENFGA_AUTHN_PRESHARED_KEYS", "")).decode()
    cli_tok = base64.b64decode((cli_sec.get("data") or {}).get("OPENFGA_API_TOKEN", "")).decode()
    if not srv_tok or srv_tok != cli_tok:
        bad(f"{ns}: OpenFGA server and client tokens are missing or mismatched")
        continue
    ok(f"{ns}: ESO delivered matching OpenFGA pre-shared token")

    ns_pods = [
        p for p in pods
        if p["metadata"]["namespace"] == ns
        and p.get("status", {}).get("phase") == "Running"
        and any(c.get("type") == "Ready" and c.get("status") == "True" for c in p.get("status", {}).get("conditions", []))
    ]
    declared_pod = next(
        (p["metadata"]["name"] for p in ns_pods if p["metadata"].get("labels", {}).get("app") in allowed),
        None,
    )
    undeclared_pod = next(
        (p["metadata"]["name"] for p in ns_pods
         if p["metadata"].get("labels", {}).get("app")
         and p["metadata"].get("labels", {}).get("app") not in allowed
         and p["metadata"].get("labels", {}).get("app.kubernetes.io/component") not in ("openfga", "openfga-migrate")),
        None,
    )
    if not declared_pod:
        bad(f"{ns}: no Ready pod for declared workload(s) {sorted(allowed)}")
        continue
    probes.append({
        "ns": ns,
        "appId": app_id,
        "depName": dep_name,
        "apiUrl": api_url,
        "token": cli_tok,
        "declaredPod": declared_pod,
        "undeclaredPod": undeclared_pod or "",
    })

for p in probes:
    print("\t".join(["PROBE", p["ns"], p["appId"], p["depName"], p["apiUrl"], p["token"], p["declaredPod"], p["undeclaredPod"]]))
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
    done <<< "$plan"

    if [[ "${#probe_lines[@]}" -eq 0 ]]; then
        return 0
    fi

    local other_token=""
    if [[ "${#probe_lines[@]}" -ge 2 ]]; then
        IFS=$'\t' read -r _ _ _ _ _ other_token _ _ <<< "${probe_lines[1]}"
    fi

    local idx=0
    for pl in "${probe_lines[@]}"; do
        local ns app_id dep_name api_url tok dec_pod undec_pod peer_tok
        IFS=$'\t' read -r _ ns app_id dep_name api_url tok dec_pod undec_pod <<< "$pl"
        if [[ "${#probe_lines[@]}" -ge 2 ]]; then
            local peer_idx=$(( (idx + 1) % ${#probe_lines[@]} ))
            IFS=$'\t' read -r _ _ _ _ _ peer_tok _ _ <<< "${probe_lines[$peer_idx]}"
        else
            peer_tok=""
        fi
        ((idx+=1))

        # 1. Create store, write authorization model & tuple, and check from declared workload pod
        local store_resp store_id model_resp model_id write_rc check_resp
        store_resp=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -sS --max-time 8 -X POST \
            -H "Authorization: Bearer $tok" -H "Content-Type: application/json" \
            -d '{"name":"validate-121"}' "$api_url/stores" 2>/dev/null || true)
        store_id=$(printf '%s' "$store_resp" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("id",""))' 2>/dev/null || true)
        if [[ -z "$store_id" ]]; then
            hard_fail "$ns/$dec_pod failed to create OpenFGA store: $store_resp"
            continue
        fi
        pass "$ns/$dec_pod created OpenFGA store $store_id"

        model_resp=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -sS --max-time 8 -X POST \
            -H "Authorization: Bearer $tok" -H "Content-Type: application/json" \
            -d '{"schema_version":"1.1","type_definitions":[{"type":"user"},{"type":"document","relations":{"viewer":{"this":{}}},"metadata":{"relations":{"viewer":{"directly_related_user_types":[{"type":"user"}]}}}}]}' \
            "$api_url/stores/$store_id/authorization-models" 2>/dev/null || true)
        model_id=$(printf '%s' "$model_resp" | python3 -c 'import json,sys; d=json.load(sys.stdin); print(d.get("authorization_model_id",""))' 2>/dev/null || true)
        if [[ -z "$model_id" ]]; then
            hard_fail "$ns/$dec_pod failed to write OpenFGA model: $model_resp"
            continue
        fi

        write_rc=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -sS -o /dev/null -w "%{http_code}" --max-time 8 -X POST \
            -H "Authorization: Bearer $tok" -H "Content-Type: application/json" \
            -d "{\"writes\":{\"tuple_keys\":[{\"user\":\"user:alice\",\"relation\":\"viewer\",\"object\":\"document:readme\"}]},\"authorization_model_id\":\"$model_id\"}" \
            "$api_url/stores/$store_id/write" 2>/dev/null || echo "000")
        check_resp=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -sS --max-time 8 -X POST \
            -H "Authorization: Bearer $tok" -H "Content-Type: application/json" \
            -d "{\"tuple_key\":{\"user\":\"user:alice\",\"relation\":\"viewer\",\"object\":\"document:readme\"},\"authorization_model_id\":\"$model_id\"}" \
            "$api_url/stores/$store_id/check" 2>/dev/null || true)
        if [[ "$write_rc" == "200" ]] && printf '%s' "$check_resp" | grep -q '"allowed":true'; then
            pass "$ns/$dec_pod wrote tuple and Check returned allowed=true"
        else
            hard_fail "$ns/$dec_pod write/check failed (write_http=$write_rc check=$check_resp)"
        fi

        # 2. Wrong token refused (401/403)
        local wrong_code
        wrong_code=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -s -o /dev/null -w "%{http_code}" --max-time 5 \
            -H "Authorization: Bearer invalid-token-121" "$api_url/stores" 2>/dev/null || echo "000")
        if [[ "$wrong_code" == "401" || "$wrong_code" == "403" ]]; then
            pass "$ns OpenFGA refused wrong bearer token (HTTP $wrong_code)"
        else
            hard_fail "$ns OpenFGA did NOT refuse wrong token (got HTTP $wrong_code)"
        fi

        # 3. Other probe's token refused (401/403)
        if [[ -n "$peer_tok" && "$peer_tok" != "$tok" ]]; then
            local peer_code
            peer_code=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -s -o /dev/null -w "%{http_code}" --max-time 5 \
                -H "Authorization: Bearer $peer_tok" "$api_url/stores" 2>/dev/null || echo "000")
            if [[ "$peer_code" == "401" || "$peer_code" == "403" ]]; then
                pass "$ns OpenFGA refused the other probe app's token (HTTP $peer_code)"
            else
                hard_fail "$ns OpenFGA accepted or did not refuse peer app token (got HTTP $peer_code)"
            fi
        fi

        # 4. Non-declared workload in same namespace refused at network layer
        if [[ -n "$undec_pod" ]]; then
            if kc_spoke -n "$ns" exec "$undec_pod" -- curl -sS --max-time 4 -H "Authorization: Bearer $tok" "$api_url/stores" >/dev/null 2>&1; then
                hard_fail "$ns/$undec_pod (non-declared workload) reached OpenFGA HTTP endpoint"
            else
                pass "$ns/$undec_pod (non-declared workload) refused from reaching OpenFGA"
            fi
        else
            hard_fail "$ns has no non-declared workload pod to test same-namespace network refusal"
        fi

        # 5. Restart OpenFGA deployment and re-check tuple persistence
        if kc_spoke -n "$ns" rollout restart "deployment/$dep_name" >/dev/null 2>&1 \
            && kc_spoke -n "$ns" rollout status "deployment/$dep_name" --timeout=120s >/dev/null 2>&1; then
            local persist_resp
            persist_resp=$(kc_spoke -n "$ns" exec "$dec_pod" -- curl -sS --max-time 8 -X POST \
                -H "Authorization: Bearer $tok" -H "Content-Type: application/json" \
                -d "{\"tuple_key\":{\"user\":\"user:alice\",\"relation\":\"viewer\",\"object\":\"document:readme\"},\"authorization_model_id\":\"$model_id\"}" \
                "$api_url/stores/$store_id/check" 2>/dev/null || true)
            if printf '%s' "$persist_resp" | grep -q '"allowed":true'; then
                pass "$ns OpenFGA tuple persisted across Deployment restart (allowed=true)"
            else
                hard_fail "$ns OpenFGA tuple did not survive restart (resp=$persist_resp)"
            fi
        else
            hard_fail "$ns/$dep_name rollout restart failed"
        fi
    done
}
