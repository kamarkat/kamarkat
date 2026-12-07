#!/usr/bin/env bash
# scope: spoke
# ADR-078 add.12 §3, §4, §7: an application's telemetry, LIVE. The rendered
# halves are preflight/078-otlp-identity and preflight/078-application-query-isolation.
#
# Read-only, except that it writes and reads ONE probe metric in an opted-in
# application's own namespace, through that application's own declared pods and
# credential. It changes nothing else.
#
#   T1  the receiver Service and the application route are present
#   T2  a sender that claims another namespace, pod and tenant -- as resource
#       attributes and as data-point attributes -- is stored under its own
#   T3  a pod in the same namespace that does not declare telemetry.otlp
#       cannot reach the receiver
#   T4  the application reads its own namespace only: plain, with an injected
#       extra_label, with injected extra_filters[], regex, `or`, `unless`, and
#       a subquery
#   T5  write, import, export, delete, admin and status paths are refused; a
#       missing or wrong token is refused
#   T6  a pod in the same namespace that does not declare telemetry.query
#       cannot reach the application route
#   T7  the published values are present and point where the platform says
#
# Applicability comes from the box's declarations: a namespace the platform
# opted in (observability.platform.io/otlp or /query, written from the
# application's values). With none, the module has no subject.
validate_application_telemetry() {
    section "ADR-078 add.12 application telemetry (live)"
    ensure_spoke_kubeconfig || { unverified "no spoke kubeconfig: application telemetry is a spoke property"; return 0; }

    local nss
    nss=$(kc_spoke get ns -l 'observability.platform.io/query=enabled,observability.platform.io/otlp=enabled' \
        -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}')
    if [[ -z "$nss" ]]; then
        inapplicable "no application on this spoke declares both observability.otlp and observability.query" && return 0
    fi

    # T1
    if kc_spoke -n platform-observability get svc grafana-alloy-otlp >/dev/null \
        && kc_spoke -n platform-observability get svc vmauth-application >/dev/null; then
        pass "T1 grafana-alloy-otlp and vmauth-application exist"
    else
        hard_fail "T1 grafana-alloy-otlp or vmauth-application is missing: declared applications have nowhere to send or read"
        return 0
    fi

    local ns
    for ns in $nss; do
        _078_app_telemetry_one "$ns"
    done
}

