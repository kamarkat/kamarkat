package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/proto"

	"github.com/kamarkat/kamarkat/internal/platform/observability"
)

func strAttr(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// gaugeRequest is one gauge data point that also tries to forge platform labels,
// on the resource and on the data point.
func gaugeRequest(name string, pointAttrs ...*commonpb.KeyValue) *colmetricspb.ExportMetricsServiceRequest {
	return &colmetricspb.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{
		Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
			strAttr("service.name", "forged-service"),
			strAttr("namespace", "platform-observability"),
		}},
		ScopeMetrics: []*metricspb.ScopeMetrics{{Metrics: []*metricspb.Metric{{
			Name: name,
			Data: &metricspb.Metric_Gauge{Gauge: &metricspb.Gauge{DataPoints: []*metricspb.NumberDataPoint{{
				TimeUnixNano: uint64(time.Now().UnixNano()),
				Value:        &metricspb.NumberDataPoint_AsDouble{AsDouble: 1},
				Attributes:   pointAttrs,
			}}}},
		}}}},
	}}}
}

func TestStampIdentityOverwritesPlatformLabelsAndDropsResourceAttributes(t *testing.T) {
	identity := map[string]string{"cluster": "c", "tenant": "t", "app": "a", "namespace": "ns", "pod": "app-sdk", "workload": "sdk"}
	req := gaugeRequest("m", strAttr("waypoint.tenant.id", "w1"), strAttr("pod", "forged-pod"), strAttr("namespace", "forged-ns"))
	stampIdentity(req, identity)

	rm := req.ResourceMetrics[0]
	got := map[string]string{}
	for _, kv := range rm.Resource.Attributes {
		got[kv.Key] = kv.Value.GetStringValue()
	}
	if len(got) != len(observability.PlatformOwnedLabels) || got["namespace"] != "ns" || got["pod"] != "app-sdk" || got["service.name"] != "" {
		t.Fatalf("resource attributes = %v, want exactly the platform identity", got)
	}
	point := rm.ScopeMetrics[0].Metrics[0].GetGauge().DataPoints[0]
	if len(point.Attributes) != 1 || point.Attributes[0].Key != "waypoint.tenant.id" {
		t.Fatalf("data point attributes = %v, want only the application's own", point.Attributes)
	}
}

func TestApplicationAuthConfigMirrorsTheVMUser(t *testing.T) {
	cfg := renderApplicationAuthConfig("tok", "http://127.0.0.1:9", "default")
	for _, want := range append([]string{`bearer_token: "tok"`, `url_prefix: "http://127.0.0.1:9/?extra_label=namespace=default"`}, observability.ApplicationQueryPaths...) {
		if !strings.Contains(cfg, want) {
			t.Fatalf("vmauth config lacks %q:\n%s", want, cfg)
		}
	}
	if strings.Contains(cfg, "merge_query_args") {
		t.Fatalf("a caller must never be able to merge its own extra_label:\n%s", cfg)
	}
}

func TestTelemetryValidation(t *testing.T) {
	base := func() Config {
		c := DefaultConfig()
		c.Mode = ModeSource
		c.Apps = []AppSpec{{
			Name:      "sdk",
			Artifact:  AppArtifactSpec{Release: "r", Source: &AppSourceSpec{Command: []string{"true"}}},
			Telemetry: &AppTelemetrySpec{OTLP: true, Query: true},
		}}
		return c
	}
	if err := ValidateConfig(base()); err != nil {
		t.Fatalf("a declaring app must validate: %v", err)
	}
	c := base()
	c.Capabilities.Observability = false
	if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), "capabilities.observability") {
		t.Fatalf("telemetry without the capability must be refused, got %v", err)
	}
	c = base()
	c.Apps[0].Env = map[string]string{observability.EnvOTLPEndpoint: "http://elsewhere"}
	if err := ValidateConfig(c); err == nil || !strings.Contains(err.Error(), observability.EnvOTLPEndpoint) {
		t.Fatalf("a hand-set telemetry variable must be refused, got %v", err)
	}
}

