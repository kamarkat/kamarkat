#!/usr/bin/env bash
# ADR-123: the platform Cube configuration (Node) and the Go side agree on the
# contract's names: headers, environment, the scope dimension. Logic in the
# sibling .py.
validate_analytics_contract_names() {
    section "The Cube configuration and Go agree on the analytics contract's names (ADR-123)"

    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/123-analytics-contract-names.py") || true
    if [[ -z "$out" ]]; then
        hard_fail "the analytics contract names check produced no output"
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
