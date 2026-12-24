package emulator

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/kamarkat/kamarkat/internal/platform/observability"
)

// ObservabilitySupervisor runs capabilities.observability for applications that
// declare telemetry (ADR-078 addendum 12, Agent Sandbox Mode):
//
//   - the store: pinned VictoriaMetrics single-node, on a loopback port only
//     the emulator itself calls;
//   - the application query route: pinned vmauth, admitting the application's
//     bearer token on the read paths only, with the namespace as a mandatory
//     extra_label (§4);
//   - one OTLP/HTTP receiver per declaring workload. The receiver's address is
//     the workload's identity, as the connection address is on a cluster: it
//     overwrites every platform-owned label, drops resource attributes, and
//     accepts metrics only (§3).
type ObservabilitySupervisor struct {
	Namespace string
	TenantID  string
	AppID     string
	Cluster   string

	// QueryURL is the application query route; QueryToken its credential.
	QueryURL   string
	QueryToken string

	dir      string
	storeURL string
	procs      []*obsProc
	mu         sync.Mutex
	senders    map[string]*http.Server
	senderURLs map[string]string
	client     *http.Client
}

type obsProc struct {
	name string
	cmd  *exec.Cmd
	pgid int
	logs *bytes.Buffer
}

// observabilityStoreFlags are the store's flags beyond its address and data
// path. usePrometheusNaming applies the OTLP-to-Prometheus naming the cluster's
// pipeline applies; a zero latency offset makes a just-written sample readable,
// which a test needs and a single process affords.
var observabilityStoreFlags = []string{
	"-opentelemetry.usePrometheusNaming",
	"-search.latencyOffset=0s",
	"-retentionPeriod=15d", // the platform default (ADR-078)
	"-loggerLevel=WARN",
}

// StartObservability starts the store and the query route from the verified
// cache. It downloads nothing.
func StartObservability(ctx context.Context, cfg Config, stateDir string) (*ObservabilitySupervisor, error) {
	bins, err := ResolveCachedObservabilityBinaries()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(stateDir, "observability")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &ObservabilitySupervisor{
		Namespace: cfg.Namespace,
		TenantID:  cfg.TenantID,
		AppID:     cfg.AppID,
		Cluster:   "emu-" + cfg.Name,
		dir:        dir,
		senders:    map[string]*http.Server{},
		senderURLs: map[string]string{},
		client:     &http.Client{Timeout: 30 * time.Second},
	}

	storePort, err := freeLoopbackPort()
	if err != nil {
		return nil, err
	}
	s.storeURL = "http://127.0.0.1:" + strconv.Itoa(storePort)
	storeArgs := append([]string{
		"-storageDataPath=" + filepath.Join(dir, "store"),
		"-httpListenAddr=127.0.0.1:" + strconv.Itoa(storePort),
	}, observabilityStoreFlags...)
	if err := s.start(ctx, "victoria-metrics", bins.VictoriaMetrics, storeArgs, s.storeURL+"/health"); err != nil {
		s.Stop()
		return nil, err
	}

	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		s.Stop()
		return nil, err
	}
	s.QueryToken = hex.EncodeToString(token)
	authConfig := filepath.Join(dir, "vmauth.yaml")
	if err := os.WriteFile(authConfig, []byte(renderApplicationAuthConfig(s.QueryToken, s.storeURL, s.Namespace)), 0o600); err != nil {
		s.Stop()
		return nil, err
	}
	routePort, err := freeLoopbackPort()
	if err != nil {
		s.Stop()
		return nil, err
	}
	s.QueryURL = "http://127.0.0.1:" + strconv.Itoa(routePort)
	if err := s.start(ctx, "vmauth", bins.VMAuth, []string{
		"-auth.config=" + authConfig,
		"-httpListenAddr=127.0.0.1:" + strconv.Itoa(routePort),
		"-loggerLevel=WARN",
	}, s.QueryURL+"/health"); err != nil {
		s.Stop()
		return nil, err
	}
	return s, nil
}

// renderApplicationAuthConfig is the application's VMUser (universal-tenant
// templates/observability.yaml) as a vmauth config: its bearer token, the read
// paths, and the namespace extra_label in url_prefix, which a caller's own
// extra_label can't override because vmauth drops clashing client arguments.
func renderApplicationAuthConfig(token, storeURL, namespace string) string {
	var b strings.Builder
	b.WriteString("users:\n")
	fmt.Fprintf(&b, "  - name: app\n    bearer_token: %q\n    url_map:\n      - src_paths:\n", token)
	for _, p := range observability.ApplicationQueryPaths {
		fmt.Fprintf(&b, "          - %q\n", p)
	}
	fmt.Fprintf(&b, "        url_prefix: %q\n", storeURL+"/?"+observability.NamespaceExtraLabel(namespace))
	return b.String()
}

