#!/usr/bin/env bash
# ADR-121: per-application OpenFGA authorizer isolation, as rendered.
# The live half is cluster/121-authorizer-isolation.sh.
validate_authorizer_isolation() {
    section "ADR-121 Per-application OpenFGA isolation (rendered)"

    if ! command -v helm >/dev/null 2>&1; then
        soft_fail "helm not installed; cannot render universal-tenant chart"
        return 0
    fi

    local out rc=0
    out=$(cd "$VALIDATE_ROOT" && VALIDATE_ROOT="$VALIDATE_ROOT" python3 "$VALIDATE_DIR/preflight/121-authorizer-isolation.py") || rc=$?
    if (( rc != 0 )) || [[ -z "$out" ]]; then
        hard_fail "authorizer isolation checker failed (rc=${rc})"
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
