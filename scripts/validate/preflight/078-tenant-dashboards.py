#!/usr/bin/env python3
"""ADR-078 add.12 §6 (amending add.2 §9): an application's dashboards, one child
folder per group file, reconciled by grafana-operator alone. As rendered; the
live half is cluster/078-tenant-dashboards.sh.

WHY THIS EXISTS

The rules that keep one application's dashboards from replacing another's -- the
uid prefix, the platform-only datasources, one owner per folder -- are render
checks in a chart and depth pins in a generator. A dashboard that breaks them
still imports and still shows; the damage is a platform dashboard silently
replaced, or one Application pruning another's folder. Each is pinned here
against a synthetic fixture.

Emits OK/BAD lines for the shell wrapper.
"""
import re
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
CHART = ROOT / "manifests/tenants/charts/tenant-dashboards"
APPSET = ROOT / "manifests/argocd/environment-manager/templates/09-tenant-dashboards-appset.yaml"
BUNDLE = ROOT / "internal/kakt-cli/local/bundle_push.go"
BASE = {"tenantId": "acme", "appId": "probe", "environment": "dev", "observability": {"dashboards": True}}
GOOD = [{"uid": "probe-dev-evals-overview", "title": "Overview",
         "panels": [{"datasource": {"type": "prometheus", "uid": "${datasource}"}},
                    {"datasource": {"type": "prometheus", "uid": "acme-dev-01-metrics"}}]}]

out = []
def ok(m): out.append(f"OK\t{m}")
def bad(m): out.append(f"BAD\t{m}")


def render(values):
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump(values, f)
    r = subprocess.run(["helm", "template", "d", str(CHART), "-f", f.name], capture_output=True, text=True)
    return r.returncode, [d for d in yaml.safe_load_all(r.stdout) if d] if r.returncode == 0 else [], r.stderr


def refuses(name, values, needle):
    rc, _, err = render(values)
    if rc and needle in err:
        ok(f"D3 refused: {name}")
    else:
        bad(f"D3 NOT refused: {name}")


# ── D1: the application's folder ────────────────────────────────────────────
rc, ds, err = render(dict(BASE, mode="folder"))
f = ds[0] if rc == 0 and len(ds) == 1 else None
if f and f["kind"] == "GrafanaFolder" and f["spec"]["uid"] == "probe-dev" and f["metadata"]["namespace"] == "tenant-acme-probe" \
        and f["spec"]["instanceSelector"] == {"matchLabels": {"dashboards": "platform"}} and f["spec"]["allowCrossNamespaceImport"] is True:
    ok("D1 the application's folder for an environment is probe-dev, in its hub namespace, on the platform Grafana")
else:
    bad(f"D1 folder mode does not render exactly the application's folder: {err.strip()[-200:]}")

# ── D2: a group ─────────────────────────────────────────────────────────────
rc, ds, err = render(dict(BASE, mode="group", group="evals", dashboards=GOOD))
folder = next((d for d in ds if d["kind"] == "GrafanaFolder"), None)
dash = [d for d in ds if d["kind"] == "GrafanaDashboard"]
if folder and folder["spec"]["uid"] == "probe-dev-evals" and folder["spec"]["parentFolderUID"] == "probe-dev":
    ok("D2 a group file is a child folder of the application's folder")
else:
    bad(f"D2 the group's folder is missing or not a child of probe-dev: {err.strip()[-200:]}")
if len(dash) == 1 and dash[0]["spec"]["folderUID"] == "probe-dev-evals" and dash[0]["metadata"]["name"] == "probe-dev-evals-overview":
    ok("D2 the group's dashboards are placed in its folder")
else:
    bad("D2 the group's dashboards are not placed in its folder")

# ── D3: refusals ────────────────────────────────────────────────────────────
refuses("a dashboard uid outside its folder's prefix",
        dict(BASE, mode="group", group="evals", dashboards=[dict(GOOD[0], uid="platform-workload-total")]), "must start with")
refuses("a datasource that is not the platform's",
        dict(BASE, mode="group", group="evals",
             dashboards=[dict(GOOD[0], panels=[{"datasource": {"type": "prometheus", "uid": "corp-prom"}}])]), "names datasource")
refuses("the same uid twice", dict(BASE, mode="group", group="evals", dashboards=GOOD + GOOD), "declared twice")
refuses("dashboards without observability.dashboards",
        dict(BASE, mode="group", group="evals", dashboards=GOOD, observability={"dashboards": False}), "not observability.dashboards")
refuses("a group name that is not a DNS label", dict(BASE, mode="group", group="Evals_1", dashboards=GOOD), "lowercase DNS label")
refuses("an empty group file", dict(BASE, mode="group", group="evals", dashboards=[]), "declares no dashboards")

# ── D4: the ApplicationSets ─────────────────────────────────────────────────
text = APPSET.read_text()
names = sorted(re.findall(r"^kind: ApplicationSet\nmetadata:\n  name: (\S+)", text, re.M))
if names == ["tenant-dashboards-folder", "tenant-dashboards-group"]:
    ok("D4 one ApplicationSet owns application folders, another owns group folders")
else:
    bad(f"D4 the dashboards ApplicationSets are {names}")
if text.count("'environments/*/*/*/dashboards'") == 2 and text.count("exclude: true") == 2:
    ok("D4 both generators pin the dashboards directory to the application's depth")
else:
    bad("D4 a generator does not exclude deeper dashboards/ directories: `*` crosses `/` and would match a workload's")
if text.count('"chart" "tenant-dashboards"') == 2 and text.count("server: https://kubernetes.default.svc") == 2:
    ok("D4 both render the tenant-dashboards chart on the hub")
else:
    bad("D4 the dashboards Applications do not render tenant-dashboards on the hub")
wl = (ROOT / "manifests/argocd/environment-manager/templates/05-tenant-app-appset.yaml").read_text()
if re.search(r"pathParamPrefix: app\n\s+directories:\n(?:.*\n)*?\s+- path: '\{\{\"\{\{\"\}\} \.path\.path \{\{\"\}\}\"\}\}/dashboards'\n\s+exclude: true", wl):
    ok("D4 the workload ApplicationSet does not take dashboards/ for a workload")
else:
    bad("D4 the workload ApplicationSet would generate a workload from dashboards/ and apply group files to the spoke")
if '"tenant-dashboards"' in BUNDLE.read_text():
    ok("D4 kakt local pushes the tenant-dashboards chart")
else:
    bad("D4 kakt local does not push tenant-dashboards: every dashboards Application fails to fetch its chart")

print("\n".join(out))
sys.exit(0)
