#!/usr/bin/env python3
"""Static contract checks for ADR-120 per-application tenant databases."""
import pathlib
import subprocess
import sys
import tempfile
import yaml

ROOT = pathlib.Path(".")
CHART = ROOT / "manifests/tenants/charts/universal-tenant"
LEGACY_FIXTURE = ROOT / "scripts/validate/fixtures/120-tenant-databases/legacy-database.yaml"
COMPOSITION = ROOT / "manifests/spoke/spoke-catalog/infra/tenant-db/composition.yaml"
SPOKE_XRD = ROOT / "manifests/spoke/spoke-catalog/infra/tenant-db/xrd.yaml"
HUB_XRD = ROOT / "manifests/hub-core-services/crossplane/tenant-platform/xrds/appdatabase-v1.yaml"


def ok(msg):
    print(f"OK\t{msg}")


def bad(msg):
    print(f"BAD\t{msg}")


def helm_render(values_dict_or_path, deploy_xr=None):
    cmd = ["helm", "template", "probe", str(CHART)]
    tmp = None
    if isinstance(values_dict_or_path, pathlib.Path):
        cmd += ["-f", str(values_dict_or_path)]
    else:
        tmp = tempfile.NamedTemporaryFile("w", suffix=".yaml", delete=False)
        yaml.safe_dump(values_dict_or_path, tmp)
        tmp.close()
        cmd += ["-f", tmp.name]
    if deploy_xr is not None:
        cmd += ["--set", f"deployXR={'true' if deploy_xr else 'false'}"]
    try:
        return subprocess.run(cmd, capture_output=True, text=True)
    finally:
        if tmp is not None:
            pathlib.Path(tmp.name).unlink(missing_ok=True)


