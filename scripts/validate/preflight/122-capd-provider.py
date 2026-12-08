#!/usr/bin/env python3
"""Validate ADR-122 CAPD provider contract and local bridge/truststore wiring."""
import os
import re
import subprocess
from pathlib import Path

import yaml

out = []


def ok(msg):
    out.append(("OK", msg))


def bad(msg):
    out.append(("BAD", msg))


def kustomize(path):
    r = subprocess.run(["kubectl", "kustomize", str(path)], capture_output=True, text=True)
    if r.returncode != 0:
        bad(f"kustomize build failed for {path}: {r.stderr.strip()}")
        return None
    return [d for d in yaml.safe_load_all(r.stdout) if d]


def main():
    # 1. CAPI provider manifest + versions.go + LocalProvider + infraname.
    prov_path = Path("internal/assets/manifests/core/capi-operator/providers/infrastructure-provider-docker.yaml")
    if not prov_path.is_file():
        bad(f"missing {prov_path}")
    else:
        doc = yaml.safe_load(prov_path.read_text()) or {}
        spec = doc.get("spec") or {}
        ver = spec.get("version", "")
        gates = ((spec.get("manager") or {}).get("featureGates") or {})
        v_src = Path("internal/kakt-cli/versions/versions.go").read_text()
        m = re.search(r'DockerInfraProviderVersion\s*=\s*"([^"]+)"', v_src)
        if not m or m.group(1) != ver:
            bad(f"CAPD version mismatch between {prov_path} ({ver!r}) and versions.go ({m.group(1) if m else 'unset'!r})")
        else:
            ok(f"CAPD InfrastructureProvider manifest and DockerInfraProviderVersion match ({ver})")
        if gates.get("ClusterTopology") is not True:
            bad(f"{prov_path} must set spec.manager.featureGates.ClusterTopology: true so CAPD accepts DockerClusterTemplate")
        else:
            ok("CAPD InfrastructureProvider enables ClusterTopology feature gate")

    # 2. Docker socket mount in kind config + LocalProvider CAPD wiring.
    cfg_src = Path("internal/kakt-cli/local/config.go").read_text()
    if "/var/run/docker.sock" not in cfg_src:
        bad("internal/kakt-cli/local/config.go does not mount /var/run/docker.sock into the kind hub node")
    else:
        ok("RenderKindConfig mounts /var/run/docker.sock into the kind hub node")

    lp_src = Path("internal/kakt-cli/bootstrap/provider_local.go").read_text()
    if "infrastructure-provider-docker.yaml" not in lp_src or '"capd"' not in lp_src:
        bad("LocalProvider must register InfrastructureProvider/docker and capd webhook pattern")
    else:
        ok("LocalProvider installs CAPD docker provider and waits for capd webhooks")

    # 3. manifests/providers/local renders ClusterClass, Composition, Cilium base, CSI addon.
    local_docs = kustomize("manifests/providers/local")
    if local_docs is not None:
        by_kn = {(d.get("kind"), (d.get("metadata") or {}).get("name")): d for d in local_docs}
        required = [
            ("ClusterClass", "spokepool-docker-v1"),
            ("DockerClusterTemplate", "spokepool-docker-cluster"),
            ("DockerMachineTemplate", "spokepool-docker-control-plane-machine"),
            ("DockerMachineTemplate", "spokepool-docker-worker-machine"),
            ("KubeadmControlPlaneTemplate", "spokepool-docker-control-plane"),
            ("KubeadmConfigTemplate", "spokepool-docker-worker-bootstrap"),
            ("ConfigMap", "cilium-config-base-docker"),
            ("Secret", "csi-addon-docker"),
            ("Composition", "spokepool-docker"),
        ]
        missing = [f"{k}/{n}" for k, n in required if (k, n) not in by_kn]
        if missing:
            bad(f"manifests/providers/local missing required CAPD objects: {', '.join(missing)}")
        else:
            ok("manifests/providers/local renders all CAPD ClusterClass, template, CNI, CSI, and Composition objects")

    # 4. spoke-catalog/providers/docker renders clean CNPG cluster with local-path.
    spoke_docs = kustomize("manifests/spoke/spoke-catalog/providers/docker")
    if spoke_docs is not None:
        cnpg = next((d for d in spoke_docs if d.get("kind") == "Cluster" and (d.get("metadata") or {}).get("name") == "shared-cnpg"), None)
        if not cnpg:
            bad("manifests/spoke/spoke-catalog/providers/docker missing CNPG Cluster/shared-cnpg")
        else:
            sc = ((cnpg.get("spec") or {}).get("storage") or {}).get("storageClass")
            if sc != "local-path":
                bad(f"docker spoke shared-cnpg storageClass is {sc!r}, want 'local-path'")
            else:
                ok("spoke-catalog/providers/docker configures shared-cnpg on local-path storage")

    # 5. Pure-Go JKS truststore + CRS secrets + provider-values (no local code paths).
    ts_path = Path("internal/kakt-cli/local/truststore.go")
    sub_src = Path("internal/kakt-cli/local/substitutes.go").read_text()
    br_src = Path("internal/kakt-cli/local/service_bridge.go").read_text()
    if not ts_path.is_file() or "BuildJavaTruststore" not in sub_src:
        bad("pure-Go Java truststore builder missing or not invoked by EnsureMkcertCA")
    elif "local-public-tls-trust" not in sub_src or "local-spoke-bridges" not in br_src:
        bad("local-public-tls-trust or local-spoke-bridges CRS Secret missing from local harness")
    else:
        ok("pure-Go JKS truststore and local spoke CRS Secrets (bridges + CA trust) are wired")

    # 6. No provider == local branches in spoke-catalog or ApplicationSets.
    for path in list(Path("manifests/spoke/spoke-catalog").rglob("*.yaml")) + \
                list(Path("manifests/argocd/environment-manager/templates").rglob("*.yaml")):
        txt = path.read_text()
        if re.search(r'\.provider\s*["\']?\s*==\s*["\']?local|eq\s+[^}]*\.provider\s+"local"', txt):
            bad(f"{path} branches on provider == local; hub DNS and CA trust must flow through provider values")
    if not any(o[0] == "BAD" for o in out[-1:]):
        ok("no provider == local code paths in ApplicationSets or spoke-catalog")

    # 7. docker allowed ONLY on local boxes; non-local boxes refuse docker.
    rb_src = Path("internal/kakt-cli/tenant/render_box.go").read_text()
    if 'ProviderDocker && boxProvider != constants.ProviderLocal' not in rb_src:
        bad("supportedCombination in render_box.go does not restrict docker to local boxes")
    else:
        ok("supportedCombination restricts docker workload clusters to local boxes only")


main()
for level, msg in out:
    print(f"{level}\t{msg}")
