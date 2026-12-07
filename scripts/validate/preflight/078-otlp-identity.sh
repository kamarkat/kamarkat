#!/usr/bin/env bash
# ADR-078 add.12 §3: an application's OTLP telemetry carries the platform's
# identity, never the sender's, and only a declaring pod in an opted-in namespace
# reaches the receiver. As rendered; the live half is
# cluster/078-application-telemetry.sh.
#
# The namespace label is the boundary add.12 §4's query route filters on. A
# receiver that kept the sender's attributes made that boundary the sender's to
# choose, while every component reported healthy. Logic in the sibling .py.
validate_otlp_identity() {
    section "OTLP telemetry carries the platform's identity (ADR-078 add.12 §3)"

    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/078-otlp-identity.py") || true
    if [[ -z "$out" ]]; then
        hard_fail "the OTLP identity check produced no output"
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
