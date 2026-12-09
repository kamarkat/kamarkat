#!/usr/bin/env bash
# ADR-123 Stage 2: the analytics capability as managed clusters render it --
# the box, cluster and resource scopes, the per-application declaration, the
# workload grants, name derivation, image pins. Logic in the sibling .py.
validate_analytics_stage2() {
    section "Analytics renders only where the box and the cluster opt in, as the platform derives it (ADR-123 Stage 2)"

    if ! command -v helm >/dev/null 2>&1; then
        soft_fail "helm not installed; cannot render the analytics charts"
        return 0
    fi
    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/123-analytics-stage2.py") || true
    if [[ -z "$out" ]]; then
        hard_fail "the analytics Stage 2 render check produced no output"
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
