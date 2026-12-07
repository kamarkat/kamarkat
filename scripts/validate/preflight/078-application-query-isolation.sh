#!/usr/bin/env bash
# ADR-078 add.12 §4, §7: an application reads only its own namespace's metrics,
# through an in-cluster route the platform scopes, and receives its
# observability coordinates as published values. As rendered; the live half is
# cluster/078-application-telemetry.sh.
#
# The namespace boundary is one query argument on one VMUser; removing it, adding
# a path or widening the token's reader changes nothing a sync reports. Logic in
# the sibling .py.
validate_application_query_isolation() {
    section "An application reads only its own namespace (ADR-078 add.12 §4, §7)"

    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/078-application-query-isolation.py") || true
    if [[ -z "$out" ]]; then
        hard_fail "the application query isolation check produced no output"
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
