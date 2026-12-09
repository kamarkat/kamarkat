#!/usr/bin/env python3
"""ADR-123 Stage 2: what a managed cluster renders for analytics.

WHY THIS EXISTS

Three scopes decide what runs (ADR-123 §1): the box permits it, a cluster opts
in, and inside the cluster Cube runs only while a model set exists. Each is a
template branch that renders cleanly whichever way it goes, so a wrong branch
looks like a working box: a spoke carrying a database nobody declared, or an
application whose analytics silently never render. This renders each scope
both ways. It also pins the two things maintained twice by hand: the analytics
names universal-tenant derives in Helm against names.go, and the image pins in
the Dockerfiles against the ones `kakt emu` verifies.

Emits OK/BAD lines for the shell wrapper.
"""
import json
import re
import shutil
import subprocess
import tempfile
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
CHARTS = ROOT / "manifests/tenants/charts"
PA = CHARTS / "platform-analytics"
UT = CHARTS / "universal-tenant"
PW = CHARTS / "platform-workload"


def ok(m): print(f"OK\t{m}", flush=True)
def bad(m): print(f"BAD\t{m}", flush=True)


def check(cond, good, wrong):
    (ok if cond else bad)(good if cond else wrong)
    return cond


def helm(chart, *args):
    r = subprocess.run(["helm", "template", "t", str(chart), *args], capture_output=True, text=True)
    err = next((l for l in r.stderr.splitlines() if l.startswith("Error:")), None)
    return ([d for d in yaml.safe_load_all(r.stdout) if d] if r.returncode == 0 else []), err


def find(docs, kind, name=None):
    return [d for d in docs if d.get("kind") == kind and (name is None or d["metadata"]["name"] == name)]


# ── 1. platform-analytics: the cluster's stack ─────────────────────────────────
base = ["--set", "spokeName=acme-01", "--set", "global.hubDomain=example.test", "--set", "global.boxId=example-box",
        "--set", "global.region=hel1"]
for env, want in (("dev", 1), ("stg", 2), ("prod", 3)):
    for prov in ("docker", "hetzner", "hybrid"):
        docs, err = helm(PA, *base, "--set", f"global.environmentSlug={env}", "--set", f"global.provider={prov}")
        if not check(not err, f"platform-analytics renders for {env}/{prov}", f"platform-analytics {env}/{prov}: {err}"):
            continue
        cnpg = find(docs, "Cluster", "analytics-cnpg")[0]
        cube = find(docs, "Deployment", "analytics-cube")[0]
        store = find(docs, "StatefulSet", "analytics-cubestore")[0]
        ctrl = find(docs, "Deployment", "analytics-controller")[0]
        args = ctrl["spec"]["template"]["spec"]["containers"][0]["args"]
        check(cnpg["spec"]["instances"] == want and f"--cube-replicas={want}" in args,
              f"{env}/{prov}: analytics-cnpg and Cube follow the replica ladder ({want})",
              f"{env}/{prov}: instances {cnpg['spec']['instances']}, args {args}")
        check(cube["spec"]["replicas"] == 0 and store["spec"]["replicas"] == 0,
              f"{env}/{prov}: Cube and Cube Store are declared at zero; the controller runs them only while a model set exists",
              f"{env}/{prov}: Cube {cube['spec']['replicas']}, Cube Store {store['spec']['replicas']}")
        sc = "hcloud-volumes" if prov == "hetzner" else "local-path"
        check(cnpg["spec"]["storage"]["storageClass"] == sc, f"{env}/{prov}: analytics-cnpg on {sc}",
              f"{env}/{prov}: storage class {cnpg['spec']['storage']['storageClass']}")
