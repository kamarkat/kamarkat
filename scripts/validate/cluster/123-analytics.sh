#!/usr/bin/env bash
# scope: spoke
# ADR-123 Stage 2: the analytics capability on a managed cluster, LIVE and
# read-only. The rendered half is preflight/123-analytics-stage2.
#
#   A1  the cluster's opt-in reaches ArgoCD: SpokePool spec.analytics.enabled
#       and the ArgoCD cluster label agree
#   A2  the platform-analytics Application is Synced and Healthy
#   A3  analytics-cnpg and analytics-controller are ready
#   A4  each application's AppAnalytics reached this cluster as a composed,
#       Ready TenantAnalytics: database, roles, credentials, dbt identity
#   A5  each application's namespace holds its ingest credential and variables
#   A6  the resource scope: Cube and Cube Store run exactly while a model set
#       exists on the cluster
#   A7  analytics-controller refuses no TenantAnalytics
validate_adr123_analytics() {
    section "ADR-123: analytics on this managed cluster (live, spoke)"

    ensure_spoke_kubeconfig || {
        pending "spoke cluster is not reachable yet"
        return 0
    }
    local spoke="${SPOKEPOOL_NAME:-}"
    local apps_json
    apps_json=$(kc get appanalytics.nutgraf.in -o json) || apps_json='{"items":[]}'
    local declared
    declared=$(printf '%s' "$apps_json" | python3 -c '
import json, sys
spoke = sys.argv[1]
print(len([i for i in json.load(sys.stdin).get("items", []) if not spoke or i["spec"]["clusterName"] == spoke]))' "$spoke")
    if [[ "$declared" -eq 0 ]]; then
        inapplicable "no application declares analytics on spoke ${spoke:-any}"
        return 0
    fi

    local report
    report=$(python3 - "$spoke" "$apps_json" \
        "$(kc get spokepools.nutgraf.in "$spoke" -o json || echo '{}')" \
        "$(kc get secrets -A -l argocd.argoproj.io/secret-type=cluster -o json || echo '{"items":[]}')" \
        "$(kc get applications.argoproj.io -A -o json || echo '{"items":[]}')" \
        "$(kc_spoke -n platform-analytics get clusters.postgresql.cnpg.io analytics-cnpg -o json || echo '{}')" \
        "$(kc_spoke -n platform-analytics get deploy,sts -o json || echo '{"items":[]}')" \
        "$(kc_spoke get tenantanalytics.nutgraf.in -o json || echo '{"items":[]}')" \
        "$(kc_spoke -n platform-analytics get secrets,serviceaccounts -o json || echo '{"items":[]}')" \
        "$(kc_spoke get analyticsmodelsets.analytics.kamarkat.io -A -o json || echo '{"items":[]}')" \
        "$(kc_spoke get configmaps,secrets -A -l app-id -o json || echo '{"items":[]}')" \
        "$(kc_spoke -n platform-analytics logs deploy/analytics-controller --since=15m || true)" <<'PY'
import json, sys

(spoke, apps, sp, clusters, argo_apps, cnpg, workloads, tas, pa_objs, modelsets, tenant_objs, logs) = sys.argv[1:13]
def ok(m): print("OK\t" + m)
def bad(m): print("BAD\t" + m)
J = json.loads
apps = [i for i in J(apps)["items"] if not spoke or i["spec"]["clusterName"] == spoke]

# A1
flag = (J(sp).get("spec", {}).get("analytics") or {}).get("enabled")
labels = {c["metadata"]["labels"].get("cluster-name"): c["metadata"]["labels"].get("analytics") for c in J(clusters)["items"]}
if flag is True and labels.get(spoke) == "enabled":
    ok(f"A1 {spoke} opts in, and ArgoCD sees analytics: enabled")
else:
    bad(f"A1 {spoke}: SpokePool spec.analytics.enabled={flag}, ArgoCD cluster label analytics={labels.get(spoke)}")

# A2
app = next((a for a in J(argo_apps)["items"] if a["metadata"]["name"] == f"platform-analytics-{spoke}"), None)
st = (app or {}).get("status", {})
if app and st.get("sync", {}).get("status") == "Synced" and st.get("health", {}).get("status") == "Healthy":
    ok(f"A2 platform-analytics-{spoke} is Synced and Healthy")
else:
    bad(f"A2 platform-analytics-{spoke}: {st.get('sync', {}).get('status')}/{st.get('health', {}).get('status')}" if app else f"A2 no platform-analytics-{spoke} Application")

# A3
c = J(cnpg)
ready = c.get("status", {}).get("readyInstances", 0)
want = c.get("spec", {}).get("instances", 0)
(ok if want and ready == want else bad)(f"A3 analytics-cnpg has {ready}/{want} ready instances")
w = {i["kind"] + "/" + i["metadata"]["name"]: i for i in J(workloads)["items"]}
ctrl = w.get("Deployment/analytics-controller", {})
(ok if ctrl.get("status", {}).get("readyReplicas", 0) >= 1 else bad)("A3 analytics-controller is ready")

# A4
tas = {i["spec"]["appId"]: i for i in J(tas)["items"]}
objs = {(i["kind"], i["metadata"]["name"]): i for i in J(pa_objs)["items"]}
cube_creds = objs.get(("Secret", "analytics-cube-credentials"), {}).get("data", {})
for a in apps:
    app_id = a["spec"]["appId"]
    t = tas.get(app_id)
    conds = {x["type"]: x["status"] for x in (t or {}).get("status", {}).get("conditions", [])}
    if not t or conds.get("Ready") != "True":
        bad(f"A4 {app_id}: TenantAnalytics {'missing' if not t else 'not Ready: ' + str(conds)}")
        continue
    if t["spec"]["database"] != a["spec"]["database"]:
        bad(f"A4 {app_id}: TenantAnalytics names {t['spec']['database']}, AppAnalytics {a['spec']['database']}")
        continue
    cred = objs.get(("Secret", f"analytics-{app_id}-credentials"), {}).get("data", {})
    missing = [k for k in ("ingest-password", "dbt-password", "cube-password") if k not in cred]
    if missing or app_id not in cube_creds or ("ServiceAccount", f"analytics-dbt-{app_id}") not in objs:
        bad(f"A4 {app_id}: credentials missing {missing}, cube key {'present' if app_id in cube_creds else 'missing'}, dbt identity {'present' if ('ServiceAccount', f'analytics-dbt-{app_id}') in objs else 'missing'}")
    else:
        ok(f"A4 {app_id}: database {t['spec']['database']} composed and Ready, with its credentials and dbt identity")

# A5
tobjs = {(i["metadata"]["namespace"], i["kind"], i["metadata"]["name"]) for i in J(tenant_objs)["items"]}
for a in apps:
    ns, app_id = a["spec"]["namespace"], a["spec"]["appId"]
    has = (ns, "ConfigMap", f"{app_id}-analytics") in tobjs and (ns, "Secret", f"{app_id}-analytics-ingest") in tobjs
    (ok if has else bad)(f"A5 {ns} holds {app_id}-analytics and its ingest credential" if has else f"A5 {ns} lacks {app_id}-analytics or {app_id}-analytics-ingest")

# A6
namespaces = {a["spec"]["namespace"] for a in apps}
n = len([m for m in J(modelsets)["items"] if m["metadata"]["namespace"] in namespaces])
cube = w.get("Deployment/analytics-cube", {})
store = w.get("StatefulSet/analytics-cubestore", {})
spec_r = (cube.get("spec", {}).get("replicas", 0), store.get("spec", {}).get("replicas", 0))
ready_r = (cube.get("status", {}).get("readyReplicas", 0), store.get("status", {}).get("readyReplicas", 0))
if n == 0:
    (ok if spec_r == (0, 0) else bad)(f"A6 no model set exists, and Cube and Cube Store are scaled to {spec_r}")
else:
    good = spec_r[0] >= 1 and spec_r[1] >= 1 and ready_r == spec_r
    (ok if good else bad)(f"A6 {n} model set(s) exist, and Cube and Cube Store run {ready_r} of {spec_r}")

# A7
refusals = [l for l in logs.splitlines() if "refusing TenantAnalytics" in l]
(bad if refusals else ok)(f"A7 analytics-controller refused: {refusals[-1]}" if refusals else "A7 analytics-controller refuses no TenantAnalytics")
PY
)
    local line
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        case "$line" in
            OK*)  pass "$(printf '%s' "$line" | cut -f2-)" ;;
            BAD*) hard_fail "$(printf '%s' "$line" | cut -f2-)" ;;
            *)    note "$line" ;;
        esac
    done <<< "$report"
}
