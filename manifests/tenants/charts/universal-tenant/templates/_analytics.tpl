{{/*
ADR-123: an application's analytics declaration.

assertAnalytics refuses, at render, what the platform would refuse later:
  - declaring analytics on a box that doesn't select capabilities.analytics;
  - declaring it on a cluster whose SpokePool doesn't set spec.analytics.enabled;
  - an incomplete declaration, or one naming a workload this application
    doesn't run.
analytics-controller validates the same declaration again, authoritatively,
with the platform's own code.
*/}}
{{- define "universal-tenant.analyticsDeclared" -}}
{{- if ((.Values.capabilities).analytics).enabled }}true{{ end -}}
{{- end -}}

{{- define "universal-tenant.assertAnalytics" -}}
{{- if eq (include "universal-tenant.analyticsDeclared" .) "true" -}}
{{- if not .Values.analyticsEnabled -}}
{{- fail "capabilities.analytics is declared, but this box does not select it: turn on capabilities.analytics.enabled for the box, or remove the declaration (ADR-123 §1)" -}}
{{- end -}}
{{- $cluster := required "clusterName must be supplied" .Values.clusterName -}}
{{- if ne .Values.clusterAnalytics "enabled" -}}
{{- fail (printf "capabilities.analytics is declared, but cluster %s does not run analytics: set spec.analytics.enabled on its SpokePool, or place this application elsewhere (ADR-123 §1)" $cluster) -}}
{{- end -}}
{{- $d := .Values.analytics | default dict -}}
{{- range $k := list "ingestionWorkload" "callingWorkloads" "retentionDays" "idempotencyHorizonDays" "builders" "sourceRepositories" "limits" -}}
{{- if not (hasKey $d $k) -}}
{{- fail (printf "analytics.%s is required when capabilities.analytics is declared (ADR-123 §1)" $k) -}}
{{- end -}}
{{- end -}}
{{- $known := .Values.workloads | default list -}}
{{- $named := list $d.ingestionWorkload -}}
{{- $named = concat $named ($d.callingWorkloads | default list) -}}
{{- range ($d.builders | default list) }}{{ $named = append $named .workload }}{{ end -}}
{{- range $w := $named -}}
{{- if not (has $w $known) -}}
{{- fail (printf "analytics names workload %q, which is not in `workloads`" $w) -}}
{{- end -}}
{{- end -}}
{{- if not (and (ge (int $d.retentionDays) 1) (le (int $d.retentionDays) 800)) -}}
{{- fail (printf "analytics.retentionDays must be between 1 and 800 (got %v)" $d.retentionDays) -}}
{{- end -}}
{{- if or (lt (int $d.idempotencyHorizonDays) (int $d.retentionDays)) (gt (int $d.idempotencyHorizonDays) 800) -}}
{{- fail (printf "analytics.idempotencyHorizonDays must be at least retentionDays and at most 800 (got %v)" $d.idempotencyHorizonDays) -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The analytics names (ADR-123 §2), derived exactly as
internal/platform/analytics/names.go derives them; analytics-controller
refuses a TenantAnalytics whose names differ. On a cluster both ids are DNS
labels (they form the namespace), so a label is the id itself; a name too long
for PostgreSQL's 63 bytes is cut and gets 12 hex digits of
SHA-256(tenantId NUL appId).
*/}}
{{- define "universal-tenant.analyticsBounded" -}}
{{- $full := .full -}}
{{- if le (add (len $full) (len .suffix)) 63 -}}
{{- $full -}}
{{- else -}}
{{- $keep := int (sub (sub (sub 63 (len .suffix)) (len .sep)) 12) -}}
{{- $cut := regexReplaceAll (printf "%s+$" (regexQuoteMeta .sep)) (trunc $keep $full) "" -}}
{{- printf "%s%s%s" $cut .sep (trunc 12 (sha256sum (printf "%s\x00%s" .tenant .app))) -}}
{{- end -}}
{{- end -}}

{{- define "universal-tenant.analyticsNames" -}}
{{- $t := include "universal-tenant.tenantId" . -}}
{{- $a := include "universal-tenant.appId" . -}}
{{- range $id := list $t $a -}}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?$" $id) -}}
{{- fail (printf "analytics: id %q is not a DNS label" $id) -}}
{{- end -}}
{{- end -}}
{{- $role := include "universal-tenant.analyticsBounded" (dict "full" (printf "tenant_%s_%s" (replace "-" "_" $t) (replace "-" "_" $a)) "suffix" "_raw_owner" "sep" "_" "tenant" $t "app" $a) -}}
{{- $db := include "universal-tenant.analyticsBounded" (dict "full" (printf "%s-%s" $t $a) "suffix" "-analytics" "sep" "-" "tenant" $t "app" $a) -}}
{{- dict "database" (printf "%s-analytics" $db) "owner" (printf "%s_raw_owner" $role) "ingest" (printf "%s_ingest" $role) "dbt" (printf "%s_dbt" $role) "cube" (printf "%s_cube" $role) | toJson -}}
{{- end -}}