docs, err = helm(PA, *base, "--set", "global.environmentSlug=dev", "--set", "global.provider=docker")
crd_chart = find(docs, "CustomResourceDefinition", "analyticsmodelsets.analytics.kamarkat.io")
crd_go = yaml.safe_load((ROOT / "internal/platform/analytics/crd/analyticsmodelsets.yaml").read_text())
check(crd_chart and crd_chart[0] == crd_go, "the chart's AnalyticsModelSet CRD is the one kakt emu serves",
      "templates/analyticsmodelsets-crd.yaml differs from internal/platform/analytics/crd/analyticsmodelsets.yaml")
images = yaml.safe_load((PA / "values.yaml").read_text())["images"]
for k in ("controller", "dbt", "cube", "cubestore"):
    check(re.search(r"@sha256:[0-9a-f]{64}$|:unbuilt$", images[k]), f"image {k} is pinned by digest (or unbuilt)", f"image {k} is {images[k]}")

# The controller's Cube-side paths, named in Go and mounted by the chart.
go = (ROOT / "internal/analyticscontroller/controller.go").read_text()
consts = dict(re.findall(r'^\s*(Cube\w+)\s*=\s*"([^"]+)"', go, re.M))
cube_tpl = (PA / "templates/cube.yaml").read_text()
for name in ("CubeServingDir", "CubeCredentialsDir"):
    check(consts.get(name) and consts[name] in cube_tpl, f"Cube mounts {name} ({consts.get(name)}) where the controller names it",
          f"cube.yaml does not mount {name} {consts.get(name)}")
check(consts.get("CubeStatusTokenFile", "").rsplit("/", 1)[0] in cube_tpl, "Cube mounts the status token where the controller names it",
      f"cube.yaml does not mount {consts.get('CubeStatusTokenFile')}")

# ── 2. environment-manager: the box and cluster scopes ─────────────────────────
with tempfile.TemporaryDirectory() as stage:
    fx = subprocess.run(["scripts/validate/management-declaration-fixture.sh"], capture_output=True, text=True)
    pkg = subprocess.run(["bash", "scripts/package/bundle-chart.sh", "0.0.0-test", stage], capture_output=True, text=True)
    bundle = Path(stage) / "platform-bundle"
    if fx.returncode != 0 or not bundle.exists():
        bad(f"the management bundle could not be staged: {fx.stderr[-300:]}{pkg.stderr[-300:]}")
    else:
        decl = Path(stage) / "decl.yaml"
        decl.write_text(fx.stdout)
        em = ["--set", "environmentSlug=dev", "--set", "provider=hybrid", "--set", "boxId=example-box",
              "--set", "publicTlsIssuer=letsencrypt-prod", "--set", "instanceRepoURL=https://github.com/example-org/example-gitops",
              "--set", "hubDomain=example.test", "--set", "global.hubDomain=example.test",
              "--set", "global.previewDomain=example-preview.test", "-f", str(decl)]
        off, err = helm(bundle, *em)
        on, err2 = helm(bundle, *em, "--set", "capabilities.analytics.enabled=true")
        check(not err and not find(off, "ApplicationSet", "platform-analytics"),
              "box scope: with capabilities.analytics off, no cluster is sent the stack", f"analytics off: {err or 'platform-analytics ApplicationSet rendered'}")
        aps = find(on, "ApplicationSet", "platform-analytics")
        if check(not err2 and aps, "box scope: capabilities.analytics on renders the platform-analytics ApplicationSet", f"analytics on: {err2}"):
            a = aps[0]["spec"]
            sel = a["generators"][0]["clusters"]["selector"]["matchLabels"]
            check(sel == {"spoke-type": "pool", "analytics": "enabled"},
                  "cluster scope: it selects only pool clusters labelled analytics: enabled", f"selector {sel}")
            ign = {(d.get("kind"), d.get("name")) for d in a["template"]["spec"].get("ignoreDifferences", [])}
            check({("Deployment", "analytics-cube"), ("StatefulSet", "analytics-cubestore")} <= ign,
                  "resource scope: the controller's Cube and Cube Store replica counts are not reverted", f"ignoreDifferences {ign}")
            check(a["syncPolicy"].get("preserveResourcesOnDeletion") is True,
                  "turning a scope off never deletes the analytics databases", "preserveResourcesOnDeletion is not true")
        for name in ("tenant-app-xr-provisioning", "tenant-app-spoke-provisioning"):
            s = find(on, "ApplicationSet", name)
            ps = {p["name"]: p["value"] for p in s[0]["spec"]["template"]["spec"]["sources"][0]["helm"]["parameters"]} if s else {}
            check(ps.get("analyticsEnabled") == "true" and ps.get("clusterAnalytics") == '{{ index .metadata.labels "analytics" }}',
                  f"{name} passes universal-tenant both scopes", f"{name}: {ps.get('analyticsEnabled')!r} {ps.get('clusterAnalytics')!r}")

