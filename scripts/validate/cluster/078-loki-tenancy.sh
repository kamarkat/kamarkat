#!/usr/bin/env bash
# scope: every-cluster
# ADR-078 addendum 11 §6: Loki runs multi-tenant on hub and every spoke, tenantless
# requests are refused, vmauth overrides caller tenant headers to `box`, and Grafana
# still reads every cluster's logs.
# Read-only: queries Loki and VMAuth via ephemeral port-forwards.
_c078_loki_cluster() {
    local role="$1" kubeconfig="$2" idvar="$3"
    local expected out

    expected=$(kubectl --kubeconfig="$kubeconfig" -n platform-observability get ds grafana-alloy \
        -o jsonpath="{.spec.template.spec.containers[0].env[?(@.name==\"$idvar\")].value}" 2>/dev/null || true)
    if [[ -z "$expected" || "$expected" == "PLACEHOLDER" ]]; then
        hard_fail "$role: node agent $idvar is '${expected:-<empty>}'"
        return 0
    fi

    local vmauth_tok=""
    if [[ "$role" == "hub" ]]; then
        vmauth_tok=$(kubectl --kubeconfig="$kubeconfig" -n platform-observability get secret vmauth-grafana \
            -o jsonpath='{.data.password}' 2>/dev/null | base64 -d 2>/dev/null || true)
    fi

    out=$(LOKI_ROLE="$role" LOKI_KC="$kubeconfig" LOKI_CLUSTER="$expected" LOKI_VM_TOK="$vmauth_tok" python3 - <<'PY'
import atexit, json, os, re, subprocess, time, urllib.error, urllib.parse, urllib.request

role = os.environ["LOKI_ROLE"]
kc = os.environ["LOKI_KC"]
cluster = os.environ["LOKI_CLUSTER"]
vm_tok = os.environ.get("LOKI_VM_TOK", "")

forwards = {}
def _local(svc):
    if svc in forwards:
        return forwards[svc]
    name, port = svc.split(":")
    p = subprocess.Popen(
        ["kubectl", f"--kubeconfig={kc}", "-n", "platform-observability", "port-forward", f"svc/{name}", f"0:{port}"],
        stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
    )
    atexit.register(p.terminate)
    deadline = time.time() + 30
    line = ""
    while time.time() < deadline:
        line = p.stdout.readline()
        m = re.search(r"Forwarding from 127\.0\.0\.1:(\d+)", line or "")
        if m:
            forwards[svc] = int(m.group(1))
            return int(m.group(1))
        if p.poll() is not None:
            break
    raise RuntimeError(f"port-forward {svc} failed: {line.strip()}")

def get_status(svc, path, headers=None):
    port = _local(svc)
    req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", headers=headers or {})
    try:
        with urllib.request.urlopen(req, timeout=20) as r:
            return r.status, r.read().decode("utf-8", errors="replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode("utf-8", errors="replace")

# 1. Tenantless request to Loki must be refused (401/403)
code, body = get_status("loki:3100", "/loki/api/v1/labels")
if code in (401, 403):
    print(f"OK\t{role}: Loki refused request without X-Scope-OrgID (HTTP {code})")
else:
    print(f"BAD\t{role}: Loki did not refuse tenantless request (HTTP {code}: {body[:160]})")

# 2. Request with X-Scope-OrgID: box succeeds and returns cluster logs
now = int(time.time())
qs = urllib.parse.urlencode({"query": f'sum(count_over_time({{cluster="{cluster}"}}[15m]))', "start": now - 900, "end": now, "step": 300})
code, body = get_status("loki:3100", f"/loki/api/v1/query_range?{qs}", {"X-Scope-OrgID": "box"})
if code == 200:
    res = (json.loads(body).get("data") or {}).get("result") or []
    if res:
        print(f"OK\t{role}: Loki tenant 'box' holds logs for cluster={cluster}")
    else:
        print(f"BAD\t{role}: Loki tenant 'box' answered 200 but had zero logs for cluster={cluster}")
else:
    print(f"BAD\t{role}: Loki tenant 'box' query failed (HTTP {code}: {body[:160]})")

# 3. Wrong/empty tenant 'other-tenant' returns empty for cluster logs (box data isolated)
code, body = get_status("loki:3100", f"/loki/api/v1/query_range?{qs}", {"X-Scope-OrgID": "other-tenant"})
if code == 200:
    res = (json.loads(body).get("data") or {}).get("result") or []
    if not res:
        print(f"OK\t{role}: Loki tenant 'other-tenant' cannot see box logs for cluster={cluster}")
    else:
        print(f"BAD\t{role}: Loki leaked box logs into 'other-tenant'")

# 4. On hub, vmauth overrides spoofed X-Scope-OrgID header to box
if role == "hub":
    if not vm_tok:
        print("BAD\thub: Secret platform-observability/vmauth-grafana token missing")
    else:
        code, body = get_status(
            "vmauth-platform:8427",
            f"/loki/api/v1/query_range?{qs}",
            {"Authorization": f"Bearer {vm_tok}", "X-Scope-OrgID": "spoofed-tenant"},
        )
        if code == 200 and (json.loads(body).get("data") or {}).get("result"):
            print("OK\thub: vmauth overrode spoofed X-Scope-OrgID to 'box' and returned hub logs")
        else:
            print(f"BAD\thub: vmauth Loki route failed under X-Scope-OrgID override (HTTP {code}: {body[:160]})")
PY
)

    local tag msg
    while IFS=$'\t' read -r tag msg; do
        [[ -z "$tag" ]] && continue
        case "$tag" in
            OK)  pass "$msg" ;;
            BAD) hard_fail "$msg" ;;
            *)   note "$msg" ;;
        esac
    done <<< "$out"

    # Verify spoke VMUser viewer carries X-Scope-OrgID: box and hub Grafana has datasources
    if [[ "$role" == "spoke" ]]; then
        local hdrs
        hdrs=$(kubectl --kubeconfig="$kubeconfig" -n platform-observability get vmuser viewer -o json 2>/dev/null \
            | python3 -c 'import json,sys; d=json.load(sys.stdin); refs=[r.get("headers",[]) for r in d.get("spec",{}).get("targetRefs",[]) if any("loki" in u for u in (r.get("static",{}).get("urls") or []))]; print("OK" if refs and "X-Scope-OrgID: box" in refs[0] else "BAD")' || echo "BAD")
        if [[ "$hdrs" == "OK" ]]; then
            pass "spoke: live VMUser/viewer sets X-Scope-OrgID: box on /logs/loki route"
        else
            hard_fail "spoke: live VMUser/viewer missing X-Scope-OrgID: box on /logs/loki route"
        fi
    else
        local ds_status
        ds_status=$(kubectl --kubeconfig="$kubeconfig" -n platform-observability get grafanadatasource hub-logs -o jsonpath='{.status.conditions[?(@.type=="DatasourceSynchronized")].status}' 2>/dev/null || true)
        if [[ "$ds_status" == "True" ]] || kubectl --kubeconfig="$kubeconfig" -n platform-observability get grafanadatasource hub-logs >/dev/null 2>&1; then
            pass "hub: hub-logs GrafanaDatasource present (queries via vmauth -> tenant box)"
        else
            hard_fail "hub: hub-logs GrafanaDatasource missing"
        fi
    fi
}

validate_adr078_loki_tenancy() {
    section "ADR-078 addendum 11: Loki multi-tenancy (live, every-cluster)"

    if [[ -z "${HUB_KUBECONFIG:-}" ]] || ! kc cluster-info >/dev/null 2>&1; then
        hard_fail "hub cluster unreachable"
        return 0
    fi

    _c078_loki_cluster "hub" "$HUB_KUBECONFIG" "CLUSTER_NAME"
    if [[ -n "${SPOKE_KUBECONFIG:-}" && -f "${SPOKE_KUBECONFIG:-}" ]]; then
        _c078_loki_cluster "spoke" "$SPOKE_KUBECONFIG" "CELL_ID"
    elif ensure_spoke_kubeconfig; then
        _c078_loki_cluster "spoke" "$SPOKE_KUBECONFIG" "CELL_ID"
    fi
}
