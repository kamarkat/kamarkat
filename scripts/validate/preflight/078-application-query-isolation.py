#!/usr/bin/env python3
"""ADR-078 add.12 §4 and §7: an application reads only its own namespace's
metrics, through an in-cluster route the platform scopes, and receives where
its telemetry goes as published values. As rendered; the live half is
cluster/078-application-telemetry.sh.

WHY THIS EXISTS

The namespace boundary is one query argument on one VMUser. Drop the suffix, add
a path, select users from a namespace a tenant writes to, or let the token's
reader see a second Secret, and the route still answers every query -- with
someone else's series. None of those changes fails a sync. Each is pinned here,
together with the network grants on both sides of the route.

Emits OK/BAD lines for the shell wrapper.
"""
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
INFRA = ROOT / "manifests/spoke/spoke-catalog/infra"
CHARTS = ROOT / "manifests/tenants/charts"
ALLOWED_PATHS = ["/api/v1/query", "/api/v1/query_range", "/api/v1/series", "/api/v1/labels", "/api/v1/label/.+/values"]
NS = "tenant-acme-probe"
SANDBOX_EXCLUDED = [{"key": "agents.x-k8s.io/sandbox", "operator": "DoesNotExist"},
                    {"key": "compute.nutgraf.in/session-peer", "operator": "DoesNotExist"}]
ID = "acme-probe"

out = []
def ok(m): out.append(f"OK\t{m}")
def bad(m): out.append(f"BAD\t{m}")


def docs(path):
    return [d for d in yaml.safe_load_all(path.read_text()) if d]


def ut(observability):
    values = {"tenantId": "acme", "appId": "probe", "clusterName": "acme-dev-01", "hubDomain": "hub.example",
              "environment": "dev", "observability": observability}
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as f:
        yaml.safe_dump(values, f)
    r = subprocess.run(["helm", "template", "t", str(CHARTS / "universal-tenant"), "-f", f.name],
                       capture_output=True, text=True)
    if r.returncode:
        bad(f"universal-tenant does not render with observability={observability}: {r.stderr.strip()[-200:]}")
        return []
    return [d for d in yaml.safe_load_all(r.stdout) if d]


def find(ds, kind, name, ns=None):
    return next((d for d in ds if d["kind"] == kind and d["metadata"]["name"] == name
                 and (ns is None or d["metadata"].get("namespace") == ns)), None)


# ── Q1: the application VMAuth ──────────────────────────────────────────────
vm = docs(INFRA / "victoriametrics/vmauth.yaml")
app = find(vm, "VMAuth", "application")
if not app:
    bad("Q1 no VMAuth `application`: the application route does not exist")
else:
    s = app["spec"]
    if s.get("userNamespaceSelector") == {"matchLabels": {"kubernetes.io/metadata.name": "platform-observability"}} \
            and s.get("userSelector") == {"matchLabels": {"observability.platform.io/vmauth": "application"}} \
            and s.get("selectAllByDefault") is False:
        ok("Q1 the application route takes users only from platform-observability, by its own label")
    else:
        bad("Q1 the application VMAuth selects users outside platform-observability or without its label: a tenant could author its own unscoped user")
    if s.get("podMetadata", {}).get("labels", {}).get("observability.platform.io/component") == "vmauth-application":
        ok("Q1 the application route's pods carry their own component label")
    else:
        bad("Q1 the application route's pods are not labelled vmauth-application: its network policy selects nothing")
routes = [p for p in INFRA.rglob("*.yaml") if "vmauth-application" in p.read_text()
          and any(d.get("kind") in ("HTTPRoute", "ReferenceGrant") and "vmauth-application" in yaml.safe_dump(d)
                  for d in docs(p))]
if routes:
    bad(f"Q1 a route or grant reaches vmauth-application ({[str(r) for r in routes]}): the application route stays in-cluster")
else:
    ok("Q1 no route or ReferenceGrant publishes the application VMAuth")

# ── Q2: the per-application user, token and its reader ──────────────────────
on = ut({"query": True})
u = find(on, "VMUser", f"app-{ID}", "platform-observability")
if not u:
    bad("Q2 observability.query renders no VMUser in platform-observability")
else:
    tr = u["spec"]["targetRefs"]
    if u["metadata"]["labels"].get("observability.platform.io/vmauth") == "application":
        ok("Q2 the application's user is on the application route")
    else:
        bad("Q2 the application's user is not labelled for the application route")
    if len(tr) == 1 and tr[0].get("paths") == ALLOWED_PATHS:
        ok("Q2 the user reaches only query, query_range, series, labels and label values")
    else:
        bad(f"Q2 the user's paths are {[t.get('paths') for t in tr]}: only the five read paths are allowed")
    if all(t.get("target_path_suffix") == f"/?extra_label=namespace={NS}" for t in tr):
        ok(f"Q2 every request carries extra_label=namespace={NS}, set by the platform")
    else:
        bad("Q2 a target does not carry the namespace as a mandatory extra_label: the route is unscoped")
    if u["spec"].get("tokenRef") == {"name": f"vmauth-app-{ID}", "key": "password"}:
        ok("Q2 the user authenticates with the application's own generated token")
    else:
        bad("Q2 the user's tokenRef is not the application's generated token")