func TestApplyTelemetryRequiresTheCapability(t *testing.T) {
	target := ImageTarget{Env: map[string]string{}}
	app := AppSpec{Name: "sdk", Telemetry: &AppTelemetrySpec{OTLP: true}}
	if err := applyTelemetry(app, "app-sdk", &target, nil); err == nil {
		t.Fatal("a declaring app without a running capability must fail, not start without telemetry")
	}
	if err := applyTelemetry(AppSpec{Name: "bff"}, "app-bff", &target, nil); err != nil || len(target.Env) != 0 {
		t.Fatalf("an app that declares nothing gets nothing, got %v %v", err, target.Env)
	}
}

// TestObservabilityLive runs the pinned store and vmauth from the verified
// cache: identity is overwritten, and the route returns only the namespace,
// on the read paths, for the right token. Skips when the cache is empty
// (`kakt emu fetch observability`).
func TestObservabilityLive(t *testing.T) {
	if _, err := ResolveCachedObservabilityBinaries(); err != nil {
		t.Skipf("observability artifacts not cached: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cfg := DefaultConfig()
	cfg.Name = "obs-test"
	cfg.Namespace = "tenant-t-probe"
	cfg.TenantID, cfg.AppID = "t", "probe"
	sup, err := StartObservability(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer sup.Stop()

	endpoint, err := sup.RegisterSender("app-api", "api")
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := proto.Marshal(gaugeRequest("probe_forge", strAttr("waypoint.tenant.id", "w1"), strAttr("namespace", "forged-ns")))
	res, err := http.Post(endpoint+"/v1/metrics", "application/x-protobuf", bytes.NewReader(payload))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("send: %v %v", err, res)
	}
	if res, _ := http.Post(endpoint+"/v1/traces", "application/x-protobuf", nil); res == nil || res.StatusCode != http.StatusNotImplemented {
		t.Fatalf("traces must be refused explicitly, got %v", res)
	}

	query := func(path, token string, args url.Values) (int, map[string]any) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, sup.QueryURL+path+"?"+args.Encode(), nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer r.Body.Close()
		body, _ := io.ReadAll(r.Body)
		var out map[string]any
		_ = json.Unmarshal(body, &out)
		return r.StatusCode, out
	}

	var series []any
	for i := 0; i < 150 && len(series) == 0; i++ {
		_, out := query("/api/v1/series", sup.QueryToken, url.Values{"match[]": {`{__name__=~"probe_forge.*"}`}})
		series, _ = out["data"].([]any)
		time.Sleep(200 * time.Millisecond)
	}
	if len(series) != 1 {
		t.Fatalf("want one stored series, got %v", series)
	}
	labels := series[0].(map[string]any)
	if labels["namespace"] != "tenant-t-probe" || labels["pod"] != "app-api" || labels["workload"] != "api" {
		t.Fatalf("identity not overwritten: %v", labels)
	}
	t.Logf("stored labels: %v", labels)

	// A caller's own extra_label can't widen the namespace.
	code, out := query("/api/v1/series", sup.QueryToken, url.Values{"match[]": {`{__name__=~".+"}`}, "extra_label": {"namespace=platform-observability"}})
	if code != http.StatusOK {
		t.Fatalf("scoped series: %d %v", code, out)
	}
	for _, s := range out["data"].([]any) {
		if s.(map[string]any)["namespace"] != "tenant-t-probe" {
			t.Fatalf("a series outside the namespace came back: %v", s)
		}
	}
	for _, c := range []struct {
		path, token string
		want        int
	}{
		{"/api/v1/series", "", http.StatusUnauthorized},
		{"/api/v1/series", "wrong", http.StatusUnauthorized},
		{"/api/v1/export", sup.QueryToken, http.StatusBadRequest},
		{"/api/v1/admin/tsdb/delete_series", sup.QueryToken, http.StatusBadRequest},
		{"/api/v1/write", sup.QueryToken, http.StatusBadRequest},
	} {
		if code, _ := query(c.path, c.token, url.Values{"match[]": {`{__name__=~".+"}`}}); code < 400 {
			t.Errorf("%s with token %q answered %d, want a refusal", c.path, c.token, code)
		}
	}

	if err := sup.Reset(ctx); err != nil {
		t.Fatal(err)
	}
}