# ── 3. SpokePool: the cluster flag reaches ArgoCD, both ways ───────────────────
for comp in ("manifests/providers/local/spokepool/spokepool-docker-composition.yaml",
             "manifests/providers/hetzner/spokepool/spokepool-hetzner-composition.yaml",
             "manifests/providers/hybrid/k8s/spokepool-hybrid-composition.yaml"):
    t = (ROOT / comp).read_text()
    check('take-along-label.capi-to-argocd.analytics: ""' in t and "fromFieldPath: spec.analytics.enabled" in t
          and '"false": disabled' in t, f"{Path(comp).name} carries spec.analytics.enabled to the cluster label, off as well as on",
          f"{Path(comp).name} does not propagate spec.analytics.enabled")
xrd = yaml.safe_load((ROOT / "manifests/hub-core-services/crossplane/tenant-platform/xrds/spokepool-v1.yaml").read_text())
props = xrd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"]["properties"]
check(props.get("analytics", {}).get("properties", {}).get("enabled", {}).get("default") is False,
      "SpokePool spec.analytics.enabled defaults to false", "SpokePool XRD has no spec.analytics.enabled defaulting to false")

# ── 4. universal-tenant: the declaration, its refusals and its names ──────────
ut = {"tenantId": "acme", "appId": "shop", "clusterName": "acme-01", "environment": "dev", "hubDomain": "example.test",
      "oidcIssuer": "https://id.example.test", "oidcJwksUrl": "https://id.example.test/jwks",
      "workloads": ["ingest", "api", "builder"], "capabilities": {"analytics": {"enabled": True}},
      "analyticsEnabled": True, "clusterAnalytics": "enabled",
      "analytics": {"ingestionWorkload": "ingest", "callingWorkloads": ["api"], "builders": [{"workload": "builder"}],
                    "sourceRepositories": [{"host": "github.com", "organization": "acme"}], "retentionDays": 400,
                    "idempotencyHorizonDays": 400, "limits": {"queryConcurrency": 4, "queryTimeoutSeconds": 60, "connections": 10}}}


def ut_render(values, xr):
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump(values, f)
    return helm(UT, "-f", f.name, "--set", f"deployXR={'true' if xr else 'false'}")


hub, err = ut_render(ut, True)
spoke, err2 = ut_render(ut, False)
if check(not err and not err2, "universal-tenant renders an analytics declaration on the hub and the spoke", f"{err} {err2}"):
    aa = find(hub, "AppAnalytics")
    check(aa and aa[0]["spec"]["serviceAccounts"]["builder"] == "builder-workload-sa",
          "the hub renders AppAnalytics with each workload's ServiceAccount", f"AppAnalytics: {aa and aa[0]['spec']}")
    ans = find(hub, "AINativeSaaS")
    check(ans and ans[0]["spec"].get("analytics") == {"enabled": True},
          "AINativeSaaS tells hub-operator to seed the analytics credentials", "AINativeSaaS has no spec.analytics.enabled")
    check(find(spoke, "ExternalSecret", "shop-analytics-ingest") and find(spoke, "ConfigMap", "shop-analytics"),
          "the spoke renders the ingest credential and the variables", "the spoke lacks shop-analytics-ingest or shop-analytics")
    ns = find(spoke, "Namespace")
    check(ns and ns[0]["metadata"]["labels"].get("analytics.platform.io/enabled") == "true",
          "the namespace carries the analytics grant", "the namespace has no analytics.platform.io/enabled label")
