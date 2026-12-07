#!/usr/bin/env python3
"""ADR-121: rendered validation for per-application OpenFGA authorizer isolation."""
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path
import yaml

ROOT = Path(os.environ.get("VALIDATE_ROOT", ".")).resolve()
CHART = ROOT / "manifests/tenants/charts/universal-tenant"
FIXTURES = ROOT / "scripts/validate/fixtures/121-authorizer-isolation"
XRD = ROOT / "manifests/hub-core-services/crossplane/tenant-platform/xrds/ainativesaas-v1.yaml"
GW_DIR = ROOT / "manifests/hub-core-services/gateway"
HUB_OP_FILES = [
    ROOT / "operators/hub-operator/internal/secrets/store.go",
    ROOT / "operators/hub-operator/internal/controller/ainativesaas_controller.go",
]
ALERTS = ROOT / "manifests/spoke/spoke-catalog/infra/platform-alerts/openfga-alerts.yaml"
KUST = ROOT / "manifests/spoke/spoke-catalog/infra/kustomization.yaml"
ALLOY = ROOT / "manifests/spoke/spoke-catalog/infra/grafana-alloy.yaml"
CATALOG = ROOT / "manifests/architecture/component-catalog.yaml"

checks = []


def ok(msg):
    checks.append(("OK", msg))


def bad(msg):
    checks.append(("BAD", msg))


def check(cond, good, err):
    ok(good) if cond else bad(err)


def render(values_path: Path):
    r = subprocess.run(
        ["helm", "template", "probe", str(CHART), "-f", str(values_path)],
        capture_output=True,
        text=True,
    )
    return r.returncode, r.stdout, r.stderr


def parse_docs(text: str):
    return [d for d in yaml.safe_load_all(text) if isinstance(d, dict)]