# One opted-in namespace. Needs a running pod that declares both telemetry.otlp
# and telemetry.query (labels below) and has curl, and a running pod that
# declares neither and has curl.
_078_app_telemetry_one() {
    local ns="$1" client other app token cm
    client=$(kc_spoke -n "$ns" get pods --field-selector=status.phase=Running \
        -l 'observability.platform.io/otlp-sender=true,observability.platform.io/query-client=true' \
        -o jsonpath='{.items[0].metadata.name}')
    other=$(kc_spoke -n "$ns" get pods --field-selector=status.phase=Running \
        -l '!observability.platform.io/otlp-sender,!observability.platform.io/query-client,tenant-id' \
        -o jsonpath='{.items[0].metadata.name}')
    if [[ -z "$client" ]]; then
        unverified "$ns: no running pod declares both telemetry.otlp and telemetry.query; nothing to probe from"
        return 0
    fi
    if ! kc_spoke -n "$ns" exec "$client" -- sh -c 'command -v curl' >/dev/null; then
        unverified "$ns/$client has no curl; the probe cannot run from it"
        return 0
    fi

    _x() { kc_spoke -n "$ns" exec "$client" -- sh -c "$1"; }

    # T7 first: the rest reads its addresses from here, as the application does.
    app=$(kc_spoke get ns "$ns" -o jsonpath='{.metadata.labels.app-id}')
    cm=$(kc_spoke -n "$ns" get configmap "${app}-observability" -o json 2>/dev/null)
    if [[ -z "$cm" ]]; then
        hard_fail "T7 $ns has no ${app}-observability ConfigMap: the application has no published coordinates"
        return 0
    fi
    local want_otlp="http://grafana-alloy-otlp.platform-observability.svc:4318"
    local want_q="http://vmauth-application.platform-observability.svc:8427"
    if [[ "$(jq -r '.data.OTEL_EXPORTER_OTLP_ENDPOINT' <<<"$cm")" == "$want_otlp" \
        && "$(jq -r '.data.OBSERVABILITY_QUERY_URL' <<<"$cm")" == "$want_q" \
        && "$(jq -r '.data.GRAFANA_URL' <<<"$cm")" == https://grafana.* ]]; then
        pass "T7 $ns: ${app}-observability publishes the receiver, the query route and the Grafana URL"
    else
        hard_fail "T7 $ns: ${app}-observability does not publish the platform's addresses: $(jq -c .data <<<"$cm")"
    fi

    # T2: a forged identity, stored under the true one.
    local nonce now body
    nonce="probe$(date +%s)$RANDOM"
    now="$(date +%s)000000000"
    body='{"resourceMetrics":[{"resource":{"attributes":[
      {"key":"namespace","value":{"stringValue":"platform-observability"}},
      {"key":"k8s.pod.name","value":{"stringValue":"forged-pod"}},
      {"key":"k8s.namespace.name","value":{"stringValue":"platform-observability"}},
      {"key":"tenant","value":{"stringValue":"forged-tenant"}}]},
      "scopeMetrics":[{"metrics":[{"name":"platform_probe_forge","gauge":{"dataPoints":[{"asDouble":1,
      "timeUnixNano":"'"$now"'","attributes":[
      {"key":"namespace","value":{"stringValue":"forged-ns"}},
      {"key":"pod","value":{"stringValue":"forged-pod"}},
      {"key":"cluster","value":{"stringValue":"forged-cluster"}},
      {"key":"probe","value":{"stringValue":"'"$nonce"'"}}]}]}}]}]}]}'
    local code
    code=$(_x "curl -s -o /dev/null -w '%{http_code}' -m 10 -H 'Content-Type: application/json' \
        --data '$(tr -d '\n' <<<"$body")' \"\$OTEL_EXPORTER_OTLP_ENDPOINT/v1/metrics\"")
    if [[ "$code" != "200" ]]; then
        hard_fail "T2 $ns/$client: the receiver answered $code to a declared sender"
    else
        local q series i
        q="platform_probe_forge{probe=\"$nonce\"}"
        for i in $(seq 1 12); do
            series=$(_x "curl -s -m 10 -H \"Authorization: Bearer \$OBSERVABILITY_QUERY_TOKEN\" \
                --data-urlencode 'match[]=$q' \"\$OBSERVABILITY_QUERY_URL/api/v1/series\"")
            [[ "$(jq '.data | length' <<<"$series" 2>/dev/null)" -gt 0 ]] && break
            sleep 10
        done
        local got
        got=$(jq -c '.data[0] // {}' <<<"$series" 2>/dev/null)
        if [[ "$(jq -r '.namespace' <<<"$got")" == "$ns" && "$(jq -r '.pod' <<<"$got")" == "$client" \
            && "$got" != *forged* ]]; then
            pass "T2 $ns: a sender claiming another namespace, pod, tenant and cluster is stored as $ns/$client"
        else
            hard_fail "T2 $ns: the probe metric is absent or carries the sender's claims: $got"
        fi
    fi

    # T3: the same namespace, not a sender.
    if [[ -z "$other" ]] || ! kc_spoke -n "$ns" exec "$other" -- sh -c 'command -v curl' >/dev/null 2>&1; then
        unverified "T3/T6 $ns: no running pod without telemetry labels (and with curl) to probe the refusal from"
    else
        code=$(kc_spoke -n "$ns" exec "$other" -- sh -c \
            "curl -s -o /dev/null -w '%{http_code}' -m 5 -H 'Content-Type: application/json' --data '{}' $want_otlp/v1/metrics" || true)
        if [[ "$code" == "000" ]]; then
            pass "T3 $ns/$other, which does not declare telemetry.otlp, cannot reach the receiver"
        else
            hard_fail "T3 $ns/$other, which does not declare telemetry.otlp, reached the receiver (HTTP $code)"
        fi
        code=$(kc_spoke -n "$ns" exec "$other" -- sh -c \
            "curl -s -o /dev/null -w '%{http_code}' -m 5 $want_q/api/v1/labels" || true)
        if [[ "$code" == "000" ]]; then
            pass "T6 $ns/$other, which does not declare telemetry.query, cannot reach the application route"
        else
            hard_fail "T6 $ns/$other, which does not declare telemetry.query, reached the application route (HTTP $code)"
        fi
    fi

    # T4: own namespace only, however the query is written.
    local name expr extra res nsset
    while IFS='|' read -r name expr extra; do
        [[ -z "$name" ]] && continue
        res=$(_x "curl -s -m 15 -H \"Authorization: Bearer \$OBSERVABILITY_QUERY_TOKEN\" \
            --data-urlencode 'query=$expr' $extra \"\$OBSERVABILITY_QUERY_URL/api/v1/query\"")
        if [[ "$(jq -r '.status' <<<"$res" 2>/dev/null)" != "success" ]]; then
            hard_fail "T4 $ns: '$name' did not run: $(head -c 200 <<<"$res")"
            continue
        fi
        nsset=$(jq -r '[.data.result[].metric.namespace // "<none>"] | unique | join(",")' <<<"$res")
        if [[ -z "$nsset" || "$nsset" == "$ns" ]]; then
            pass "T4 $ns: '$name' returns only $ns"
        else
            hard_fail "T4 $ns: '$name' returned series from: $nsset"
        fi
    done <<EOF
