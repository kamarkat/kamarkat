#!/usr/bin/env python3
"""ADR-078 add.12 §3: an application's OTLP telemetry carries the platform's
identity, never the sender's, and only a declaring pod in an opted-in namespace
can send it. As rendered; the live half is cluster/078-application-telemetry.sh.

WHY THIS EXISTS

The receiver kept whatever resource attributes a sender put on its telemetry
(add.2 §12), so `namespace` -- the one label add.12 §4's query boundary filters
on -- was the sender's to choose. Every link that now prevents that is a line of
configuration that still parses, still syncs and reports healthy if removed:
the strip, the connection-only pod association, the drop of what cannot be
attributed, the two selectors on each network path. Each is pinned here.

Emits tab-separated lines the shell wrapper classifies:
    OK<TAB><message>
    BAD<TAB><message>
"""
import re
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
INFRA = ROOT / "manifests/spoke/spoke-catalog/infra"
CHARTS = ROOT / "manifests/tenants/charts"
PLATFORM_LABELS = ["namespace", "pod", "workload", "tenant", "app", "cluster"]
SANDBOX_EXCLUDED = [{"key": "agents.x-k8s.io/sandbox", "operator": "DoesNotExist"},
                    {"key": "compute.nutgraf.in/session-peer", "operator": "DoesNotExist"}]

out = []
def ok(m): out.append(f"OK\t{m}")
def bad(m): out.append(f"BAD\t{m}")


def docs(path):
    return [d for d in yaml.safe_load_all(path.read_text()) if d]


def block(cfg, kind, name):
    """The body of one Alloy component block, by brace matching."""
    m = re.search(r'^\s*' + re.escape(kind) + r'\s+"' + re.escape(name) + r'"\s*\{', cfg, re.M)
    if not m:
        return None
    i, depth = m.end(), 1
    while depth and i < len(cfg):
        depth += {"{": 1, "}": -1}.get(cfg[i], 0)
        i += 1
    return cfg[m.end():i - 1]


def helm(chart, values, sets=()):
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump(values, f)
    cmd = ["helm", "template", "t", str(chart), "-f", f.name]
    for s in sets:
        cmd += ["--set", s]
    r = subprocess.run(cmd, capture_output=True, text=True)
    return r.returncode, r.stdout, r.stderr


def workload_render(telemetry, extra=None):
    """platform-workload is a library chart: render it through a throwaway parent."""
    with tempfile.TemporaryDirectory() as d:
        p = Path(d)
        (p / "templates").mkdir()
        (p / "charts").mkdir()
        (p / "Chart.yaml").write_text(
            "apiVersion: v2\nname: probe\nversion: 0.0.1\n"
            'appVersion: "sha256:' + "0" * 64 + '"\n')
        (p / "templates/w.yaml").write_text('{{ include "platform-workload.all" . }}\n')
        subprocess.run(["cp", "-R", str(CHARTS / "platform-workload"), str(p / "charts/")], check=True)
        w = {"component": "api", "image": {"repository": "ghcr.io/x/api"}, "telemetry": telemetry}
        w.update(extra or {})
        return helm(p, {"tenantId": "acme", "appId": "probe", "costCenter": "cc", "workload": w})


# ── O1–O5: the Alloy pipeline ───────────────────────────────────────────────
alloy = INFRA / "grafana-alloy.yaml"
cm = next(d for d in docs(alloy) if d["kind"] == "ConfigMap" and d["metadata"]["name"] == "alloy-config")
cfg = cm["data"]["config.alloy"]

rx = block(cfg, "otelcol.receiver.otlp", "tenant")
if rx is None:
    bad("O1 the node agent has no otelcol.receiver.otlp \"tenant\"")
else:
    if "grpc" in rx:
        bad("O1 the OTLP receiver still listens on gRPC: add.12 §3 admits OTLP/HTTP only")
    elif re.search(r'http\s*\{\s*endpoint\s*=\s*"0\.0\.0\.0:4318"', rx):
        ok("O1 the OTLP receiver listens on OTLP/HTTP 4318 only")
    else:
        bad("O1 the OTLP receiver does not listen on OTLP/HTTP 4318")
    for sig in ("metrics", "logs"):
        if not re.search(sig + r'\s*=\s*\[otelcol\.processor\.transform\.otlp_strip\.input\]', rx):
            bad(f"O2 the receiver's {sig} do not go to otlp_strip first: the sender's identity would survive")
    if re.search(r'traces\s*=\s*\[\s*\]', rx):
        ok("O1 traces are rejected explicitly")
    else:
        bad("O1 the receiver routes traces somewhere: no trace store exists (add.1 §3)")