def main():
    # 1. Refusal fixtures
    refusals = [
        ("undeclared-db.yaml", "undeclared database"),
        ("no-workloads.yaml", "at least one workload"),
        ("unknown-workload.yaml", "unknown workload"),
    ]
    for fname, substr in refusals:
        rc, _, stderr = render(FIXTURES / fname)
        check(
            rc != 0 and substr in stderr,
            f"fixture {fname} refused by universal-tenant ({substr})",
            f"fixture {fname} was not refused with {substr!r} (rc={rc}, stderr={stderr.strip()!r})",
        )

    # 2. Capability absent renders zero OpenFGA resources
    valid_vals = yaml.safe_load((FIXTURES / "valid.yaml").read_text())
    off_vals = {k: v for k, v in valid_vals.items() if k != "capabilities"}
    with tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False) as tf:
        yaml.safe_dump(off_vals, tf)
        off_path = Path(tf.name)
    try:
        rc, stdout, stderr = render(off_path)
    finally:
        off_path.unlink(missing_ok=True)
    if rc != 0:
        bad(f"universal-tenant failed without capabilities.openfga: {stderr.strip()}")
    else:
        off_fga = [d for d in parse_docs(stdout) if "openfga" in (d.get("metadata", {}).get("name") or "")]
        check(not off_fga, "without capabilities.openfga, zero OpenFGA resources render", f"unexpected OpenFGA resources rendered when disabled: {[d['metadata']['name'] for d in off_fga]}")

    # 3. Valid OpenFGA declaration
    rc, stdout, stderr = render(FIXTURES / "valid.yaml")
    if rc != 0:
        bad(f"valid OpenFGA fixture failed to render: {stderr.strip()}")
        emit()
        return

    docs = parse_docs(stdout)
    app_id = valid_vals["appId"]
    ns = f"tenant-{valid_vals['tenantId']}-{app_id}"
    db_secret = f"tenant-{valid_vals['tenantId']}-authz-db-credentials"
    server_secret = f"{app_id}-openfga-server-token"
    client_secret = f"{app_id}-openfga-token"
    svc_name = f"{app_id}-openfga"
    mig_name = f"{app_id}-openfga-migrate"

    # Gateway check
    gw_kinds = [d for d in docs if d.get("kind") in ("Gateway", "HTTPRoute", "Ingress")]
    gw_files_with_fga = [
        p.name for p in GW_DIR.rglob("*.yaml")
        if "openfga" in p.read_text().lower()
    ]
    check(
        not gw_kinds and not gw_files_with_fga,
        "OpenFGA has no Gateway, HTTPRoute, or Ingress exposure",
        f"unexpected gateway/ingress exposure: kinds={len(gw_kinds)}, files={gw_files_with_fga}",
    )

    # Deployment checks
    dep = next((d for d in docs if d.get("kind") == "Deployment" and d["metadata"]["name"] == svc_name), None)
    if not dep:
        bad(f"missing Deployment {svc_name}")
    else:
        spec = dep["spec"]["template"]["spec"]
        c = spec["containers"][0]
        img = c.get("image", "")
        check(
            bool(re.search(r"@sha256:[0-9a-f]{64}$", img)),
            f"OpenFGA server image pinned by digest ({img})",
            f"OpenFGA server image not pinned by digest: {img!r}",
        )
        args = c.get("args") or []
        check("--grpc-addr=127.0.0.1:8081" in args, "OpenFGA gRPC bound to loopback 127.0.0.1:8081 only", f"OpenFGA gRPC addr must be 127.0.0.1:8081, got {args}")
        check("--authn-method=preshared" in args and "--max-tuples-per-write=100" in args and "--datastore-engine=postgres" in args,
              "OpenFGA enforces preshared authn, postgres datastore, and max-tuples-per-write=100",
              f"OpenFGA missing required runtime flags in {args}")
        env = {e["name"]: e for e in c.get("env") or []}
        uri_ref = ((env.get("OPENFGA_DATASTORE_URI") or {}).get("valueFrom") or {}).get("secretKeyRef") or {}
        check(
            uri_ref.get("name") == db_secret and uri_ref.get("key") == "url",
            "OpenFGA server reads pooled database url",
            f"OpenFGA server OPENFGA_DATASTORE_URI ref wrong: {uri_ref}",
        )
        key_ref = ((env.get("OPENFGA_AUTHN_PRESHARED_KEYS") or {}).get("valueFrom") or {}).get("secretKeyRef") or {}
        check(
            key_ref.get("name") == server_secret and key_ref.get("key") == "OPENFGA_AUTHN_PRESHARED_KEYS",
            f"OpenFGA server consumes pre-shared key from {server_secret}",
            f"OpenFGA server key ref wrong: {key_ref}",
        )
        anns = dep["metadata"].get("annotations") or {}
        reload_val = anns.get("secret.reloader.stakater.com/reload", "")
        check(
            anns.get("argocd.argoproj.io/sync-wave") == "2" and server_secret in reload_val and db_secret in reload_val,
            "OpenFGA Deployment runs in sync-wave 2 and reloads on token or DB rotation",
            f"OpenFGA Deployment missing sync-wave 2 or reload annotation: {anns}",
        )

    # Migration Job checks
    job = next((d for d in docs if d.get("kind") == "Job" and d["metadata"]["name"] == mig_name), None)
    if not job:
        bad(f"missing Job {mig_name}")
    else:
        jc = job["spec"]["template"]["spec"]["containers"][0]
        jimg = jc.get("image", "")
        check(bool(re.search(r"@sha256:[0-9a-f]{64}$", jimg)), "OpenFGA migrate Job pinned by digest", f"migrate image not pinned by digest: {jimg!r}")
        jenv = {e["name"]: e for e in jc.get("env") or []}
        used_keys = {((e.get("valueFrom") or {}).get("secretKeyRef") or {}).get("key") for e in jenv.values()}
        check(
            "url" not in used_keys and {"username", "password", "host", "port", "database", "sslmode"}.issubset(used_keys),
            "OpenFGA migration Job connects over direct fields (no url)",
            f"OpenFGA migration Job secret keys wrong: {sorted(k for k in used_keys if k)}",
        )
        janns = job["metadata"].get("annotations") or {}
        check(janns.get("argocd.argoproj.io/sync-wave") == "1", "OpenFGA migration Job runs in sync-wave 1 before server", f"OpenFGA migration Job sync-wave wrong: {janns}")

    # Service checks
    svc = next((d for d in docs if d.get("kind") == "Service" and d["metadata"]["name"] == svc_name), None)
    if not svc:
        bad(f"missing Service {svc_name}")
    else:
        ports = [p.get("port") for p in svc["spec"].get("ports") or []]
        check(ports == [8080], "OpenFGA Service exposes HTTP port 8080 only (no gRPC/metrics)", f"OpenFGA Service ports must be [8080], got {ports}")

    # ConfigMap & ExternalSecrets checks
    cm = next((d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == svc_name), None)
    check(
        cm is not None and cm.get("data", {}).get("OPENFGA_API_URL") == f"http://{svc_name}.{ns}.svc.cluster.local:8080" and cm.get("data", {}).get("OPENFGA_MAX_TUPLES_PER_WRITE") == "100",
        f"ConfigMap {svc_name} exports OPENFGA_API_URL and OPENFGA_MAX_TUPLES_PER_WRITE=100",
        f"ConfigMap {svc_name} missing or incorrect: {cm}",
    )

    ess = [d for d in docs if d.get("kind") == "ExternalSecret" and any(x.get("remoteRef", {}).get("property") == "openfga-api-token" for x in d.get("spec", {}).get("data") or [])]
    es_names = {d["metadata"]["name"]: d for d in ess}
    check(
        set(es_names.keys()) == {server_secret, client_secret},
        f"openfga-api-token delivered solely by ExternalSecrets {server_secret} and {client_secret}",
        f"unexpected ExternalSecrets reading openfga-api-token: {sorted(es_names.keys())}",
    )
    if client_secret in es_names:
        allowed = (es_names[client_secret]["metadata"].get("annotations") or {}).get("platform.kamarkat.io/allowed-workloads", "")
        check(allowed == "api", "client token ExternalSecret restricts allowed-workloads to declared workloads ('api' only)", f"unexpected allowed-workloads on client ExternalSecret: {allowed!r}")

    # CiliumNetworkPolicy checks
    cnps = {d["metadata"]["name"]: d for d in docs if d.get("kind") == "CiliumNetworkPolicy"}
    srv_cnp = cnps.get(svc_name)
    if not srv_cnp:
        bad(f"missing CiliumNetworkPolicy {svc_name}")
    else:
        ingress = srv_cnp["spec"].get("ingress") or []
        p8080 = [r for r in ingress if any(p.get("port") == "8080" for to in r.get("toPorts", []) for p in to.get("ports", []))]
        p2112 = [r for r in ingress if any(p.get("port") == "2112" for to in r.get("toPorts", []) for p in to.get("ports", []))]
        other_ports = [p.get("port") for r in ingress for to in r.get("toPorts", []) for p in to.get("ports", []) if p.get("port") not in ("8080", "2112")]
        from_8080 = [ep.get("matchLabels", {}) for r in p8080 for ep in r.get("fromEndpoints", [])]
        from_2112 = [ep.get("matchLabels", {}) for r in p2112 for ep in r.get("fromEndpoints", [])]
        check(
            from_8080 == [{"app": "api", "k8s:io.kubernetes.pod.namespace": ns}],
            "OpenFGA HTTP :8080 admitted solely from declared workload 'api' in app namespace",
            f"OpenFGA :8080 ingress sources must be [app=api in {ns}], got {from_8080}",
        )
        check(
            from_2112 == [{"app": "grafana-alloy-cluster", "k8s:io.kubernetes.pod.namespace": "platform-observability"}],
            "OpenFGA metrics :2112 admitted solely from grafana-alloy-cluster in platform-observability",
            f"OpenFGA :2112 ingress sources wrong: {from_2112}",
        )
        check(not other_ports, "no other ingress ports (including gRPC :8081) admitted to OpenFGA", f"unexpected OpenFGA ingress ports: {other_ports}")

    cli_cnp = cnps.get(f"{svc_name}-client-egress")
    if not cli_cnp:
        bad(f"missing CiliumNetworkPolicy {svc_name}-client-egress")
    else:
        exprs = cli_cnp["spec"].get("endpointSelector", {}).get("matchExpressions") or []
        vals = next((e.get("values") for e in exprs if e.get("key") == "app"), [])
        check(vals == ["api"], "client egress policy selects declared workload 'api' only", f"client egress policy selected {vals!r}")

    # XRD, hub-operator, alerts, Alloy, catalog
    xrd_text = XRD.read_text()
    check("openfga" in xrd_text and "capabilities.openfga.key" in xrd_text, "AINativeSaaS XRD validates capabilities.openfga and CEL key membership", "AINativeSaaS XRD missing capabilities.openfga or CEL rule")
    hub_text = "\n".join(p.read_text() for p in HUB_OP_FILES)
    check("openfga-api-token" in hub_text and "reconcileOpenFGAToken" in hub_text, "hub-operator reconciles openfga-api-token when OpenFGA is declared", "hub-operator missing openfga-api-token reconciler")
    alerts_text = ALERTS.read_text() if ALERTS.exists() else ""
    check(
        all(a in alerts_text for a in ("OpenFGAInstanceDown", "OpenFGAMigrationFailed", "OpenFGADatastoreErrors")) and "platform-alerts/openfga-alerts.yaml" in KUST.read_text(),
        "spoke alerts (OpenFGAInstanceDown, OpenFGAMigrationFailed, OpenFGADatastoreErrors) wired in kustomization",
        "spoke OpenFGA alerts missing or not referenced in kustomization.yaml",
    )
    alloy_text = ALLOY.read_text()
    check(
        'prometheus.scrape "openfga"' in alloy_text and 'openfga_migration_jobs' in alloy_text,
        "spoke Alloy scrapes OpenFGA metrics and forwards openfga migration failure series",
        "spoke Alloy missing OpenFGA metrics scrape or migration job relabel",
    )
    check("docker.io/openfga/openfga" in CATALOG.read_text(), "OpenFGA registered in component-catalog.yaml", "OpenFGA missing from component-catalog.yaml")

    emit()


def emit():
    for status, msg in checks:
        print(f"{status}\t{msg}")


if __name__ == "__main__":
    main()
