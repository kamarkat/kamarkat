#!/usr/bin/env bash
# ADR-030 makes two requirements that are invisible when broken, because a rotated
# credential does not fail at rotation time:
#
#   #1 Every ExternalSecret carries a non-zero refreshInterval. Without it ESO syncs
#      once and never reconciles again, so drift and accidental deletion of the
#      target Secret are never noticed.
#   #3 A workload consuming a rotating Secret must roll when it changes. Processes
#      read credentials at startup; ESO rewrites the Secret in place; nothing
#      restarts the pod. The old value keeps working until it is revoked or expires,
#      so the outage lands long after the rotation that caused it and looks
#      unrelated to it.
#
# Both were violated platform-wide: one ExternalSecret had no refreshInterval, and
# FIVE of five ESO-secret consumers had no rolling-update trigger — Stakater Reloader
# was deployed and annotated nothing at all.
validate_secret_rotation_contract() {
    section "Secret rotation contract (ADR-030 #1, #3)"

    # rc is captured because an EMPTY result and a CRASHED checker are the same
    # string. This check read `-z "$out"` as "no violations" and passed while
    # python was exiting non-zero on every run, printing a traceback to stderr
    # that no caller reads. A checker that cannot run has not found nothing.
    local out rc=0
    out=$(cd "$VALIDATE_ROOT" && python3 - <<'PY'
import glob, subprocess, yaml

def iter_docs():
    for f in glob.glob("manifests/**/*.yaml", recursive=True):
        try:
            for d in yaml.safe_load_all(open(f)):
                if d:
                    yield f, d
        except Exception:
            continue
    for fx in sorted(glob.glob("scripts/validate/fixtures/121-authorizer-isolation/valid.yaml")):
        r = subprocess.run(["helm", "template", "probe", "manifests/tenants/charts/universal-tenant", "-f", fx],
                           capture_output=True, text=True)
        if r.returncode == 0:
            for d in yaml.safe_load_all(r.stdout):
                if d:
                    yield fx, d

docs_cache = list(iter_docs())
es_targets = {}
for f, d in docs_cache:
    if not isinstance(d, dict):
        continue
    if d.get("kind") != "ExternalSecret":
        continue
    ri = d["spec"].get("refreshInterval")
    name = (d["spec"].get("target") or {}).get("name") or d["metadata"]["name"]
    es_targets[name] = f
    if ri in (None, "0", "0s"):
        print("\t".join(["BAD", "#1 " + d["metadata"]["name"],
                         "refreshInterval is %r — ESO syncs once and never reconciles" % ri]))

def secrets_used(spec):
    used = set()
    for v in spec.get("volumes") or []:
        s = (v.get("secret") or {}).get("secretName")
        if s:
            used.add(s)
    for c in (spec.get("containers") or []) + (spec.get("initContainers") or []):
        for e in c.get("env") or []:
            r = ((e.get("valueFrom") or {}).get("secretKeyRef") or {}).get("name")
            if r:
                used.add(r)
        for ef in c.get("envFrom") or []:
            r = (ef.get("secretRef") or {}).get("name")
            if r:
                used.add(r)
    return used

for f, d in docs_cache:
    if not isinstance(d, dict):
        continue
    if d.get("kind") not in ("Deployment", "StatefulSet", "DaemonSet"):
        continue
    spec = (d.get("spec") or {}).get("template", {}).get("spec", {}) or {}
    rotating = secrets_used(spec) & set(es_targets)
    if not rotating:
        continue
    ann = d["metadata"].get("annotations") or {}
    if any(k.startswith(("reloader.stakater.com", "secret.reloader.stakater.com")) for k in ann):
        continue
    print("\t".join(["BAD", "#3 " + d["metadata"]["name"],
                     "consumes rotating secret(s) %s with no rolling-update trigger"
                     % ",".join(sorted(rotating))]))
PY
) || rc=$?
    if (( rc != 0 )); then
        hard_fail "the rotation checker exited ${rc} — it inspected nothing, and an empty result from a crashed checker is not a passing one"
        return 1
    fi

    if [[ -z "$out" ]]; then
        pass "every ExternalSecret reconciles, and every consumer rolls on rotation"
        return 0
    fi

    local tag what msg
    while IFS=$'\t' read -r tag what msg; do
        [[ "$tag" == "BAD" ]] || continue
        hard_fail "ADR-030 $what — $msg"
    done <<< "$out"
}