strip = block(cfg, "otelcol.processor.transform", "otlp_strip") or ""
res_wipes = len(re.findall(r'context\s*=\s*"resource"\s*statements\s*=\s*\[`keep_keys\(attributes, \[\]\)`\]', strip))
if res_wipes == 2:
    ok("O2 every sender-set resource attribute is removed, for metrics and logs")
else:
    bad(f"O2 otlp_strip wipes the resource {res_wipes} time(s), not 2 (metrics and logs)")
for ctx in ("datapoint", "log"):
    m = re.search(r'context\s*=\s*"' + ctx + r'"\s*statements\s*=\s*\[`delete_matching_keys\(attributes, "\^\(([^)]*)\)\$"\)`\]', strip)
    keys = set(m.group(1).split("|")) if m else set()
    missing = [k for k in PLATFORM_LABELS if k not in keys]
    if m and not missing:
        ok(f"O2 {ctx} attributes cannot carry a platform-owned label")
    else:
        bad(f"O2 {ctx} attributes may still set {missing or 'any platform label'}: they become series labels")

k8s = block(cfg, "otelcol.processor.k8sattributes", "tenant") or ""
sources = re.findall(r'source\s*\{\s*from\s*=\s*"([^"]+)"', k8s)
if sources == ["connection"]:
    ok("O3 the sending pod is resolved from the connection address alone")
else:
    bad(f"O3 pod association sources are {sources}: anything but the connection lets a sender name its pod")
if re.search(r'passthrough\s*=\s*false', k8s) and re.search(r'node\s*=\s*sys\.env\("NODE_NAME"\)', k8s):
    ok("O3 k8sattributes resolves pods itself, against this node's pods")
else:
    bad("O3 k8sattributes is in passthrough mode or not filtered to this node")
for frm, key in (("namespace", "tenant-id"), ("namespace", "app-id"), ("namespace", "observability.platform.io/otlp"),
                 ("pod", "app"), ("pod", "observability.platform.io/otlp-sender")):
    if not re.search(r'from\s*=\s*"' + frm + r'"\s*key\s*=\s*"' + re.escape(key) + '"', k8s):
        bad(f"O3 k8sattributes does not read the {frm} label {key}")

flt = block(cfg, "otelcol.processor.filter", "otlp_unattributed") or ""
for cond in ('resource.attributes["k8s.pod.name"] == nil', 'resource.attributes["platform.otlp"] != "enabled"',
             'resource.attributes["platform.sender"] != "true"'):
    if flt.count(cond) != 2:
        bad(f"O4 unattributed telemetry is not dropped for both signals on: {cond}")
if all(flt.count(c) == 2 for c in ('resource.attributes["k8s.pod.name"] == nil',
                                   'resource.attributes["platform.otlp"] != "enabled"',
                                   'resource.attributes["platform.sender"] != "true"')):
    ok("O4 telemetry not attributable to a declaring pod in an opted-in namespace is dropped")

exp = block(cfg, "otelcol.exporter.prometheus", "tenant") or ""
if re.search(r'resource_to_telemetry_conversion\s*=\s*true', exp) and re.search(r'include_target_info\s*=\s*false', exp) \
        and "prometheus.relabel.tenant_otlp.receiver" in exp:
    ok("O5 the platform's identity becomes the series labels, and cluster is added")
else:
    bad("O5 the exporter does not convert the platform identity to labels, emits target_info, or skips tenant_otlp")
rel = block(cfg, "prometheus.relabel", "tenant_otlp") or ""
if 'target_label = "cluster"' not in rel:
    bad("O5 tenant OTLP series carry no cluster label")

# ── O6: the Service ─────────────────────────────────────────────────────────
svc = next((d for d in docs(alloy) if d["kind"] == "Service" and d["metadata"]["name"] == "grafana-alloy-otlp"), None)
if not svc:
    bad("O6 no Service grafana-alloy-otlp: the endpoint platform-workload injects resolves nowhere")
else:
    ports = [p["port"] for p in svc["spec"]["ports"]]
    if svc["spec"].get("internalTrafficPolicy") == "Local" and ports == [4318] and svc["spec"]["selector"] == {"app": "grafana-alloy"}:
        ok("O6 grafana-alloy-otlp is node-local, on 4318 only, to the node agent")
    else:
        bad(f"O6 grafana-alloy-otlp is not node-local on 4318 to the node agent (ports {ports})")

# ── O7, O8: the two network paths ───────────────────────────────────────────
pol = docs(INFRA / "observability-network-policy.yaml")
allow = next(d for d in pol if d["metadata"]["name"] == "platform-observability-allow")
otlp_rules = [r for r in allow["spec"]["ingress"] if any(p.get("port") in (4317, 4318) for p in r.get("ports", []))]
good = [r for r in otlp_rules
        if r["from"] == [{"namespaceSelector": {"matchLabels": {"observability.platform.io/otlp": "enabled"}},
                          "podSelector": {"matchLabels": {"observability.platform.io/otlp-sender": "true"},
                                          "matchExpressions": SANDBOX_EXCLUDED}}]
        and [p["port"] for p in r["ports"]] == [4318]]