func (s *ObservabilitySupervisor) start(ctx context.Context, name, bin string, args []string, readyURL string) error {
	logs := &bytes.Buffer{}
	cmd := exec.Command(bin, args...)
	cmd.Stdout = logs
	cmd.Stderr = logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", name, err)
	}
	pgid, _ := syscall.Getpgid(cmd.Process.Pid)
	p := &obsProc{name: name, cmd: cmd, pgid: pgid, logs: logs}
	s.procs = append(s.procs, p)

	deadline := time.Now().Add(30 * time.Second)
	probe := &http.Client{Timeout: time.Second}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if res, err := probe.Get(readyURL); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s not ready at %s within 30s; logs:\n%s", name, readyURL, strings.TrimSpace(logs.String()))
}

// storeProcess returns the metrics store's process group.
func (s *ObservabilitySupervisor) storeProcess() int {
	for _, p := range s.procs {
		if p.name == "victoria-metrics" {
			return p.pgid
		}
	}
	return 0
}

// flushStore writes samples the store still holds in memory to its data directory.
// Creating a store snapshot is the documented operation that does so.
func (s *ObservabilitySupervisor) flushStore(ctx context.Context) error {
	call := func(path string) (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.storeURL+path, nil)
		if err != nil {
			return "", err
		}
		res, err := s.client.Do(req)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		var body struct {
			Status   string `json:"status"`
			Snapshot string `json:"snapshot"`
		}
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			return "", fmt.Errorf("%s: %w", path, err)
		}
		if body.Status != "ok" {
			return "", fmt.Errorf("%s: status %q", path, body.Status)
		}
		return body.Snapshot, nil
	}
	name, err := call("/snapshot/create")
	if err != nil {
		return fmt.Errorf("flushing the metrics store: %w", err)
	}
	if _, err := call("/snapshot/delete?snapshot=" + url.QueryEscape(name)); err != nil {
		return fmt.Errorf("flushing the metrics store: %w", err)
	}
	return nil
}

// RegisterSender starts the OTLP receiver for one declaring workload and
// returns its endpoint. Telemetry sent there is stored as that workload's.
func (s *ObservabilitySupervisor) RegisterSender(pod, workload string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, exists := s.senderURLs[pod]; exists {
		return existing, nil
	}
	if _, exists := s.senders[pod]; exists {
		return "", fmt.Errorf("pod %s already has an OTLP receiver", pod)
	}
	identity := map[string]string{
		observability.LabelCluster:   s.Cluster,
		observability.LabelTenant:    s.TenantID,
		observability.LabelApp:       s.AppID,
		observability.LabelNamespace: s.Namespace,
		observability.LabelPod:       pod,
		observability.LabelWorkload:  workload,
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("binding OTLP receiver for %s: %w", pod, err)
	}
	srv := &http.Server{Handler: s.senderHandler(identity), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	s.senders[pod] = srv
	ep := "http://" + ln.Addr().String()
	s.senderURLs[pod] = ep
	return ep, nil
}

const maxOTLPBody = 16 << 20

func (s *ObservabilitySupervisor) senderHandler(identity map[string]string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/metrics", func(w http.ResponseWriter, r *http.Request) {
		body, err := readOTLPBody(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		isJSON := strings.HasPrefix(r.Header.Get("Content-Type"), "application/json")
		req := &colmetricspb.ExportMetricsServiceRequest{}
		if isJSON {
			err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(body, req)
		} else {
			err = proto.Unmarshal(body, req)
		}
		if err != nil {
			http.Error(w, "invalid OTLP metrics payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		stampIdentity(req, identity)
		out, err := proto.Marshal(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if status, msg := s.store(r.Context(), out, identity); status != http.StatusOK && status != http.StatusNoContent {
			http.Error(w, msg, http.StatusBadGateway)
			return
		}
		resp := &colmetricspb.ExportMetricsServiceResponse{}
		if isJSON {
			b, _ := protojson.Marshal(resp)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(b)
			return
		}
		b, _ := proto.Marshal(resp)
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(b)
	})
	// Traces: no trace store exists, and they are refused explicitly rather than
	// dropped (addendum 1 §3). Logs aren't part of this capability in the emulator.
	mux.HandleFunc("POST /v1/traces", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "traces are not accepted (ADR-078 addendum 1 §3)", http.StatusNotImplemented)
	})
	mux.HandleFunc("POST /v1/logs", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "logs are not emulated by capabilities.observability", http.StatusNotImplemented)
	})
	return mux
}

func readOTLPBody(r *http.Request) ([]byte, error) {
	var rd io.Reader = http.MaxBytesReader(nil, r.Body, maxOTLPBody)
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		gz, err := gzip.NewReader(rd)
		if err != nil {
			return nil, fmt.Errorf("invalid gzip body: %w", err)
		}
		defer gz.Close()
		rd = io.LimitReader(gz, maxOTLPBody)
	}
	return io.ReadAll(rd)
}

