#!/usr/bin/env python3
"""Resolve every spoke ExternalSecret's effective remoteRef.key and assert it lands
inside the cluster's own OpenBao scope (ADR-117 §4): spokes/<cluster>/platform, or
an application scope spokes/<cluster>/tenants/<app>. The cluster's policy reads
nothing else, so a key outside it is a secret that can never sync.

Kept as a real file rather than a heredoc: the logic parses YAML that itself contains
quotes and Go-template braces, and embedding it in `$(... <<'PY' ...)` has already
produced two separate bash parsing failures.

Emits tab-separated lines the shell wrapper classifies:
    OK<TAB><message>
    BAD<TAB><name><TAB><message>
    NONE                     (nothing rendered)
"""
import subprocess
import sys
import tempfile

from pathlib import Path
import yaml

CELL = "test-cell"  # stand-in for the ArgoCD {{.name}} substitution
PLATFORM = f"spokes/{CELL}/platform"
TENANTS = f"spokes/{CELL}/tenants/"
STORES = {"openbao-platform", "tenant-secret-store"}
# THE REAL RENDER ROOTS, not the provider-neutral base.
#
# This built .../infra alone, which is what providers/<prov>/kustomization.yaml
# lists FIRST and not what any box renders: each provider root also pulls in
# ../../provider/<prov>, and an ExternalSecret contributed there was invisible
# here. cert-manager/hetzner-dns-cert-manager lives in the hetzner overlay, so a
# correct ApplicationSet patch for it was reported as patching an object the
# catalogue does not render -- while the object itself, reading the project root,
# went unexamined for exactly as long.
#
# The union across providers is the right set: a patch may legitimately target an
# object only one provider contributes, and every provider root includes infra.
CATALOG_ROOTS = sorted(
    str(d) for d in Path("manifests/spoke/spoke-catalog/providers").iterdir()
    if (d / "kustomization.yaml").is_file()
)

CHART = "manifests/argocd/environment-manager"
APPSET = "platform-spoke-catalog"


def die(msg):
    print(f"BAD\t-\t{msg}")
    sys.exit(0)


def run(cmd, what):
    r = subprocess.run(cmd, capture_output=True, text=True)
    if r.returncode != 0:
        first = (r.stderr.strip().splitlines() or ["unknown error"])[0]
        die(f"{what}: {first}")
    return r.stdout


# ── 1. package & render the spoke-catalog charts with templated-fields ───────
secrets = {}
with tempfile.TemporaryDirectory() as pkg_dir:
    run(["bash", "scripts/package/tenant-and-catalog-charts.sh", "0.0.0-test", pkg_dir],
        "tenant-and-catalog-charts.sh failed")
    catalog_charts = sorted(
        d for d in Path(pkg_dir).iterdir()
        if d.is_dir() and d.name.startswith("platform-spoke-catalog-")
    )
    if not catalog_charts:
        die("no platform-spoke-catalog-* chart produced by tenant-and-catalog-charts.sh")

    for chart_dir in catalog_charts:
        prov = chart_dir.name.removeprefix("platform-spoke-catalog-")
        out = run(["helm", "template", "test-catalog", str(chart_dir),
                   "--set", f"spokeName={CELL}",
                   "--set", f"global.provider={prov}",
                   "--set", "global.environmentSlug=dev",
                   "--set", "global.hubDomain=example.test",
                   "--set", "global.previewDomain=example-preview.test",
                   "--set", "global.boxId=example-box",
                   "--set", "global.region=hel1"],
                  f"helm template failed for {chart_dir.name}")
        for doc in yaml.safe_load_all(out):
            if not doc or doc.get("kind") != "ExternalSecret":
                continue
            name = doc["metadata"]["name"]
            store = (doc["spec"].get("secretStoreRef") or {}).get("name", "")
            if (doc["spec"].get("data") or []) and store not in STORES and name not in secrets:
                print(f"BAD\t{name}\treads store {store!r}, not the cluster's own OpenBao store")
            for df in (doc["spec"].get("dataFrom") or []):
                if not (df.get("sourceRef") or {}).get("generatorRef"):
                    print(f"BAD\t{name}\tuses dataFrom — no index for a per-cell scope")
            secrets[name] = [d.get("remoteRef", {}).get("key", "")
                             for d in (doc["spec"].get("data") or [])
                             if not (d.get("sourceRef") or {}).get("generatorRef")]

if not secrets:
    print("NONE")
    sys.exit(0)

# ── 2. verify staged environment-manager wires spokeName onto platform-spoke-catalog ──
_decl = tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False)
_r = subprocess.run(["scripts/validate/management-declaration-fixture.sh"],
                    capture_output=True, text=True)
if _r.returncode != 0:
    raise SystemExit("the management declaration fixture could not be rendered: " + _r.stderr)
_decl.write(_r.stdout)
_decl.close()
DECL_FIXTURE = _decl.name

with tempfile.TemporaryDirectory() as em_stage:
    run(["bash", "scripts/package/bundle-chart.sh", "0.0.0-test", em_stage],
        "bundle-chart.sh failed")
    rendered = run(["helm", "template", f"{em_stage}/platform-bundle",
                    "--set", "environmentSlug=dev",
                    "--set", "provider=hybrid",
                    "--set", "boxId=example-box",
                    "--set", "publicTlsIssuer=letsencrypt-prod",
                    "--set", "instanceRepoURL=https://github.com/example-org/example-gitops",
                    "--set", "hubDomain=example.test",
                    "--set", "global.hubDomain=example.test",
                    "--set", "global.previewDomain=example-preview.test",
                    "-f", DECL_FIXTURE],
                   "environment-manager chart does not render")

appset = next((d for d in yaml.safe_load_all(rendered)
               if d and d.get("kind") == "ApplicationSet"
               and d.get("metadata", {}).get("name") == APPSET), None)
if appset is None:
    die(f"ApplicationSet {APPSET} not found in the rendered chart")

source = ((appset["spec"].get("template") or {}).get("spec") or {}).get("source") or {}
helm_vals = yaml.safe_load((source.get("helm") or {}).get("values") or "") or {}
if (helm_vals.get("platform-spoke-catalog") or {}).get("spokeName") != "{{.name}}":
    die("platform-spoke-catalog does not forward spokeName: '{{.name}}' to the packaged chart")

# ── 3. every resolved key must land inside the cell prefix ───────────────────
clean = True
for name, keys in sorted(secrets.items()):
    for i, key in enumerate(keys):
        if not key or key == PLATFORM or key.startswith(TENANTS):
            continue
        clean = False
        if "PLACEHOLDER" in key:
            print(f"BAD\t{name}\tdata[{i}] still resolves to {key!r} — "
                  f"no ApplicationSet patch substitutes the cluster name")
        else:
            print(f"BAD\t{name}\tdata[{i}] resolves to {key!r}, outside "
                  f"spokes/<cluster>/{{platform,tenants/<app>}} (ADR-117 §4)")
if clean:
    print(f"OK\t{len(secrets)} spoke ExternalSecret(s) resolve inside the cluster's own OpenBao scope")