for label, change, want in (
    ("a box that doesn't select it", {"analyticsEnabled": False}, "this box does not select it"),
    ("a cluster that doesn't opt in", {"clusterAnalytics": "disabled"}, "does not run analytics"),
    ("a workload the application doesn't run", {"workloads": ["api", "builder"]}, "not in `workloads`"),
    ("retention above the ceiling", {"analytics": {**ut["analytics"], "retentionDays": 801, "idempotencyHorizonDays": 801}}, "between 1 and 800"),
):
    _, err = ut_render({**ut, **change}, True)
    check(err and want in err, f"declaring analytics on {label} fails to render", f"{label}: {err}")

# Names: universal-tenant's Helm derivation equals names.go, including a pair
# long enough to be bounded (Waypoint's 26-character application id).
pairs = [("acme", "shop"), ("a-very-long-tenant-identifier-x", "01m1zrp9afg2d0m9ma5n81kjx3"),
         ("customer-with-a-long-name", "a-product-with-an-equally-long-name")]
probe = tempfile.mkdtemp(prefix=".analytics-names-", dir=ROOT)
try:
    Path(probe, "main.go").write_text('''package main

import (
	"encoding/json"
	"os"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

func main() {
	n, err := analytics.NewNames(os.Args[1], os.Args[2])
	if err != nil {
		panic(err)
	}
	_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"database": n.Database(), "owner": n.RawOwnerRole(),
		"ingest": n.IngestRole(), "dbt": n.DBTRole(), "cube": n.CubeRole()})
}
''')
    for t, a in pairs:
        r = subprocess.run(["go", "run", f"./{Path(probe).name}", t, a], cwd=ROOT, capture_output=True, text=True)
        docs, err = ut_render({**ut, "tenantId": t, "appId": a}, True)
        aa = find(docs, "AppAnalytics")
        if r.returncode != 0 or not aa:
            bad(f"names for {t}/{a}: go {r.stderr.strip()[-200:]} helm {err}")
            continue
        g, h = json.loads(r.stdout), {"database": aa[0]["spec"]["database"], **aa[0]["spec"]["roles"]}
        check(g == h, f"{t}/{a}: universal-tenant derives the names names.go derives ({h['database']})", f"{t}/{a}: helm {h} go {g}")
finally:
    shutil.rmtree(probe, ignore_errors=True)

# ── 5. platform-workload: the grants ───────────────────────────────────────────
def pw_render(analytics, pod_labels=None):
    d = tempfile.mkdtemp()
    try:
        Path(d, "c/templates").mkdir(parents=True)
        Path(d, "c/Chart.yaml").write_text(yaml.safe_dump({"apiVersion": "v2", "name": "shop-api", "version": "0.1.0",
                                                           "appVersion": "sha256:" + "a" * 64,
                                                           "dependencies": [{"name": "platform-workload", "version": "0.1.0", "repository": f"file://{PW}"}]}))
        Path(d, "c/templates/w.yaml").write_text('{{ include "platform-workload.all" . }}\n')
        Path(d, "c/values.yaml").write_text(yaml.safe_dump({"tenantId": "acme", "appId": "shop", "costCenter": "cc",
                                                            "workload": {"component": "api", "image": {"repository": "ghcr.io/acme/api"},
                                                                         "analytics": analytics, "podLabels": pod_labels or {}}}))
        subprocess.run(["helm", "dependency", "build", f"{d}/c"], capture_output=True, check=True)
        return helm(f"{d}/c")
    finally:
        shutil.rmtree(d, ignore_errors=True)


