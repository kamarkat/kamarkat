{{/*
The workload's values, defaults applied and required fields checked, as JSON.

A library chart's own values.yaml never reaches the chart that depends on it
(its values would nest under `platform-workload:`), so the defaults live here and
are merged under the app's `workload:` block. Everything the templates read goes
through this one place, so a default is written once.

Root keys, unchanged from the charts this replaces: tenantId, appId, costCenter
(admission requires all three: enforce-tenant-abi, require-cost-labels).
*/}}
{{- define "platform-workload.defaults" -}}
class: stateless-web
image:
  repository: ""
  digest: ""
  pullSecret: ghcr-pull-secret
replicas: 1
canarySteps:
  - setWeight: 100
command: []
ports:
  http: 3000
  metrics: null
probes:
  # Liveness never depends on anything outside the process: an issuer or
  # database outage must not restart every healthy pod.
  liveness:
    path: /health
    initialDelaySeconds: 15
    periodSeconds: 10
    failureThreshold: 3
  # Readiness carries the dependencies (ADR-022): bffAuth's `readiness` serves
  # this path, 503 until the issuer's keys are held.
  readiness:
    path: /health/ready
    initialDelaySeconds: 5
    periodSeconds: 5
    failureThreshold: 3
  startup: null
resources:
  requests: {cpu: 50m, memory: 96Mi}
  limits: {cpu: 500m, memory: 256Mi}
env: []
envFrom: []
extraVolumes: []
extraVolumeMounts: []
podLabels: {}
terminationGracePeriodSeconds: 30
# ADR-078 add.12: this workload's own telemetry. Each needs the application's
# universal-tenant `observability` grant as well; the pod label alone reaches
# nothing.
#   otlp   send OTLP/HTTP to the cluster's receiver: the sender label and the
#          standard OTEL_EXPORTER_OTLP_* variables. Traces are not accepted.
#   query  read this application's own namespace's metrics: the client label,
#          OBSERVABILITY_QUERY_URL and OBSERVABILITY_QUERY_TOKEN.
telemetry:
  otlp: false
  query: false
# ADR-123: this workload's role in its application's analytics. Each needs the
# application's universal-tenant capabilities.analytics declaration naming this
# workload in that role; the pod label alone reaches nothing.
#   ingestion  raw.append on the application's analytics database:
#              ANALYTICS_DB_* and ANALYTICS_DB_PASSWORD_FILE.
#   calling    Cube: ANALYTICS_CUBE_URL and ANALYTICS_TOKEN_FILE.
#   builder    the platform registry and signing: ANALYTICS_REGISTRY,
#              ANALYTICS_SIGNING_URL and ANALYTICS_SIGNING_TOKEN_FILE.
analytics:
  ingestion: false
  calling: false
  builder: false
spreadAcrossNodes: true
serviceAccount:
  automountToken: false
networkPolicy:
  name: ""
  allowFromSameApp: []
  allowToSameApp: []
  sharedPostgres: false
  allowLifecycleCallbacks: false
  ingress: []
  egress: []
migration:
  enabled: false
  strategy: presync-hook
  image: ""
  command: []
  env: []
  envFrom: []
  sqlFiles: ""
  podSecurityContext: {}
  extraVolumes: []
  extraVolumeMounts: []
  backoffLimit: 2
  activeDeadlineSeconds: 240
  resources:
    requests: {cpu: 50m, memory: 64Mi}
    limits: {cpu: 250m, memory: 256Mi}
{{- end -}}