// stampIdentity applies §3: the resource's attributes are replaced by the
// platform identity alone, and no data point may carry a platform-owned label.
func stampIdentity(req *colmetricspb.ExportMetricsServiceRequest, identity map[string]string) {
	owned := map[string]bool{}
	for _, l := range observability.PlatformOwnedLabels {
		owned[l] = true
	}
	var resAttrs []*commonpb.KeyValue
	for _, l := range observability.PlatformOwnedLabels {
		resAttrs = append(resAttrs, &commonpb.KeyValue{Key: l, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: identity[l]}}})
	}
	strip := func(kvs []*commonpb.KeyValue) []*commonpb.KeyValue {
		kept := kvs[:0]
		for _, kv := range kvs {
			if !owned[kv.GetKey()] {
				kept = append(kept, kv)
			}
		}
		return kept
	}
	for _, rm := range req.GetResourceMetrics() {
		rm.Resource = &resourcepb.Resource{Attributes: resAttrs}
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				switch d := m.GetData().(type) {
				case *metricspb.Metric_Gauge:
					for _, p := range d.Gauge.GetDataPoints() {
						p.Attributes = strip(p.Attributes)
					}
				case *metricspb.Metric_Sum:
					for _, p := range d.Sum.GetDataPoints() {
						p.Attributes = strip(p.Attributes)
					}
				case *metricspb.Metric_Histogram:
					for _, p := range d.Histogram.GetDataPoints() {
						p.Attributes = strip(p.Attributes)
					}
				case *metricspb.Metric_ExponentialHistogram:
					for _, p := range d.ExponentialHistogram.GetDataPoints() {
						p.Attributes = strip(p.Attributes)
					}
				case *metricspb.Metric_Summary:
					for _, p := range d.Summary.GetDataPoints() {
						p.Attributes = strip(p.Attributes)
					}
				}
			}
		}
	}
}

// store writes the stamped payload. The identity is also sent as extra_label,
// so the store applies it whatever it does with resource attributes.
func (s *ObservabilitySupervisor) store(ctx context.Context, payload []byte, identity map[string]string) (int, string) {
	q := url.Values{}
	for _, l := range observability.PlatformOwnedLabels {
		q.Add("extra_label", l+"="+identity[l])
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.storeURL+"/opentelemetry/v1/metrics?"+q.Encode(), bytes.NewReader(payload))
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	res, err := s.client.Do(req)
	if err != nil {
		return http.StatusBadGateway, "the store did not answer: " + err.Error()
	}
	defer res.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	return res.StatusCode, strings.TrimSpace(string(msg))
}

// InspectHandler serves the emulator's own unscoped, read-only view of the
// store under /__emu/observability/, for test assertions (e.g. the stored label
// names). Applications never receive this address.
func (s *ObservabilitySupervisor) InspectHandler() http.Handler {
	mux := http.NewServeMux()
	for _, p := range []string{"series", "query", "labels"} {
		path := p
		mux.HandleFunc("GET /__emu/observability/"+path, func(w http.ResponseWriter, r *http.Request) {
			res, err := s.client.Get(s.storeURL + "/api/v1/" + path + "?" + r.URL.RawQuery)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer res.Body.Close()
			w.Header().Set("Content-Type", res.Header.Get("Content-Type"))
			w.WriteHeader(res.StatusCode)
			_, _ = io.Copy(w, res.Body)
		})
	}
	mux.HandleFunc("GET /__emu/observability/status", func(w http.ResponseWriter, _ *http.Request) {
		s.mu.Lock()
		senders := make([]string, 0, len(s.senders))
		for pod := range s.senders {
			senders = append(senders, pod)
		}
		s.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{
			"version":   observability.PinnedVictoriaMetricsVersion,
			"namespace": s.Namespace,
			"queryUrl":  s.QueryURL,
			"senders":   senders,
		})
	})
	return mux
}

// Reset deletes every stored series and keeps the processes, receivers and token.
func (s *ObservabilitySupervisor) Reset(ctx context.Context) error {
	q := url.Values{"match[]": {`{__name__=~".+"}`}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.storeURL+"/api/v1/admin/tsdb/delete_series?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	res, err := s.client.Do(req)
	if err != nil {
		return fmt.Errorf("clearing the observability store: %w", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusNoContent && res.StatusCode != http.StatusOK {
		return fmt.Errorf("clearing the observability store: HTTP %d", res.StatusCode)
	}
	return nil
}

// Stop shuts the receivers, then vmauth and the store, and removes their data.
func (s *ObservabilitySupervisor) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	for _, srv := range s.senders {
		_ = srv.Close()
	}
	s.senders = map[string]*http.Server{}
	s.mu.Unlock()
	for i := len(s.procs) - 1; i >= 0; i-- {
		p := s.procs[i]
		if p.cmd.Process == nil {
			continue
		}
		_ = syscall.Kill(p.cmd.Process.Pid, syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = p.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			if p.pgid > 0 {
				_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
			}
			<-done
		}
	}
	s.procs = nil
}

func freeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