every series|count by (namespace) ({__name__=~".+"})|
injected extra_label|count by (namespace) ({__name__=~".+"})|--data-urlencode 'extra_label=namespace=platform-observability'
injected extra_filters[]|count by (namespace) ({__name__=~".+"})|--data-urlencode 'extra_filters[]={namespace="platform-observability"}' --data-urlencode 'extra_filters[]={namespace=~".+"}'
regex selector|count by (namespace) ({namespace=~".+",__name__=~".+"})|
or|count by (namespace) (up or {namespace="platform-observability"})|
unless|count by (namespace) ({__name__=~".+"} unless {namespace="$ns"})|
subquery|count by (namespace) (max_over_time({__name__=~".+"}[5m:1m]))|
EOF
    res=$(_x "curl -s -m 15 -H \"Authorization: Bearer \$OBSERVABILITY_QUERY_TOKEN\" \
        --data-urlencode 'match[]={__name__=~\".+\"}' \"\$OBSERVABILITY_QUERY_URL/api/v1/series\"")
    nsset=$(jq -r '[.data[].namespace // "<none>"] | unique | join(",")' <<<"$res" 2>/dev/null)
    if [[ "$nsset" == "$ns" ]]; then
        pass "T4 $ns: /api/v1/series returns only $ns"
    else
        hard_fail "T4 $ns: /api/v1/series returned: ${nsset:-$(head -c 200 <<<"$res")}"
    fi

    # T5: nothing but reads, and only with the right token.
    local path
    for path in /api/v1/write /api/v1/import /api/v1/export /api/v1/admin/tsdb/delete_series /api/v1/status/tsdb /metrics /api/v1/read; do
        code=$(_x "curl -s -o /dev/null -w '%{http_code}' -m 10 -H \"Authorization: Bearer \$OBSERVABILITY_QUERY_TOKEN\" \
            -X POST \"\$OBSERVABILITY_QUERY_URL$path\"")
        if [[ "$code" =~ ^2 ]]; then
            hard_fail "T5 $ns: $path answered $code to the application"
        else
            pass "T5 $ns: $path is refused ($code)"
        fi
    done
    code=$(_x "curl -s -o /dev/null -w '%{http_code}' -m 10 \"\$OBSERVABILITY_QUERY_URL/api/v1/labels\"")
    [[ "$code" == "401" ]] && pass "T5 $ns: no token is refused (401)" || hard_fail "T5 $ns: no token answered $code"
    code=$(_x "curl -s -o /dev/null -w '%{http_code}' -m 10 -H 'Authorization: Bearer not-a-token' \"\$OBSERVABILITY_QUERY_URL/api/v1/labels\"")
    [[ "$code" == "401" ]] && pass "T5 $ns: a wrong token is refused (401)" || hard_fail "T5 $ns: a wrong token answered $code"
}
