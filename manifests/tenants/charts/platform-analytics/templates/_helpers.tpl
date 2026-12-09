{{/* The platform's replica ladder (ADR-112 §3): 1 in development, 2 in staging, 3 in production. */}}
{{- define "platform-analytics.ladder" -}}
{{- $env := required "global.environmentSlug is required: it sets the replica ladder" .Values.global.environmentSlug -}}
{{- if eq $env "dev" }}1{{ else if eq $env "stg" }}2{{ else }}3{{ end -}}
{{- end -}}

{{/* The cluster's block storage class, by provider. */}}
{{- define "platform-analytics.storageClass" -}}
{{- $p := required "global.provider is required: it selects the storage class" .Values.global.provider -}}
{{- if eq $p "hetzner" }}hcloud-volumes{{ else if has $p (list "docker" "hybrid") }}local-path{{ else }}{{ fail (printf "platform-analytics: no storage class for provider %q" $p) }}{{ end -}}
{{- end -}}

{{- define "platform-analytics.spoke" -}}
{{- required "spokeName is required: it names this cluster's OpenBao mount and keys" .Values.spokeName -}}
{{- end -}}

{{- define "platform-analytics.objectStore" -}}
{{- if eq .Values.global.region "local" }}http://seaweedfs-s3.platform-local-infra.svc.cluster.local:8333{{ else }}https://{{ required "global.region is required" .Values.global.region }}.your-objectstorage.com{{ end -}}
{{- end -}}

{{/* Fixed names other objects and analytics-controller rely on. */}}
{{- define "platform-analytics.controllerHost" -}}analytics-controller.platform-analytics.svc.cluster.local:8080{{- end -}}
