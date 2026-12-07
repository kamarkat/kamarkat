#!/usr/bin/env bash
# ADR-122: CAPD (docker) managed-cluster provider wiring on local boxes.
# Validates that the local box mounts the Docker socket, bundles CAPD v1.13.7,
# delivers ClusterClass spokepool-docker-v1 and spokepool-docker composition,
# restricts `docker` spokes to `local` boxes, and wires hub DNS/CA + Java JKS
# truststore as provider values with zero `provider == local` branches in
# compositions, ApplicationSets, or spoke-catalog.
validate_capd_provider() {
    section "ADR-122: CAPD (docker) managed-cluster provider & local trust wiring"

    platform_source_available \
        "internal/assets/manifests/core/capi-operator/providers/infrastructure-provider-docker.yaml" \
        "manifests/providers/local/kustomization.yaml" \
        "manifests/spoke/spoke-catalog/providers/docker/kustomization.yaml" \
        "internal/kakt-cli/local/truststore.go" || return 0

    local out
    out=$(cd "$VALIDATE_ROOT" && python3 "$VALIDATE_DIR/preflight/122-capd-provider.py") || true

    if [[ -z "$out" ]]; then
        hard_fail "CAPD provider preflight check produced no output"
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
