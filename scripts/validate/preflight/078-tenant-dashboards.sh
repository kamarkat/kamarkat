#!/usr/bin/env bash
# ADR-078 add.12 §6 (amending add.2 §9): an application's dashboards, one child
# folder per group file, reconciled by grafana-operator alone. As rendered; the
# live half is cluster/078-tenant-dashboards.sh.
#
# A dashboard that escapes its prefix or names a foreign datasource still imports
# and still shows; the damage is a replaced platform dashboard. Logic in the
# sibling .py.
validate_tenant_dashboards() {
    section "An application's dashboards are grouped and confined (ADR-078 add.12 §6)"

    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/078-tenant-dashboards.py") || true
    if [[ -z "$out" ]]; then
        hard_fail "the tenant dashboards check produced no output"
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
}
