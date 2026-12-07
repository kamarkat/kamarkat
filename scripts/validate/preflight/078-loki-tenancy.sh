#!/usr/bin/env bash
# ADR-078 addendum 11: Loki runs multi-tenant (box) across hub and spokes, as rendered.
# The live half is cluster/078-loki-tenancy.sh.
validate_loki_tenancy() {
    section "ADR-078 addendum 11: Loki multi-tenancy (rendered)"

    local out rc=0
    out=$(cd "$VALIDATE_ROOT" && VALIDATE_ROOT="$VALIDATE_ROOT" python3 "$VALIDATE_DIR/preflight/078-loki-tenancy.py") || rc=$?
    if (( rc != 0 )) || [[ -z "$out" ]]; then
        hard_fail "Loki tenancy checker failed (rc=${rc})"
        return 1
    fi

    local tag msg
    while IFS=$'\t' read -r tag msg; do
        [[ -z "$tag" ]] && continue
        case "$tag" in
            OK)  pass "$msg" ;;
            BAD) hard_fail "$msg" ;;
            *)   note "$msg" ;;
        esac
    done <<< "$out"
}
