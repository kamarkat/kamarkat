#!/usr/bin/env bash
# scope: hub
# ADR-078 add.12 §6: an application's dashboards, LIVE. The rendered half is
# preflight/078-tenant-dashboards.
#
# Read-only. A folder or dashboard object that grafana-operator could not apply
# still exists and still syncs green in ArgoCD; only its own status says the
# Grafana never received it. So each is read from that status.
#
#   G1  every tenant GrafanaFolder and GrafanaDashboard is synchronised to the
#       hub's Grafana
#   G2  every group folder's parent is its application's folder for that
#       environment, and that folder exists
#   G3  every tenant dashboard sits in a group folder of its own application
#
# Applicability comes from the box's declarations: the tenant-dashboards
# Applications generated from environments/<env>/<app>/dashboards/.
validate_tenant_dashboards() {
    section "ADR-078 add.12 tenant dashboards (live)"

    local apps
    apps=$(kc -n platform-ops get applications -l resource-type=tenant-dashboards -o name)
    if [[ -z "$apps" ]]; then
        inapplicable "no application on this box declares dashboards under environments/<env>/<app>/dashboards/" || return 0
    fi

    local out
    out=$(
        {
            kc get grafanafolders.grafana.integreatly.org -A -l app-id -o json
            echo '---SPLIT---'
            kc get grafanadashboards.grafana.integreatly.org -A -l app-id -o json
        } | python3 -c '
import json, sys
folders, dashes = (json.loads(x) for x in sys.stdin.read().split("---SPLIT---"))

def synced(o):
    c = [x for x in (o.get("status") or {}).get("conditions", []) if x.get("type", "").endswith("Synchronized")]
    return bool(c) and all(x.get("status") == "True" for x in c)

fu = {}
for f in folders["items"]:
    s, m = f["spec"], f["metadata"]
    fu[s["uid"]] = f
    print(("PASS" if synced(f) else "FAIL") + " G1 folder %s/%s is %s" % (
        m["namespace"], s["uid"], "in Grafana" if synced(f) else "NOT synchronised: " + json.dumps((f.get("status") or {}).get("conditions", []))))
for f in folders["items"]:
    s, m = f["spec"], f["metadata"]
    parent = s.get("parentFolderUID")
    if not parent:
        continue
    app = m["labels"]["app-id"]
    ok = parent in fu and parent.startswith(app + "-") and s["uid"].startswith(parent + "-")
    print(("PASS" if ok else "FAIL") + " G2 group folder %s is a child of %s%s" % (
        s["uid"], parent, "" if ok else " -- which is missing or not the folder of this application"))
for d in dashes["items"]:
    s, m = d["spec"], d["metadata"]
    print(("PASS" if synced(d) else "FAIL") + " G1 dashboard %s/%s is %s" % (
        m["namespace"], m["name"], "in Grafana" if synced(d) else "NOT synchronised"))
    f = fu.get(s.get("folderUID", ""))
    app = m["labels"]["app-id"]
    ok = f is not None and f["metadata"]["labels"]["app-id"] == app and f["spec"].get("parentFolderUID")
    print(("PASS" if ok else "FAIL") + " G3 dashboard %s is in a group folder of %s" % (m["name"], app))
if not folders["items"]:
    print("FAIL G1 tenant-dashboards Applications exist but no tenant GrafanaFolder does")
'
    ) || true

    local line
    while IFS= read -r line; do
        case "$line" in
            PASS*) pass "${line#PASS }" ;;
            FAIL*) hard_fail "${line#FAIL }" ;;
            *) [[ -n "$line" ]] && note "$line" ;;
        esac
    done <<< "$out"
}