for role, labels, env, aud in (
    ("ingestion", "analytics.platform.io/ingestion", {"ANALYTICS_DB_NAME", "ANALYTICS_DB_PASSWORD_FILE", "ANALYTICS_DB_SSLMODE"}, None),
    ("calling", "analytics.platform.io/calling", {"ANALYTICS_CUBE_URL", "ANALYTICS_TOKEN_FILE"}, "analytics-cube"),
    ("builder", "analytics.platform.io/builder", {"ANALYTICS_REGISTRY", "ANALYTICS_SIGNING_URL", "ANALYTICS_SIGNING_TOKEN_FILE"}, "analytics-signing"),
):
    docs, err = pw_render({role: True})
    ro = find(docs, "Rollout")
    if not check(ro and not err, f"workload.analytics.{role} renders", f"{role}: {err}"):
        continue
    pod = ro[0]["spec"]["template"]
    names = {e["name"] for e in pod["spec"]["containers"][0]["env"]}
    auds = [s["serviceAccountToken"]["audience"] for v in pod["spec"]["volumes"] if "projected" in v for s in v["projected"]["sources"]]
    check(pod["metadata"]["labels"].get(labels) == "true" and env <= names and (aud is None or auds == [aud]),
          f"workload.analytics.{role} grants its label, its variables and only its own token audience",
          f"{role}: labels {pod['metadata']['labels']}, env {sorted(names)}, audiences {auds}")
docs, err = pw_render({}, {"analytics.platform.io/calling": "true"})
check(err and "platform grant" in err, "a workload can't grant itself analytics with a pod label", f"self-granted label: {err}")

# ── 6. Pins maintained twice: the images and `kakt emu` ───────────────────────
arts = (ROOT / "internal/emulator/analytics_artifacts.go").read_text()
pins = {}
for art in ("artDBTParser", "artCubeNative", "artCubestored"):
    block = re.search(art + r": \{(.*?)\}", arts, re.S).group(1)
    pins[art] = dict(re.findall(r'"(linux/\w+)":\s*"([0-9a-f]{64})"', block))
dockerfiles = {"artDBTParser": "images/analytics-dbt/Dockerfile", "artCubeNative": "images/analytics-cube/Dockerfile",
               "artCubestored": "images/analytics-cubestore/Dockerfile"}
for art, df in dockerfiles.items():
    t = (ROOT / df).read_text()
    for plat, sha in pins[art].items():
        arch = plat.split("/")[1]
        line = re.search(rf"^\s*{arch}\).*sha=([0-9a-f]{{64}})", t, re.M)
        check(line and line.group(1) == sha, f"{df} pins {art} for {plat} as kakt emu does", f"{df} {plat}: {line and line.group(1)} vs {sha}")
versions = dict(re.findall(r'analytics(NodeVersion|PythonVersion)\s*=\s*"([^"]+)"', arts))
check(f"node:{versions['NodeVersion']}-" in (ROOT / "images/analytics-cube/Dockerfile").read_text(),
      f"analytics-cube runs Node {versions['NodeVersion']}, as kakt emu does", "analytics-cube's Node differs from kakt emu's")
check(f"python:{versions['PythonVersion']}-" in (ROOT / "images/analytics-dbt/Dockerfile").read_text(),
      f"analytics-dbt runs CPython {versions['PythonVersion']}, as kakt emu does", "analytics-dbt's CPython differs from kakt emu's")

# ── 7. OpenBao: the transit engine and hub-operator's keys ─────────────────────
bao = (ROOT / "manifests/hub-core-services/openbao/values.yaml").read_text()
check('path      = "sys/mounts/transit"' in bao and 'path "transit/keys/analytics-*"' in bao,
      "OpenBao mounts transit and lets hub-operator create analytics keys", "OpenBao initialisation lacks the transit mount or hub-operator's key policy")
