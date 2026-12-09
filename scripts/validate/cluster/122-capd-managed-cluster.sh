#!/usr/bin/env bash
# scope: path
# ADR-122: live CAPD managed cluster, local DNS rewrite, SeaweedFS bridge, and
# CA + Java JKS truststore verification.
validate_capd_managed_cluster() {
    section "ADR-122: CAPD managed cluster & hub reachability"

    local box_provider=""
    if [[ -n "${ZERO_OPS_DIR:-}" && -f "$ZERO_OPS_DIR/registry/box.yaml" ]]; then
        box_provider=$(awk '/^provider:/{print $2; exit}' "$ZERO_OPS_DIR/registry/box.yaml" 2>/dev/null || true)
    fi
    if [[ "$box_provider" != "local" ]]; then
        inapplicable "box provider is ${box_provider:-unknown}, not local; CAPD managed cluster check applies only to local boxes"
        return 0
    fi

    # 1. CAPD InfrastructureProvider + Docker socket mount on hub.
    local ready sock
    ready=$(kc get infrastructureprovider docker -n platform-capi -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    if [[ "$ready" == "True" ]]; then
        pass "hub InfrastructureProvider/docker is Ready=True"
    else
        hard_fail "hub InfrastructureProvider/docker Ready=${ready:-missing} (expected True)"
    fi

    sock=$(kc get pods -n platform-capi -l cluster.x-k8s.io/provider=infrastructure-docker -o jsonpath='{.items[0].spec.volumes[?(@.name=="dockersock")].hostPath.path}' 2>/dev/null || true)
    if [[ "$sock" == "/var/run/docker.sock" ]]; then
        pass "capd-controller-manager mounts /var/run/docker.sock"
    else
        hard_fail "capd-controller-manager missing /var/run/docker.sock mount (${sock:-none})"
    fi

    # 2. SpokePool, CAPI Cluster, DockerCluster Ready/Available, and worker node labeled cleanly.
    local sp_ready c_ready worker_nodes
    sp_ready=$(kc get spokepool "$SPOKE_CLUSTER_NAME" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    c_ready=$(kc get cluster "$SPOKE_CLUSTER_NAME" -n platform-capi -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true)
    if [[ -z "$c_ready" ]]; then
        c_ready=$(kc get cluster "$SPOKE_CLUSTER_NAME" -n platform-capi -o jsonpath='{.status.conditions[?(@.type=="Available")].status}' 2>/dev/null || true)
    fi
    if [[ "$sp_ready" == "True" && "$c_ready" == "True" ]]; then
        pass "SpokePool/$SPOKE_CLUSTER_NAME and CAPI Cluster are Ready=True"
    else
        hard_fail "SpokePool Ready=${sp_ready:-missing}, CAPI Cluster Ready/Available=${c_ready:-missing} for $SPOKE_CLUSTER_NAME"
    fi

    worker_nodes=$(kc_spoke get nodes -l 'workload-location=on-prem,node-role.kubernetes.io/worker=' --no-headers 2>/dev/null | awk '$2=="Ready"{c++} END{print c+0}')
    if [[ "$worker_nodes" -ge 1 ]]; then
        pass "CAPD spoke $SPOKE_CLUSTER_NAME has $worker_nodes Ready worker node(s) labeled workload-location=on-prem & worker"
    else
        hard_fail "CAPD spoke $SPOKE_CLUSTER_NAME has 0 Ready worker nodes with workload-location=on-prem + node-role.kubernetes.io/worker"
    fi

    # 3. CoreDNS internal gateway rewrite + hub Gateway bridge Service & Endpoints.
    local corefile gw_ip s3_ip
    corefile=$(kc_spoke get configmap coredns -n kube-system -o jsonpath='{.data.Corefile}' 2>/dev/null || true)
    if echo "$corefile" | grep -q "kakt-local-hub-gateway\.platform-local-infra\.svc\.cluster\.local"; then
        pass "spoke CoreDNS rewrites *.<hubDomain> to kakt-local-hub-gateway.platform-local-infra.svc.cluster.local"
    else
        hard_fail "spoke CoreDNS missing kakt-local-hub-gateway rewrite for *.<hubDomain>"
    fi

    gw_ip=$(kc_spoke get endpointslices -n platform-local-infra -l kubernetes.io/service-name=kakt-local-hub-gateway -o jsonpath='{.items[0].endpoints[0].addresses[0]}' 2>/dev/null || true)
    s3_ip=$(kc_spoke get endpointslices -n platform-local-infra -l kubernetes.io/service-name=seaweedfs-s3 -o jsonpath='{.items[0].endpoints[0].addresses[0]}' 2>/dev/null || true)
    if [[ -n "$gw_ip" && -n "$s3_ip" && "$gw_ip" != 127.* ]]; then
        pass "spoke platform-local-infra bridges resolve hub Gateway ($gw_ip) and SeaweedFS S3 ($s3_ip)"
    else
        hard_fail "spoke platform-local-infra bridge EndpointSlices invalid (gw=${gw_ip:-none}, s3=${s3_ip:-none})"
    fi

    # 4. public-tls-trust ConfigMap has both ca-certificates.crt and Java JKS cacerts (magic 0xFEEDFEED).
    local jks_magic has_crt
    has_crt=$(kc_spoke get configmap public-tls-trust -n cert-manager -o jsonpath='{.data.ca-certificates\.crt}' 2>/dev/null | grep -c "BEGIN CERTIFICATE" || true)
    jks_magic=$(kc_spoke get configmap public-tls-trust -n cert-manager -o jsonpath='{.binaryData.cacerts}' 2>/dev/null | base64 -d 2>/dev/null | od -An -N4 -tx1 | tr -d ' \n' || true)
    if [[ "$has_crt" -ge 1 && "$jks_magic" == "feedfeed" ]]; then
        pass "spoke cert-manager/public-tls-trust delivers PEM bundle ($has_crt certs) and valid Java JKS cacerts (0x$jks_magic)"
    else
        hard_fail "spoke cert-manager/public-tls-trust invalid (crt_certs=$has_crt, jks_magic=${jks_magic:-missing})"
    fi

    # 5. Live reachability from spoke pod: resolve & HTTPS-verify id.<hubDomain> using public-tls-trust CA and reach SeaweedFS S3.
    local probe_out
    probe_out=$(kc_spoke delete pod capd-reachability-probe -n platform-ops --ignore-not-found >/dev/null 2>&1; \
        kc_spoke run capd-reachability-probe --rm -i --restart=Never --pod-running-timeout=3m -n platform-ops \
        --image=curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69 \
        --overrides='{"spec":{"tolerations":[{"operator":"Exists"}],"volumes":[{"name":"ca","configMap":{"name":"public-tls-trust"}}],"containers":[{"name":"capd-reachability-probe","image":"curlimages/curl:8.11.1@sha256:c1fe1679c34d9784c1b0d1e5f62ac0a79fca01fb6377cdd33e90473c6f9f9a69","command":["sh","-ec","oidc=$(curl -fsS --cacert /ca/ca-certificates.crt https://id.localtest.me/.well-known/openid-configuration | head -c 64); s3code=$(curl -s -o /dev/null -w \"%{http_code}\" http://seaweedfs-s3.platform-local-infra.svc.cluster.local:8333/); echo \"OIDC=$oidc S3=$s3code\""],"volumeMounts":[{"name":"ca","mountPath":"/ca","readOnly":true}]}]}}' \
        2>&1 || true)
    if echo "$probe_out" | grep -q "OIDC={" && echo "$probe_out" | grep -qE "S3=(200|403)"; then
        pass "CAPD spoke pod reached https://id.localtest.me with box CA and SeaweedFS S3 bridge"
    else
        hard_fail "CAPD spoke pod failed hub/S3 reachability probe: $(echo "$probe_out" | tail -n 5 | tr '\n' ' ')"
    fi
}