if len(otlp_rules) == 1 and good:
    ok("O7 the receiver admits only a sender pod (never a sandbox or peer) in an opted-in namespace, on 4318")
else:
    bad("O7 the receiver's ingress is not exactly one rule requiring both the namespace and the pod label on 4318")

eg = {d["metadata"]["name"]: d for d in docs(INFRA / "tenant-telemetry-egress.yaml")}
e = eg.get("tenant-otlp-egress")
want_sel = {"observability.platform.io/otlp-sender": "true",
            "k8s:io.cilium.k8s.namespace.labels.observability.platform.io/otlp": "enabled"}
if e and e["spec"]["endpointSelector"].get("matchLabels") == want_sel and \
        all(x in e["spec"]["endpointSelector"].get("matchExpressions", []) for x in SANDBOX_EXCLUDED) and \
        [p["port"] for r in e["spec"]["egress"] for tp in r["toPorts"] for p in tp["ports"]] == ["4318"]:
    ok("O8 egress to the receiver is granted only to a sender pod (never a sandbox or peer) in an opted-in namespace")
else:
    bad("O8 tenant-otlp-egress is missing or does not require both labels and 4318 alone")
kust = (INFRA / "kustomization.yaml").read_text()
if "tenant-telemetry-egress.yaml" not in kust:
    bad("O8 tenant-telemetry-egress.yaml is not in the spoke catalogue: the grant never reaches a cluster")

# ── O9: platform-workload ───────────────────────────────────────────────────
rc, so, se = workload_render({"otlp": True, "query": False})
if rc:
    bad(f"O9 platform-workload with telemetry.otlp does not render: {se.strip()[-200:]}")
else:
    ro = next(d for d in yaml.safe_load_all(so) if d and d["kind"] == "Rollout")
    pt = ro["spec"]["template"]
    env = {e["name"]: e.get("value") for e in pt["spec"]["containers"][0].get("env", [])}
    if pt["metadata"]["labels"].get("observability.platform.io/otlp-sender") == "true" and \
            env.get("OTEL_EXPORTER_OTLP_ENDPOINT") == "http://grafana-alloy-otlp.platform-observability.svc:4318" and \
            env.get("OTEL_EXPORTER_OTLP_PROTOCOL") == "http/protobuf":
        ok("O9 telemetry.otlp gives the pod the sender label and the platform's OTLP endpoint")
    else:
        bad("O9 telemetry.otlp does not give the pod the sender label and the platform's endpoint")
rc, so, _ = workload_render({"otlp": False, "query": False})
if rc == 0 and "observability.platform.io/" not in so and "OTEL_EXPORTER_OTLP" not in so:
    ok("O9 without telemetry.otlp, no sender label and no endpoint")
else:
    bad("O9 a workload that does not declare telemetry.otlp still renders the sender label or endpoint")
rc, _, se = workload_render({"otlp": False, "query": False},
                            {"podLabels": {"observability.platform.io/otlp-sender": "true"}})
if rc and "platform grant" in se:
    ok("O9 a workload cannot grant itself the sender label through podLabels")
else:
    bad("O9 podLabels can set observability.platform.io/otlp-sender without telemetry.otlp")

# ── O10: universal-tenant's namespace grant ─────────────────────────────────
base = {"tenantId": "acme", "appId": "probe", "clusterName": "acme-dev-01", "hubDomain": "hub.example",
        "environment": "dev"}
rc, so, se = helm(CHARTS / "universal-tenant", dict(base, observability={"otlp": True}))
ns = next((d for d in yaml.safe_load_all(so) if d and d["kind"] == "Namespace"), None) if rc == 0 else None
if ns and ns["metadata"]["labels"].get("observability.platform.io/otlp") == "enabled":
    ok("O10 observability.otlp opts the application's namespace in")
else:
    bad(f"O10 observability.otlp does not label the namespace {se.strip()[-200:] if rc else ''}")
rc, so, _ = helm(CHARTS / "universal-tenant", base)
ns = next((d for d in yaml.safe_load_all(so) if d and d["kind"] == "Namespace"), None) if rc == 0 else None
if ns and "observability.platform.io/otlp" not in ns["metadata"]["labels"]:
    ok("O10 an application that does not declare observability.otlp is not opted in")
else:
    bad("O10 the namespace is opted in without the declaration")

print("\n".join(out))
sys.exit(0)
