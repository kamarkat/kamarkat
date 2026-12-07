#!/usr/bin/env python3
"""ADR-078 addendum 11: Loki runs multi-tenant with box as platform tenant."""
import os
import re
import sys
from pathlib import Path
import yaml

ROOT = Path(os.environ.get("VALIDATE_ROOT", ".")).resolve()

checks = []


def ok(msg):
    checks.append(("OK", msg))


def bad(msg):
    checks.append(("BAD", msg))


def check(cond, good, err):
    ok(good) if cond else bad(err)


def river_blocks(text: str, prefix: str):
    out = []
    for m in re.finditer(prefix, text):
        i = text.index("{", m.end() - 1)
        depth = 0
        for j in range(i, len(text)):
            if text[j] == "{":
                depth += 1
            elif text[j] == "}":
                depth -= 1
                if depth == 0:
                    out.append((m.group(1), text[i + 1 : j]))
                    break
    return out


def check_loki_auth():
    for label, rel in (
        ("hub", "manifests/hub-core-services/loki/loki.yaml"),
        ("spoke", "manifests/spoke/spoke-catalog/infra/loki/loki.yaml"),
    ):
        p = ROOT / rel
        if not p.exists():
            bad(f"{label} Loki manifest missing at {rel}")
            continue
        docs = [d for d in yaml.safe_load_all(p.read_text()) if isinstance(d, dict)]
        cm = next((d for d in docs if d.get("kind") == "ConfigMap" and d.get("metadata", {}).get("name") == "loki"), None)
        cfg = yaml.safe_load(((cm or {}).get("data") or {}).get("config.yaml", "")) or {}
        check(
            cfg.get("auth_enabled") is True,
            f"{label} Loki enforces multi-tenancy (auth_enabled: true)",
            f"{label} Loki has auth_enabled={cfg.get('auth_enabled')!r}; must be True (ADR-078 add.11 §2)",
        )


def check_alloy_clients():
    alloy_files = (
        ("hub", ROOT / "manifests/hub-core-services/grafana-alloy/deployment.yaml"),
        ("spoke", ROOT / "manifests/spoke/spoke-catalog/infra/grafana-alloy.yaml"),
    )
    total_writers = 0
    for label, p in alloy_files:
        text = p.read_text()
        writers = river_blocks(text, r'loki\.write\s+"([^"]+)"\s*\{')
        check(bool(writers), f"{label} Alloy declares {len(writers)} loki.write sink(s)", f"{label} Alloy has no loki.write block")
        for wname, body in writers:
            total_writers += 1
            # For D8a platform writers, every endpoint must stamp tenant_id = "box".
            # Event pipeline writers using stage.tenant are checked explicitly when present.
            if 'url = "http://loki.platform-observability.svc:3100/loki/api/v1/push"' in body and "stage.tenant" not in body:
                eps = re.findall(r'endpoint\s*\{([^}]*)\}', body, re.S)
                has_box = bool(eps) and all(re.search(r'tenant_id\s*=\s*"box"', ep) for ep in eps)
                check(
                    has_box,
                    f'{label} Alloy loki.write "{wname}" pins tenant_id = "box"',
                    f'{label} Alloy loki.write "{wname}" omits tenant_id = "box"',
                )
            elif wname == "platform":
                has_box = bool(re.search(r'tenant_id\s*=\s*"box"', body))
                check(
                    has_box,
                    f'{label} Alloy loki.write "{wname}" pins tenant_id = "box"',
                    f'{label} Alloy loki.write "{wname}" omits tenant_id = "box"',
                )
    check(total_writers >= 2, f"verified {total_writers} Alloy loki.write client(s) across hub and spoke", f"expected >=2 Alloy loki.write clients, found {total_writers}")


def check_vmauth_routes():
    routes = (
        ("hub VMUser/grafana", "manifests/hub-core-services/victoriametrics/vmauth.yaml"),
        ("spoke VMUser/viewer", "manifests/spoke/spoke-catalog/infra/victoriametrics/vmauth.yaml"),
    )
    for label, rel in routes:
        p = ROOT / rel
        docs = [d for d in yaml.safe_load_all(p.read_text()) if isinstance(d, dict)]
        loki_refs = []
        for d in docs:
            if d.get("kind") != "VMUser":
                continue
            for ref in (d.get("spec") or {}).get("targetRefs") or []:
                st = ref.get("static") or {}
                urls = list(st.get("urls") or []) + ([st["url"]] if st.get("url") else [])
                if any("loki.platform-observability.svc" in u for u in urls):
                    loki_refs.append((d["metadata"]["name"], ref))
        check(bool(loki_refs), f"{label} routes to Loki", f"{label} has no Loki targetRef")
        for uname, ref in loki_refs:
            hdrs = ref.get("headers") or []
            check(
                "X-Scope-OrgID: box" in hdrs,
                f"{label} ({uname}) forces header 'X-Scope-OrgID: box' on Loki route",
                f"{label} ({uname}) Loki targetRef missing 'X-Scope-OrgID: box' in headers={hdrs!r}",
            )


def main():
    check_loki_auth()
    check_alloy_clients()
    check_vmauth_routes()
    for status, msg in checks:
        print(f"{status}\t{msg}")


if __name__ == "__main__":
    main()