{{- define "platform-workload.values" -}}
{{- $d := include "platform-workload.defaults" . | fromYaml -}}
{{- $v := mergeOverwrite $d (deepCopy (.Values.workload | default dict)) -}}
{{- range $k := list "tenantId" "appId" "costCenter" -}}
{{- if not (index $.Values $k) -}}
{{- fail (printf "%s is required: admission refuses a workload without it" $k) -}}
{{- end -}}
{{- end -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" ($v.component | default "")) -}}
{{- fail (printf "workload.component must name the component, e.g. bff or sdk (got %q). It derives <component>-workload, which the platform gateway and sibling policies address by name" ($v.component | default "")) -}}
{{- end -}}
{{- if not $v.image.repository -}}
{{- fail "workload.image.repository is required" -}}
{{- end -}}
{{- if not (has $v.migration.strategy (list "presync-hook" "hashed-job")) -}}
{{- fail (printf "workload.migration.strategy must be presync-hook or hashed-job (got %q)" $v.migration.strategy) -}}
{{- end -}}
{{- if and $v.migration.enabled (not $v.migration.command) -}}
{{- fail "workload.migration.command is required when workload.migration.enabled" -}}
{{- end -}}
{{- range $k, $_ := $v.podLabels -}}
{{- if hasPrefix "observability.platform.io/" $k -}}
{{- fail (printf "workload.podLabels may not set %s: it is a platform grant, written from workload.telemetry (ADR-078 add.12)" $k) -}}
{{- end -}}
{{- end -}}
{{- $telemetryEnv := list -}}
{{- if $v.telemetry.otlp -}}
{{- $_ := set $v.podLabels "observability.platform.io/otlp-sender" "true" -}}
{{- $telemetryEnv = concat $telemetryEnv (list
  (dict "name" "OTEL_EXPORTER_OTLP_ENDPOINT" "value" "http://grafana-alloy-otlp.platform-observability.svc:4318")
  (dict "name" "OTEL_EXPORTER_OTLP_PROTOCOL" "value" "http/protobuf")
  (dict "name" "OTEL_TRACES_EXPORTER" "value" "none")) -}}
{{- end -}}
{{- if $v.telemetry.query -}}
{{- $_ := set $v.podLabels "observability.platform.io/query-client" "true" -}}
{{- $telemetryEnv = concat $telemetryEnv (list
  (dict "name" "OBSERVABILITY_QUERY_URL" "value" "http://vmauth-application.platform-observability.svc:8427")
  (dict "name" "OBSERVABILITY_QUERY_TOKEN" "valueFrom" (dict "secretKeyRef" (dict "name" (printf "%s-observability-query" $.Values.appId) "key" "token")))) -}}
{{- end -}}
{{- range $e := $telemetryEnv -}}
{{- range $own := $v.env -}}
{{- if eq $own.name $e.name -}}
{{- fail (printf "workload.env sets %s, which workload.telemetry provides: remove it from env (ADR-078 add.12)" $e.name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- range $k, $_ := $v.podLabels -}}
{{- if hasPrefix "analytics.platform.io/" $k -}}
{{- fail (printf "workload.podLabels may not set %s: it is a platform grant, written from workload.analytics (ADR-123)" $k) -}}
{{- end -}}
{{- end -}}
{{- $cm := printf "%s-analytics" $.Values.appId -}}
{{- $analyticsEnv := list -}}
{{- $tokenSources := list -}}
{{- if $v.analytics.ingestion -}}
{{- $_ := set $v.podLabels "analytics.platform.io/ingestion" "true" -}}
{{- range $k := list "ANALYTICS_DB_HOST" "ANALYTICS_DB_PORT" "ANALYTICS_DB_NAME" "ANALYTICS_DB_USER" "ANALYTICS_DB_SSLMODE" -}}
{{- $analyticsEnv = append $analyticsEnv (dict "name" $k "valueFrom" (dict "configMapKeyRef" (dict "name" $cm "key" $k))) -}}
{{- end -}}
{{- $analyticsEnv = append $analyticsEnv (dict "name" "ANALYTICS_DB_PASSWORD_FILE" "value" "/var/run/kamarkat/analytics/ingest/password") -}}
{{- $_ := set $v "extraVolumes" (append $v.extraVolumes (dict "name" "analytics-ingest" "secret" (dict "secretName" (printf "%s-analytics-ingest" $.Values.appId) "defaultMode" 288))) -}}
{{- $_ := set $v "extraVolumeMounts" (append $v.extraVolumeMounts (dict "name" "analytics-ingest" "mountPath" "/var/run/kamarkat/analytics/ingest" "readOnly" true)) -}}
{{- end -}}
{{- if $v.analytics.calling -}}
{{- $_ := set $v.podLabels "analytics.platform.io/calling" "true" -}}
{{- $analyticsEnv = concat $analyticsEnv (list
  (dict "name" "ANALYTICS_CUBE_URL" "valueFrom" (dict "configMapKeyRef" (dict "name" $cm "key" "ANALYTICS_CUBE_URL")))
  (dict "name" "ANALYTICS_TOKEN_FILE" "value" "/var/run/kamarkat/analytics/tokens/analytics-cube")) -}}
{{- $tokenSources = append $tokenSources (dict "serviceAccountToken" (dict "audience" "analytics-cube" "expirationSeconds" 600 "path" "analytics-cube")) -}}
{{- end -}}
{{- if $v.analytics.builder -}}
{{- $_ := set $v.podLabels "analytics.platform.io/builder" "true" -}}
{{- $analyticsEnv = concat $analyticsEnv (list
  (dict "name" "ANALYTICS_REGISTRY" "valueFrom" (dict "configMapKeyRef" (dict "name" $cm "key" "ANALYTICS_REGISTRY")))
  (dict "name" "ANALYTICS_SIGNING_URL" "valueFrom" (dict "configMapKeyRef" (dict "name" $cm "key" "ANALYTICS_SIGNING_URL")))
  (dict "name" "ANALYTICS_SIGNING_TOKEN_FILE" "value" "/var/run/kamarkat/analytics/tokens/analytics-signing")) -}}
{{- $tokenSources = append $tokenSources (dict "serviceAccountToken" (dict "audience" "analytics-signing" "expirationSeconds" 600 "path" "analytics-signing")) -}}
{{- end -}}
{{- if $tokenSources -}}
{{- $_ := set $v "extraVolumes" (append $v.extraVolumes (dict "name" "analytics-tokens" "projected" (dict "defaultMode" 288 "sources" $tokenSources))) -}}
{{- $_ := set $v "extraVolumeMounts" (append $v.extraVolumeMounts (dict "name" "analytics-tokens" "mountPath" "/var/run/kamarkat/analytics/tokens" "readOnly" true)) -}}
{{- end -}}
{{- range $e := $analyticsEnv -}}
{{- range $own := $v.env -}}
{{- if eq $own.name $e.name -}}
{{- fail (printf "workload.env sets %s, which workload.analytics provides: remove it from env (ADR-123)" $e.name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- $_ := set $v "env" (concat $v.env $telemetryEnv $analyticsEnv) -}}
{{- toJson $v -}}
{{- end -}}