for kind in ("Password", "ExternalSecret"):
    if not find(on, kind, f"vmauth-app-{ID}", "platform-observability"):
        bad(f"Q2 no {kind} vmauth-app-{ID} in platform-observability: the token is never generated")
role = find(on, "Role", f"app-{ID}-query-token", "platform-observability")
if role and role["rules"] == [{"apiGroups": [""], "resources": ["secrets"],
                               "resourceNames": [f"vmauth-app-{ID}"], "verbs": ["get"]}]:
    ok("Q2 the token's reader may get that one Secret and nothing else")
else:
    bad("Q2 the token reader's Role is missing or reaches more than the one Secret")
rb = find(on, "RoleBinding", f"app-{ID}-query-token", "platform-observability")
if rb and rb["subjects"] == [{"kind": "ServiceAccount", "name": "probe-observability-query", "namespace": NS}]:
    ok("Q2 only the application's own reader ServiceAccount is bound")
else:
    bad("Q2 the Role is bound to something other than the application's reader")
es = find(on, "ExternalSecret", "probe-observability-query", NS)
if es and es["spec"]["data"] == [{"secretKey": "token", "remoteRef": {"key": f"vmauth-app-{ID}", "property": "password"}}]:
    ok("Q2 the application receives its token, and only its token")
else:
    bad("Q2 the application's ExternalSecret does not read exactly its own token")

off = ut({})
leak = [f"{d['kind']}/{d['metadata']['name']}" for d in off
        if d["metadata"].get("namespace") == "platform-observability" or d["kind"] == "VMUser"
        or d["metadata"]["name"] == "probe-observability-query"]
if not leak:
    ok("Q3 an application that does not declare observability.query gets no user, token or reader")
else:
    bad(f"Q3 rendered without the declaration: {leak}")

# ── Q4, Q5: both sides of the network path ──────────────────────────────────
pol = docs(INFRA / "observability-network-policy.yaml")
q = find(pol, "NetworkPolicy", "platform-observability-application-query")
if q and q["spec"]["podSelector"] == {"matchLabels": {"observability.platform.io/component": "vmauth-application"}} \
        and q["spec"]["ingress"] == [{"from": [{"namespaceSelector": {"matchLabels": {"observability.platform.io/query": "enabled"}},
                                                 "podSelector": {"matchLabels": {"observability.platform.io/query-client": "true"},
                                                                 "matchExpressions": SANDBOX_EXCLUDED}}],
                                       "ports": [{"protocol": "TCP", "port": 8427}]}]:
    ok("Q4 the application route admits only a query-client pod in an opted-in namespace, on 8427")
else:
    bad("Q4 the application route's ingress is missing or does not require both labels on 8427 alone")
allow = find(pol, "NetworkPolicy", "platform-observability-allow")
if any(any(p.get("port") == 8427 for p in r.get("ports", [])) for r in allow["spec"]["ingress"]):
    bad("Q4 the namespace-wide allow admits 8427: every VMAuth would be reachable")
eg = {d["metadata"]["name"]: d for d in docs(INFRA / "tenant-telemetry-egress.yaml")}
e = eg.get("tenant-observability-query-egress")
if e and e["spec"]["endpointSelector"].get("matchLabels") == {
        "observability.platform.io/query-client": "true",
        "k8s:io.cilium.k8s.namespace.labels.observability.platform.io/query": "enabled"} \
        and all(x in e["spec"]["endpointSelector"].get("matchExpressions", []) for x in SANDBOX_EXCLUDED) \
        and [p["port"] for r in e["spec"]["egress"] for tp in r["toPorts"] for p in tp["ports"]] == ["8427"]:
    ok("Q5 egress to the application route is granted only to a query-client pod in an opted-in namespace")
else:
    bad("Q5 tenant-observability-query-egress is missing or does not require both labels and 8427 alone")

# ── Q6: the published values (§7) ──────────────────────────────────────────
full = ut({"otlp": True, "query": True, "dashboards": True})
cm = find(full, "ConfigMap", "probe-observability", NS)
want = {"GRAFANA_URL": "https://grafana.hub.example", "GRAFANA_METRICS_DATASOURCE": "acme-dev-01-metrics",
        "GRAFANA_LOGS_DATASOURCE": "acme-dev-01-logs", "GRAFANA_FOLDER_UID": "probe-dev",
        "OTEL_EXPORTER_OTLP_ENDPOINT": "http://grafana-alloy-otlp.platform-observability.svc:4318",
        "OTEL_EXPORTER_OTLP_PROTOCOL": "http/protobuf",
        "OBSERVABILITY_QUERY_URL": "http://vmauth-application.platform-observability.svc:8427",
        "OBSERVABILITY_QUERY_TOKEN_SECRET": "probe-observability-query"}
if cm and cm["data"] == want:
    ok("Q6 the application's observability coordinates are published, and no credential with them")
else:
    bad(f"Q6 probe-observability is missing or differs: {cm and cm['data']}")
if not find(off, "ConfigMap", "probe-observability", NS):
    ok("Q6 nothing is published to an application that declares none of it")
else:
    bad("Q6 probe-observability is published without any observability declaration")

print("\n".join(out))
sys.exit(0)
