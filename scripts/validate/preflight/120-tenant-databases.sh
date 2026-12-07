#!/usr/bin/env bash
# ADR-120: tenant application database declarations and isolation, as rendered.
# The live half is cluster/120-tenant-databases.sh; both gate ADR-120.
validate_tenant_databases() {
    section "ADR-120: tenant application database declarations & pooler isolation (rendered)"

    if ! command -v helm >/dev/null 2>&1; then
        soft_fail "helm not installed; cannot render universal-tenant chart"
        return 0
    fi

    platform_source_available \
        "manifests/spoke/spoke-catalog/infra/tenant-db/composition.yaml" \
        "manifests/spoke/spoke-catalog/infra/tenant-db/xrd.yaml" \
        "manifests/hub-core-services/crossplane/tenant-platform/xrds/appdatabase-v1.yaml" \
        "manifests/tenants/charts/universal-tenant/Chart.yaml" || return 0

    local out rc=0
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/120-tenant-databases.py" 2>&1) || rc=$?

    if [[ -z "$out" ]]; then
        hard_fail "tenant databases preflight check produced no output (exit=$rc)"
        return 0
    fi

    local line
    while IFS= read -r line; do
        [[ -z "$line" ]] && continue
        case "$line" in
            OK*)  pass "$(printf '%s' "$line" | cut -f2-)" ;;
            BAD*) hard_fail "$(printf '%s' "$line" | cut -f2-)" ;;
            *)    note "$line" ;;
        esac
    done <<< "$out"
    if [[ $rc -ne 0 ]]; then
        hard_fail "120-tenant-databases.py exited with status $rc"
    fi
}
