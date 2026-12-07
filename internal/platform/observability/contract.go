// Package observability holds the application-telemetry contract of ADR-078
// addendum 12 that both the cluster manifests and `kakt emu` implement:
// the identity a receiver stamps on an application's metrics, the paths its
// query route admits, the namespace label that bounds it, and the variables a
// declaring workload receives.
//
// The manifests are the production implementation:
//   - identity and ingestion: manifests/spoke/spoke-catalog/infra/grafana-alloy.yaml
//   - the query route: manifests/tenants/charts/universal-tenant/templates/observability.yaml (VMUser)
//   - workload variables: manifests/tenants/charts/platform-workload/templates/_values.tpl (workload.telemetry)
//
// A change to any of these values changes both, together.
package observability

import "fmt"

// PinnedVictoriaMetricsVersion is the store and vmauth release production pins
// (addendum 12 §4 "Version note").
const PinnedVictoriaMetricsVersion = "v1.152.0"

// Identity labels a receiver derives from the sending workload and stamps on
// every series, overwriting whatever the application sent (addendum 12 §3).
const (
	LabelCluster   = "cluster"
	LabelTenant    = "tenant"
	LabelApp       = "app"
	LabelNamespace = "namespace"
	LabelPod       = "pod"
	LabelWorkload  = "workload"
)

// PlatformOwnedLabels are the labels an application can never set.
var PlatformOwnedLabels = []string{LabelCluster, LabelTenant, LabelApp, LabelNamespace, LabelPod, LabelWorkload}

// ApplicationQueryPaths are the only paths the application query route serves
// (addendum 12 §4), as vmauth src_paths.
var ApplicationQueryPaths = []string{
	"/api/v1/query",
	"/api/v1/query_range",
	"/api/v1/series",
	"/api/v1/labels",
	"/api/v1/label/.+/values",
}

// NamespaceExtraLabel is the mandatory query argument that limits an
// application's queries to its namespace. vmauth sends it on every request,
// and a caller's own extra_label never replaces it.
func NamespaceExtraLabel(namespace string) string {
	return fmt.Sprintf("extra_label=%s=%s", LabelNamespace, namespace)
}

// Variables a workload declaring `telemetry.otlp` or `telemetry.query`
// receives; an application may not set them itself.
const (
	EnvOTLPEndpoint     = "OTEL_EXPORTER_OTLP_ENDPOINT"
	EnvOTLPProtocol     = "OTEL_EXPORTER_OTLP_PROTOCOL"
	EnvTracesExporter   = "OTEL_TRACES_EXPORTER"
	EnvQueryURL         = "OBSERVABILITY_QUERY_URL"
	EnvQueryToken       = "OBSERVABILITY_QUERY_TOKEN"
	OTLPProtocolValue   = "http/protobuf"
	TracesExporterValue = "none"
)

// ReservedWorkloadEnv lists the variables the platform provides to a
// declaring workload.
var ReservedWorkloadEnv = []string{EnvOTLPEndpoint, EnvOTLPProtocol, EnvTracesExporter, EnvQueryURL, EnvQueryToken}