def main():
    # 1. Legacy database fixture must fail rendering.
    legacy = helm_render(LEGACY_FIXTURE, deploy_xr=True)
    if legacy.returncode != 0 and "removed (ADR-120)" in legacy.stderr:
        ok("legacy database fixture fails Helm rendering with ADR-120 error")
    else:
        bad(f"legacy database fixture did not fail with ADR-120 error (rc={legacy.returncode}): {legacy.stderr.strip()}")

    # 2. Multi-database declaration renders one AppDatabase per key with no pooler-app / poolerSecretName.
    sample = {
        "tenantId": "example",
        "appId": "probe-a",
        "clusterName": "dev",
        "host": "probe-a.example.test",
        "hubDomain": "example.test",
        "oidcIssuer": "https://id.example.test",
        "databases": [
            {"key": "main", "pooler": {"maxConnections": 15}},
            {"key": "authz"},
        ],
    }
    res_xr = helm_render(sample, deploy_xr=True)
    if res_xr.returncode != 0:
        bad(f"valid 2-database universal-tenant chart failed deployXR=true render: {res_xr.stderr.strip()}")
    else:
        docs = [d for d in yaml.safe_load_all(res_xr.stdout) if isinstance(d, dict)]
        app_dbs = [d for d in docs if d.get("kind") == "AppDatabase"]
        got_keys = {d.get("spec", {}).get("dbKey") for d in app_dbs}
        expected_secrets = {d.get("spec", {}).get("dbKey"): d.get("spec", {}).get("credentialsSecretName") for d in app_dbs}
        if (
            len(app_dbs) == 2
            and got_keys == {"main", "authz"}
            and expected_secrets == {
                "main": "tenant-probe-a-main-db-credentials",
                "authz": "tenant-probe-a-authz-db-credentials",
            }
        ):
            ok("two declared databases render two AppDatabases with per-database credentialsSecretName")
        else:
            bad(f"unexpected AppDatabase rendering: keys={got_keys} secrets={expected_secrets}")
        if "pooler-app" in res_xr.stdout or "poolerSecretName" in res_xr.stdout:
            bad("rendered AppDatabase output still references pooler-app or poolerSecretName")
        else:
            ok("rendered AppDatabase output contains no pooler-app or poolerSecretName")

    res_wl = helm_render(sample, deploy_xr=False)
    if res_wl.returncode != 0:
        bad(f"valid 2-database universal-tenant chart failed deployXR=false render: {res_wl.stderr.strip()}")
    elif "pooler-app" in res_wl.stdout or "poolerSecretName" in res_wl.stdout:
        bad("rendered deployXR=false output still references pooler-app or poolerSecretName")
    else:
        ok("rendered deployXR=false output contains no pooler-app or poolerSecretName")

    # 3. Repository-wide absence of pooler-app Secret / poolerSecretName in manifests/ and operators/.
    stale_hits = []
    for base in (ROOT / "manifests", ROOT / "operators"):
        for path in base.rglob("*"):
            if not path.is_file() or path.suffix not in (".yaml", ".yml", ".tpl", ".go"):
                continue
            txt = path.read_text(encoding="utf-8", errors="ignore")
            if "pooler-app" in txt or "poolerSecretName" in txt:
                stale_hits.append(str(path))
    if stale_hits:
        bad(f"stale pooler-app / poolerSecretName found in: {', '.join(stale_hits)}")
    else:
        ok("no pooler-app Secret or poolerSecretName exists anywhere in manifests/ or operators/")

    # 4. TenantDatabase composition: direct fields + url in credential Secret, max_prepared_statements=200 on every pooler, CONNECT revoked from PUBLIC.
    comp = yaml.safe_load(COMPOSITION.read_text(encoding="utf-8"))
    resources = comp["spec"]["pipeline"][0]["input"]["resources"]
    by_name = {r["name"]: r for r in resources}

    cred = by_name.get("db-credentials-restore", {})
    cred_data = (
        cred.get("base", {})
        .get("spec", {})
        .get("forProvider", {})
        .get("manifest", {})
        .get("spec", {})
        .get("target", {})
        .get("template", {})
        .get("data", {})
    )
    direct_keys = {"username", "password", "database", "host", "port", "sslmode", "url"}
    missing_keys = sorted(direct_keys - set(cred_data.keys()))
    url_patches = [
        p for p in cred.get("patches", [])
        if p.get("toFieldPath") == "spec.forProvider.manifest.spec.target.template.data.url"
    ]
    if not missing_keys and cred_data.get("host") == "shared-cnpg-rw.platform-data.svc.cluster.local" and cred_data.get("port") == "5432" and url_patches:
        ok("TenantDatabase composition delivers direct fields and pooled url in one credential Secret per database")
    else:
        bad(f"TenantDatabase credential Secret contract incomplete: missing={missing_keys} host={cred_data.get('host')} url_patches={len(url_patches)}")

    poolers = [
        r for r in resources
        if r.get("base", {}).get("spec", {}).get("forProvider", {}).get("manifest", {}).get("kind") == "Pooler"
    ]
    bad_poolers = [
        r["name"] for r in poolers
        if r["base"]["spec"]["forProvider"]["manifest"]["spec"].get("pgbouncer", {}).get("parameters", {}).get("max_prepared_statements") != "200"
    ]
    if poolers and not bad_poolers:
        ok(f"all {len(poolers)} Pooler(s) in TenantDatabase composition set max_prepared_statements=\"200\"")
    else:
        bad(f"Pooler(s) missing max_prepared_statements=\"200\": poolers={[r['name'] for r in poolers]} bad={bad_poolers}")

    grant = by_name.get("db-connect-isolation", {})
    g_spec = grant.get("base", {}).get("spec", {}).get("forProvider", {})
    if g_spec.get("privileges") == ["CONNECT"] and g_spec.get("revokePublicOnDb") is True:
        ok("TenantDatabase composition revokes CONNECT from PUBLIC on each database")
    else:
        bad(f"db-connect-isolation Grant broken: privileges={g_spec.get('privileges')} revokePublicOnDb={g_spec.get('revokePublicOnDb')}")

    # 5. CEL validation rules present in both AppDatabase and TenantDatabase XRDs.
    expected_rules = {
        "self.tenantId.size() + self.appId.size() + self.dbKey.size() <= 49",
        "self.scopeId == self.tenantId + '-' + self.appId",
        "self.databaseName == self.tenantId + '-' + self.appId + '-' + self.dbKey + '-db'",
        "self.dbRoleName == 'tenant_' + self.tenantId + '_' + self.appId + '_' + self.dbKey + '_user'",
        "self.poolerName == self.tenantId + '-' + self.appId + '-' + self.dbKey + '-pooler'",
        "self.credentialsSecretName == 'tenant-' + self.appId + '-' + self.dbKey + '-db-credentials'",
        "self.passwordKey == self.dbKey + '-db-password'",
    }
    for label, path in (("AppDatabase XRD", HUB_XRD), ("TenantDatabase XRD", SPOKE_XRD)):
        xrd = yaml.safe_load(path.read_text(encoding="utf-8"))
        rules = {
            item.get("rule")
            for item in xrd["spec"]["versions"][0]["schema"]["openAPIV3Schema"]["properties"]["spec"].get("x-kubernetes-validations", [])
        }
        missing = sorted(expected_rules - rules)
        if not missing:
            ok(f"{label} carries all {len(expected_rules)} CEL name/budget rules")
        else:
            bad(f"{label} missing CEL rules: {missing}")


if __name__ == "__main__":
    main()
