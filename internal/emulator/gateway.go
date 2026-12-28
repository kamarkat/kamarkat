package emulator

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/cel-go/cel"
	collogspb "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
)

// CompiledRoute binds a declared gateway path prefix to a consumer app endpoint.
type CompiledRoute struct {
	Path           string
	TargetURL      string
	StripPrefix    string
	Auth           string // inject | verify | none
	SkipAuthPaths  []string
	AllowAuthPaths []string
	Audience       string
	AppHosts       bool // admits the application's own app hosts cross-origin (ADR-108 amendment 2026-12-25)
	proxy          *httputil.ReverseProxy
}

// GatewayServer implements AgentGateway routing & CEL enforcement, agent-vault
// credential proxy contracts, S3/workspace-sync object store, and optional
// Credits (Formance) / Billing (Lago) / OTLP capability engines.
type GatewayServer struct {
	OIDC            *OIDCServer
	Events          *EventLog
	CACert          []byte
	Caps            CapabilitiesConfig
	TenantID        string
	IDTokenAudience string
	Routes          []CompiledRoute
	PreviewAppAPI   http.Handler
	S3              *MemoryS3
	Credits         *CreditsEngine
	Billing         *BillingEngine
	OTLP            *OTLPReceiver
	Vault           *AgentVaultStore
	InstanceID      string
	InstanceName    string
	// AppOrigins are the origins of the application's preview and published records: the app hosts an appHosts
	// route admits. Read on each request, so a new record is admitted as soon as it serves.
	AppOrigins func(ctx context.Context) ([]string, error)
	celForce   cel.Program
	routesMu   sync.RWMutex
}

func NewGatewayServer(oidc *OIDCServer, events *EventLog, caCert []byte, caps CapabilitiesConfig, tenantID, idTokenAudience string) (*GatewayServer, error) {
	env, err := cel.NewEnv(cel.Variable("force", cel.BoolType))
	if err != nil {
		return nil, err
	}
	ast, issues := env.Compile("!force")
	if issues != nil && issues.Err() != nil {
		return nil, issues.Err()
	}
	prg, err := env.Program(ast)
	if err != nil {
		return nil, err
	}
	pubDER, _ := x509.MarshalPKIXPublicKey(&oidc.PrivateKey.PublicKey)
	pubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER})
	if strings.TrimSpace(idTokenAudience) == "" {
		idTokenAudience = "kakt-gateway"
	}

	return &GatewayServer{
		OIDC:            oidc,
		Events:          events,
		CACert:          caCert,
		Caps:            caps,
		TenantID:        tenantID,
		IDTokenAudience: idTokenAudience,
		S3:              NewMemoryS3(),
		Credits:         NewCreditsEngine(events),
		Billing:         NewBillingEngine(events, pubPEM),
		OTLP:            NewOTLPReceiver(),
		Vault:           NewAgentVaultStore(),
		celForce:        prg,
	}, nil
}

// SetRoutes validates and installs declared consumer gateway routes ordered by
// longest path prefix first.
func (g *GatewayServer) SetRoutes(routes []CompiledRoute) error {
	compiled := make([]CompiledRoute, 0, len(routes))
	for _, r := range routes {
		target, err := url.Parse(r.TargetURL)
		if err != nil || target.Scheme == "" || target.Host == "" {
			return fmt.Errorf("invalid target URL %q for route %q", r.TargetURL, r.Path)
		}
		if r.Auth == "" {
			if strings.HasPrefix(r.Path, "/v1/webhooks/") {
				r.Auth = "none"
			} else {
				r.Auth = "inject"
			}
		}
		if r.Audience == "" {
			r.Audience = g.IDTokenAudience
		}
		r.proxy = httputil.NewSingleHostReverseProxy(target)
		compiled = append(compiled, r)
	}
	sort.SliceStable(compiled, func(i, j int) bool {
		return len(compiled[i].Path) > len(compiled[j].Path)
	})
	g.routesMu.Lock()
	g.Routes = compiled
	g.routesMu.Unlock()
	return nil
}

func (g *GatewayServer) matchRoute(reqPath string) (CompiledRoute, bool) {
	g.routesMu.RLock()
	defer g.routesMu.RUnlock()
	for _, r := range g.Routes {
		if r.Path == "/" || strings.HasPrefix(reqPath, r.Path) {
			return r, true
		}
		if trim := strings.TrimSuffix(r.Path, "/"); trim != "" && reqPath == trim {
			return r, true
		}
	}
	return CompiledRoute{}, false
}

func shouldSkipAuth(reqPath string, skip, allow []string) bool {
	for _, a := range allow {
		if a != "" && strings.HasPrefix(reqPath, a) {
			return false
		}
	}
	for _, s := range skip {
		if s != "" && strings.HasPrefix(reqPath, s) {
			return true
		}
	}
	return false
}

// GatewayHandler serves AgentGateway routes:
//   - /internal/*                  : always 403 Forbidden
//   - /_platform/preview-access/*  : forwards to PreviewAccess AppAPI with RS256 session token
//   - declared routes[]            : forwards matched consumer routes (with configured auth/prefix rules);
//     unmatched /api/* and /v1/webhooks/* fail closed (404)
func (g *GatewayServer) GatewayHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__emu/instance", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"instanceId": g.InstanceID,
			"name":       g.InstanceName,
		})
	})
	mux.HandleFunc("/internal/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal routes are unreachable through public tenant gateway", http.StatusForbidden)
	})
	mux.HandleFunc("/_platform/preview-access/", func(w http.ResponseWriter, r *http.Request) {
		if g.PreviewAppAPI == nil {
			http.Error(w, "preview-access unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") == "" {
			if tok, err := g.OIDC.MintToken(TokenRequest{
				Subject:  "emu-user-1",
				Azp:      g.IDTokenAudience,
				Audience: []string{g.IDTokenAudience},
				TenantID: g.TenantID,
				Email:    "emu@local.dev",
				Roles:    []string{"platform_admin"},
			}); err == nil {
				r.Header.Set("Authorization", "Bearer "+tok)
			}
		}
		g.PreviewAppAPI.ServeHTTP(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if route, ok := g.matchRoute(r.URL.Path); ok {
			g.serveDeclaredRoute(w, r, route)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/webhooks/") || strings.HasPrefix(r.URL.Path, "/api/") {
			http.Error(w, fmt.Sprintf("no declared gateway route matches %q", r.URL.Path), http.StatusNotFound)
			return
		}
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || raw == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		claims, err := g.OIDC.Verify(raw)
		if err != nil {
			http.Error(w, "invalid token: "+err.Error(), http.StatusUnauthorized)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"authenticated": true,
			"sub":           claims["sub"],
			"azp":           claims["azp"],
			"tenant_id":     claims["tenant_id"],
		})
	})
	return mux
}

func (g *GatewayServer) serveDeclaredRoute(w http.ResponseWriter, r *http.Request, route CompiledRoute) {
	fromAppHost := false
	if route.AppHosts {
		var handled bool
		fromAppHost, handled = g.admitAppHost(w, r)
		if handled {
			return
		}
		// The platform alone says which origins are admitted: the application's own CORS never reaches the browser.
		admitted := ""
		if fromAppHost {
			admitted = r.Header.Get("Origin")
		}
		w = &appHostCORS{ResponseWriter: w, origin: admitted}
	}
	switch route.Auth {
	case "none":
		// Preserve raw body, signatures, and caller headers without token injection.
	case "verify":
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || raw == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		if _, err := g.OIDC.Verify(raw); err != nil {
			http.Error(w, "invalid token: "+err.Error(), http.StatusUnauthorized)
			return
		}
	default: // "inject"
		// An app host's request carries only the credential the app holds itself: the platform never presents the
		// person it admitted to the app's host as the caller.
		if !fromAppHost && r.Header.Get("Authorization") == "" && !shouldSkipAuth(r.URL.Path, route.SkipAuthPaths, route.AllowAuthPaths) {
			if tok, err := g.OIDC.MintToken(TokenRequest{
				Subject:  "emu-user-1",
				Azp:      route.Audience,
				Audience: []string{route.Audience},
				TenantID: g.TenantID,
				Email:    "emu@local.dev",
				Roles:    []string{"platform_admin"},
			}); err == nil {
				r.Header.Set("Authorization", "Bearer "+tok)
			}
		}
	}
	req := r
	if route.StripPrefix != "" && strings.HasPrefix(r.URL.Path, route.StripPrefix) {
		cloned := r.Clone(r.Context())
		trimmed := strings.TrimPrefix(cloned.URL.Path, route.StripPrefix)
		if !strings.HasPrefix(trimmed, "/") {
			trimmed = "/" + trimmed
		}
		cloned.URL.Path = trimmed
		cloned.URL.RawPath = ""
		req = cloned
	}
	route.proxy.ServeHTTP(w, req)
}

// S3Handler serves basic S3 bucket/object PUT, GET, HEAD, LIST, DELETE.
func (g *GatewayServer) S3Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.URL.Path, "/")
		switch r.Method {
		case http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			g.S3.Put(key, data)
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			if key == "" {
				writeJSONResp(w, http.StatusOK, map[string]any{"objects": g.S3.Keys()})
				return
			}
			data, ok := g.S3.Get(key)
			if !ok {
				http.Error(w, "NoSuchKey", http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
		case http.MethodDelete:
			g.S3.Delete(key)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "not implemented", http.StatusNotImplemented)
		}
	})
}

// WorkspaceSyncHandler implements Kamarkat ADR-052 workspace-sync HTTP endpoints.
func (g *GatewayServer) WorkspaceSyncHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("POST /checkpoint", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Key string `json:"key"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Key == "" {
			req.Key = "checkpoints/latest"
		}
		g.S3.Put(req.Key, []byte(time.Now().UTC().Format(time.RFC3339)))
		writeJSONResp(w, http.StatusOK, map[string]any{"checkpointed": true, "checkpointId": req.Key, "key": req.Key})
	})
	mux.HandleFunc("POST /flush", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"flushed": true})
	})
	mux.HandleFunc("POST /restore", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"restored": true, "outcome": "restored"})
	})
	mux.HandleFunc("POST /refresh", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"refreshed": true, "outcome": "refreshed"})
	})
	return mux
}

// AgentVaultHandler implements Kamarkat's agent-vault sidecar API contract.
func (g *GatewayServer) AgentVaultHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/mitm/ca.pem", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(g.CACert)
	})
	mux.HandleFunc("POST /v1/auth/register", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"token": g.Vault.IssueToken()})
	})
	mux.HandleFunc("POST /v1/auth/login", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"token": g.Vault.IssueToken()})
	})
	mux.HandleFunc("POST /v1/vaults", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusCreated, map[string]any{"id": "emu-vault-1"})
	})
	mux.HandleFunc("POST /v1/credentials", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		g.Vault.SetCred(fmt.Sprint(body["name"]), body)
		writeJSONResp(w, http.StatusCreated, map[string]any{"stored": true})
	})
	mux.HandleFunc("POST /v1/agents", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusCreated, map[string]any{"id": "emu-agent-1"})
	})
	return mux
}

// CreditsHandler serves Formance-compatible Credits Authority behind CEL overdraft guard.
func (g *GatewayServer) CreditsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.Caps.Credits {
			http.Error(w, "credits capability not enabled in kamarkat-emu.yaml", http.StatusNotImplemented)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transactions") {
			if r.URL.Query().Get("force") == "true" {
				out, _, _ := g.celForce.Eval(map[string]any{"force": true})
				if out != nil && out.Value() == false {
					http.Error(w, "AgentGateway CEL policy forbids force=true overdraft", http.StatusForbidden)
					return
				}
			}
			var req CreditTxRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			idemKey := r.Header.Get("Idempotency-Key")
			res, status, err := g.Credits.PostTx(idemKey, req)
			if err != nil {
				writeJSONResp(w, status, map[string]string{"errorCode": "INSUFFICIENT_FUND", "errorMessage": err.Error()})
				return
			}
			writeJSONResp(w, http.StatusOK, res)
			return
		}
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/accounts/") {
			parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
			acct, _ := url.PathUnescape(parts[len(parts)-1])
			writeJSONResp(w, http.StatusOK, map[string]any{"data": map[string]any{"address": acct, "volumes": g.Credits.Balance(acct)}})
			return
		}
		http.Error(w, "not implemented", http.StatusNotImplemented)
	})
}

// BillingHandler serves Lago-compatible Billing capability APIs.
func (g *GatewayServer) BillingHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !g.Caps.Billing {
			http.Error(w, "billing capability not enabled in kamarkat-emu.yaml", http.StatusNotImplemented)
			return
		}
		p := strings.TrimPrefix(r.URL.Path, "/api/v1")
		switch {
		case r.Method == http.MethodGet && p == "/webhooks/json_public_key":
			writeJSONResp(w, http.StatusOK, map[string]any{"webhook": map[string]string{"public_key": g.Billing.PublicKeyB64}})
		case r.Method == http.MethodGet && p == "/webhook_endpoints":
			writeJSONResp(w, http.StatusOK, map[string]any{"webhook_endpoints": g.Billing.ListWebhooks()})
		case r.Method == http.MethodPost && p == "/webhook_endpoints":
			var body struct {
				WebhookEndpoint struct {
					WebhookURL    string `json:"webhook_url"`
					SignatureAlgo string `json:"signature_algo"`
				} `json:"webhook_endpoint"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			ep := g.Billing.AddWebhook(body.WebhookEndpoint.WebhookURL, body.WebhookEndpoint.SignatureAlgo)
			writeJSONResp(w, http.StatusOK, map[string]any{"webhook_endpoint": ep})
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/webhook_endpoints/"):
			id := strings.TrimPrefix(p, "/webhook_endpoints/")
			g.Billing.DeleteWebhook(id)
			writeJSONResp(w, http.StatusOK, map[string]any{})
		case r.Method == http.MethodPost && p == "/customers":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.Billing.PutCustomer(body)
			writeJSONResp(w, http.StatusOK, body)
		case r.Method == http.MethodGet && p == "/customers":
			writeJSONResp(w, http.StatusOK, map[string]any{"customers": g.Billing.Customers()})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/plans/"):
			code := strings.TrimPrefix(p, "/plans/")
			if pl, ok := g.Billing.GetPlan(code); ok {
				writeJSONResp(w, http.StatusOK, map[string]any{"plan": pl})
			} else {
				writeJSONResp(w, http.StatusNotFound, map[string]string{"code": "plan_not_found", "error": "not found"})
			}
		case r.Method == http.MethodPost && p == "/plans":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.Billing.PutPlan(body)
			writeJSONResp(w, http.StatusOK, body)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/add_ons/"):
			code := strings.TrimPrefix(p, "/add_ons/")
			if ao, ok := g.Billing.GetAddOn(code); ok {
				writeJSONResp(w, http.StatusOK, map[string]any{"add_on": ao})
			} else {
				writeJSONResp(w, http.StatusNotFound, map[string]string{"code": "add_on_not_found", "error": "not found"})
			}
		case r.Method == http.MethodPost && p == "/add_ons":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			g.Billing.PutAddOn(body)
			writeJSONResp(w, http.StatusOK, body)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/subscriptions/"):
			key := strings.TrimPrefix(p, "/subscriptions/")
			if s, ok := g.Billing.GetSub(key); ok {
				writeJSONResp(w, http.StatusOK, map[string]any{"subscription": s})
			} else {
				writeJSONResp(w, http.StatusNotFound, map[string]string{"code": "subscription_not_found", "error": "not found"})
			}
		case r.Method == http.MethodPost && p == "/subscriptions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sub := g.Billing.CreateSub(body)
			writeJSONResp(w, http.StatusOK, map[string]any{"subscription": sub})
		case r.Method == http.MethodGet && p == "/invoices":
			writeJSONResp(w, http.StatusOK, map[string]any{"invoices": g.Billing.ListInvoices(), "meta": map[string]any{"next_page": nil}})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/invoices/"):
			id := strings.TrimPrefix(p, "/invoices/")
			if inv, ok := g.Billing.GetInvoice(id); ok {
				writeJSONResp(w, http.StatusOK, map[string]any{"invoice": inv})
			} else {
				writeJSONResp(w, http.StatusNotFound, map[string]string{"code": "invoice_not_found", "error": "not found"})
			}
		case r.Method == http.MethodPost && p == "/invoices":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			inv := g.Billing.CreateInvoice(body)
			writeJSONResp(w, http.StatusOK, map[string]any{"invoice": inv})
		default:
			http.Error(w, "not implemented", http.StatusNotImplemented)
		}
	})
}

// OTLPHandler captures OTLP HTTP trace/metric/log payloads in memory.
type otlpGRPCReceiver struct {
	coltracepb.UnimplementedTraceServiceServer
	store *OTLPReceiver
}

func (o *otlpGRPCReceiver) Export(_ context.Context, req *coltracepb.ExportTraceServiceRequest) (*coltracepb.ExportTraceServiceResponse, error) {
	o.store.Record("/opentelemetry.proto.collector.trace.v1.TraceService/Export", len(req.GetResourceSpans()))
	return &coltracepb.ExportTraceServiceResponse{}, nil
}

type otlpMetricsGRPC struct {
	colmetricspb.UnimplementedMetricsServiceServer
	store *OTLPReceiver
}

func (o *otlpMetricsGRPC) Export(_ context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	o.store.Record("/opentelemetry.proto.collector.metrics.v1.MetricsService/Export", len(req.GetResourceMetrics()))
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

type otlpLogsGRPC struct {
	collogspb.UnimplementedLogsServiceServer
	store *OTLPReceiver
}

func (o *otlpLogsGRPC) Export(_ context.Context, req *collogspb.ExportLogsServiceRequest) (*collogspb.ExportLogsServiceResponse, error) {
	o.store.Record("/opentelemetry.proto.collector.logs.v1.LogsService/Export", len(req.GetResourceLogs()))
	return &collogspb.ExportLogsServiceResponse{}, nil
}

// OTLPHandler accepts both OTLP/gRPC over h2c (used by Substrate/Envoy) and OTLP/HTTP (used by kagent/Node).
func (g *GatewayServer) OTLPHandler() http.Handler {
	grpcSrv := grpc.NewServer()
	coltracepb.RegisterTraceServiceServer(grpcSrv, &otlpGRPCReceiver{store: g.OTLP})
	colmetricspb.RegisterMetricsServiceServer(grpcSrv, &otlpMetricsGRPC{store: g.OTLP})
	collogspb.RegisterLogsServiceServer(grpcSrv, &otlpLogsGRPC{store: g.OTLP})

	httpHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcSrv.ServeHTTP(w, r)
			return
		}
		data, _ := io.ReadAll(r.Body)
		g.OTLP.Record(r.URL.Path, len(data))
		writeJSONResp(w, http.StatusOK, map[string]any{})
	})
	return h2c.NewHandler(httpHandler, &http2.Server{})
}

// MemoryS3 is a thread-safe in-memory object store.
type MemoryS3 struct {
	mu   sync.RWMutex
	objs map[string][]byte
}

func NewMemoryS3() *MemoryS3 { return &MemoryS3{objs: map[string][]byte{}} }
func (m *MemoryS3) Put(k string, v []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]byte, len(v))
	copy(cp, v)
	m.objs[k] = cp
}
func (m *MemoryS3) Get(k string) ([]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.objs[k]
	return v, ok
}
func (m *MemoryS3) Delete(k string) { m.mu.Lock(); defer m.mu.Unlock(); delete(m.objs, k) }
func (m *MemoryS3) Keys() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]string, 0, len(m.objs))
	for k := range m.objs {
		out = append(out, k)
	}
	return out
}
func (m *MemoryS3) Reset() { m.mu.Lock(); defer m.mu.Unlock(); m.objs = map[string][]byte{} }

// CreditsEngine enforces atomic non-overdraft postings (ADR-109).
type CreditsEngine struct {
	mu       sync.Mutex
	seq      int64
	balances map[string]int64
	idem     map[string]map[string]any
	events   *EventLog
}

type CreditTxRequest struct {
	Reference string `json:"reference,omitempty"`
	Postings  []struct {
		Source      string `json:"source"`
		Destination string `json:"destination"`
		Amount      int64  `json:"amount"`
		Asset       string `json:"asset"`
	} `json:"postings"`
}

func NewCreditsEngine(events *EventLog) *CreditsEngine {
	return &CreditsEngine{
		balances: map[string]int64{"world": 1_000_000_000},
		idem:     map[string]map[string]any{},
		events:   events,
	}
}
func (c *CreditsEngine) PostTx(idemKey string, req CreditTxRequest) (map[string]any, int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := idemKey
	if key == "" {
		key = req.Reference
	}
	if key != "" {
		if prev, ok := c.idem[key]; ok {
			return prev, http.StatusOK, nil
		}
	}
	for _, p := range req.Postings {
		if p.Source != "world" && c.balances[p.Source] < p.Amount {
			return nil, http.StatusBadRequest, fmt.Errorf("account %s has balance %d < %d", p.Source, c.balances[p.Source], p.Amount)
		}
	}
	for _, p := range req.Postings {
		c.balances[p.Source] -= p.Amount
		c.balances[p.Destination] += p.Amount
	}
	c.seq++
	res := map[string]any{"data": map[string]any{"id": c.seq, "postings": req.Postings}}
	if key != "" {
		c.idem[key] = res
	}
	return res, http.StatusOK, nil
}
func (c *CreditsEngine) Balance(acct string) map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	bal := c.balances[acct]
	return map[string]any{"CREDIT": map[string]int64{"balance": bal}}
}
func (c *CreditsEngine) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq = 0
	c.balances = map[string]int64{"world": 1_000_000_000}
	c.idem = map[string]map[string]any{}
}

// CreditsSnapshot captures balances and posted transaction idempotency keys.
type CreditsSnapshot struct {
	Seq      int64                     `json:"seq"`
	Balances map[string]int64          `json:"balances"`
	Idem     map[string]map[string]any `json:"idem,omitempty"`
}

func (c *CreditsEngine) Snapshot() CreditsSnapshot {
	if c == nil {
		return CreditsSnapshot{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	bal := make(map[string]int64, len(c.balances))
	for k, v := range c.balances {
		bal[k] = v
	}
	idem := make(map[string]map[string]any, len(c.idem))
	for k, v := range c.idem {
		idem[k] = v
	}
	return CreditsSnapshot{Seq: c.seq, Balances: bal, Idem: idem}
}

func (c *CreditsEngine) Restore(snap CreditsSnapshot) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq = snap.Seq
	if len(snap.Balances) == 0 {
		c.balances = map[string]int64{"world": 1_000_000_000}
	} else {
		c.balances = make(map[string]int64, len(snap.Balances))
		for k, v := range snap.Balances {
			c.balances[k] = v
		}
	}
	c.idem = make(map[string]map[string]any, len(snap.Idem))
	for k, v := range snap.Idem {
		c.idem[k] = v
	}
}

type webhookEndpoint struct {
	LagoID        string `json:"lago_id"`
	WebhookURL    string `json:"webhook_url"`
	SignatureAlgo string `json:"signature_algo"`
}

type BillingEngine struct {
	mu           sync.Mutex
	seq          int
	PublicKeyB64 string
	customers    []map[string]any
	plans        map[string]map[string]any
	addOns       map[string]map[string]any
	subs         map[string]map[string]any
	invoices     map[string]map[string]any
	webhooks     []webhookEndpoint
	events       *EventLog
}

func NewBillingEngine(events *EventLog, pubPEM []byte) *BillingEngine {
	return &BillingEngine{
		PublicKeyB64: base64.StdEncoding.EncodeToString(pubPEM),
		plans:        map[string]map[string]any{},
		addOns:       map[string]map[string]any{},
		subs:         map[string]map[string]any{},
		invoices:     map[string]map[string]any{},
		events:       events,
	}
}
func (b *BillingEngine) ListWebhooks() []webhookEndpoint {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]webhookEndpoint, 0, len(b.webhooks))
	return append(out, b.webhooks...)
}
func (b *BillingEngine) AddWebhook(u, algo string) webhookEndpoint {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	ep := webhookEndpoint{LagoID: fmt.Sprintf("wh-%d", b.seq), WebhookURL: u, SignatureAlgo: algo}
	b.webhooks = append(b.webhooks, ep)
	return ep
}
func (b *BillingEngine) DeleteWebhook(id string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var kept []webhookEndpoint
	for _, w := range b.webhooks {
		if w.LagoID != id {
			kept = append(kept, w)
		}
	}
	b.webhooks = kept
}
func (b *BillingEngine) PutCustomer(c map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.customers = append(b.customers, c)
}
func (b *BillingEngine) Customers() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]map[string]any, 0, len(b.customers))
	return append(out, b.customers...)
}
func (b *BillingEngine) PutPlan(body map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := body["plan"].(map[string]any); ok {
		b.plans[fmt.Sprint(p["code"])] = p
	}
}
func (b *BillingEngine) GetPlan(code string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	p, ok := b.plans[code]
	return p, ok
}
func (b *BillingEngine) PutAddOn(body map[string]any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if a, ok := body["add_on"].(map[string]any); ok {
		b.addOns[fmt.Sprint(a["code"])] = a
	}
}
func (b *BillingEngine) GetAddOn(code string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	a, ok := b.addOns[code]
	return a, ok
}
func (b *BillingEngine) CreateSub(body map[string]any) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	sub, _ := body["subscription"].(map[string]any)
	if sub == nil {
		sub = map[string]any{}
	}
	sub["status"] = "active"
	now := time.Now().UTC()
	sub["current_billing_period_started_at"] = now.Format(time.RFC3339)
	sub["current_billing_period_ending_at"] = now.AddDate(0, 1, 0).Format(time.RFC3339)
	b.subs[fmt.Sprint(sub["external_id"])] = sub
	return sub
}
func (b *BillingEngine) GetSub(k string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	s, ok := b.subs[k]
	return s, ok
}
func (b *BillingEngine) CreateInvoice(body map[string]any) map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq++
	id := fmt.Sprintf("inv-%d", b.seq)
	req, _ := body["invoice"].(map[string]any)
	extID := ""
	if req != nil {
		extID = fmt.Sprint(req["external_customer_id"])
	}
	inv := map[string]any{
		"lago_id":            id,
		"status":             "finalized",
		"payment_status":     "succeeded",
		"currency":           "USD",
		"fees_amount_cents":  0,
		"taxes_amount_cents": 0,
		"total_amount_cents": 0,
		"created_at":         time.Now().UTC().Format(time.RFC3339),
		"customer":           map[string]any{"external_id": extID},
	}
	b.invoices[id] = inv
	return inv
}
func (b *BillingEngine) GetInvoice(id string) (map[string]any, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	inv, ok := b.invoices[id]
	return inv, ok
}
func (b *BillingEngine) ListInvoices() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]map[string]any, 0, len(b.invoices))
	for _, inv := range b.invoices {
		out = append(out, inv)
	}
	return out
}
func (b *BillingEngine) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.customers = nil
	b.plans = map[string]map[string]any{}
	b.addOns = map[string]map[string]any{}
	b.subs = map[string]map[string]any{}
	b.invoices = map[string]map[string]any{}
	b.webhooks = nil
}

// BillingSnapshot captures Lago stand-in plans, add-ons, customers, subscriptions,
// invoices, and registered webhook endpoints.
type BillingSnapshot struct {
	Seq       int                       `json:"seq"`
	Customers []map[string]any          `json:"customers,omitempty"`
	Plans     map[string]map[string]any `json:"plans,omitempty"`
	AddOns    map[string]map[string]any `json:"addOns,omitempty"`
	Subs      map[string]map[string]any `json:"subs,omitempty"`
	Invoices  map[string]map[string]any `json:"invoices,omitempty"`
	Webhooks  []webhookEndpoint         `json:"webhooks,omitempty"`
}

func (b *BillingEngine) Snapshot() BillingSnapshot {
	if b == nil {
		return BillingSnapshot{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	raw, _ := json.Marshal(BillingSnapshot{
		Seq:       b.seq,
		Customers: b.customers,
		Plans:     b.plans,
		AddOns:    b.addOns,
		Subs:      b.subs,
		Invoices:  b.invoices,
		Webhooks:  b.webhooks,
	})
	var out BillingSnapshot
	_ = json.Unmarshal(raw, &out)
	return out
}

func (b *BillingEngine) Restore(snap BillingSnapshot) {
	if b == nil {
		return
	}
	raw, _ := json.Marshal(snap)
	var cp BillingSnapshot
	_ = json.Unmarshal(raw, &cp)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seq = cp.Seq
	b.customers = cp.Customers
	if cp.Plans != nil {
		b.plans = cp.Plans
	} else {
		b.plans = map[string]map[string]any{}
	}
	if cp.AddOns != nil {
		b.addOns = cp.AddOns
	} else {
		b.addOns = map[string]map[string]any{}
	}
	if cp.Subs != nil {
		b.subs = cp.Subs
	} else {
		b.subs = map[string]map[string]any{}
	}
	if cp.Invoices != nil {
		b.invoices = cp.Invoices
	} else {
		b.invoices = map[string]map[string]any{}
	}
	b.webhooks = cp.Webhooks
}

// GatewaySnapshot captures in-process gateway store state (S3, Credits, Billing)
// for disk persistence across down/up and /__emu/snapshot + /restore.
type GatewaySnapshot struct {
	S3Keys  map[string][]byte `json:"s3Keys,omitempty"`
	Credits CreditsSnapshot   `json:"credits"`
	Billing BillingSnapshot   `json:"billing"`
}

func (g *GatewayServer) Snapshot() GatewaySnapshot {
	snap := GatewaySnapshot{
		S3Keys:  map[string][]byte{},
		Credits: g.Credits.Snapshot(),
		Billing: g.Billing.Snapshot(),
	}
	if g.S3 != nil {
		for _, k := range g.S3.Keys() {
			if v, ok := g.S3.Get(k); ok {
				snap.S3Keys[k] = append([]byte(nil), v...)
			}
		}
	}
	return snap
}

func (g *GatewayServer) Restore(snap GatewaySnapshot) {
	if g == nil {
		return
	}
	if g.S3 != nil {
		g.S3.Reset()
		for k, v := range snap.S3Keys {
			g.S3.Put(k, v)
		}
	}
	g.Credits.Restore(snap.Credits)
	g.Billing.Restore(snap.Billing)
}

type OTLPReceiver struct {
	mu     sync.Mutex
	counts map[string]int
}

func NewOTLPReceiver() *OTLPReceiver { return &OTLPReceiver{counts: map[string]int{}} }
func (o *OTLPReceiver) Record(path string, bytes int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.counts[path] += bytes
}
func (o *OTLPReceiver) Reset() { o.mu.Lock(); defer o.mu.Unlock(); o.counts = map[string]int{} }

type AgentVaultStore struct {
	mu    sync.Mutex
	creds map[string]map[string]any
}

func NewAgentVaultStore() *AgentVaultStore {
	return &AgentVaultStore{creds: map[string]map[string]any{}}
}
func (v *AgentVaultStore) IssueToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
func (v *AgentVaultStore) SetCred(name string, c map[string]any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.creds[name] = c
}
func (v *AgentVaultStore) Reset() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.creds = map[string]map[string]any{}
}

// admitAppHost applies an appHosts route's cross-origin rules. fromAppHost is whether the request's Origin is one
// of the application's app hosts; handled is whether it has been answered (a preflight, or a refusal).
func (g *GatewayServer) admitAppHost(w http.ResponseWriter, r *http.Request) (fromAppHost, handled bool) {
	origin := r.Header.Get("Origin")
	if origin == "" || g.AppOrigins == nil {
		return false, false
	}
	origins, err := g.AppOrigins(r.Context())
	if err != nil {
		http.Error(w, "reading the application's app hosts: "+err.Error(), http.StatusServiceUnavailable)
		return false, true
	}
	if !slices.Contains(origins, origin) {
		// Another origin: no grant, and the browser keeps the answer from it.
		return false, false
	}
	if r.Header.Get("Cookie") != "" {
		http.Error(w, "a request from an app host carries no cookies", http.StatusForbidden)
		return true, true
	}
	if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		h.Set("Access-Control-Max-Age", "600")
		w.WriteHeader(http.StatusNoContent)
		return true, true
	}
	return true, false
}

// appHostCORS removes the application's own CORS from its answer on an appHosts route and, for an admitted app host
// (origin set), grants that origin alone: which origins are admitted is the platform's to say.
type appHostCORS struct {
	http.ResponseWriter
	origin string
	wrote  bool
}

func (c *appHostCORS) WriteHeader(code int) {
	if !c.wrote {
		c.wrote = true
		h := c.Header()
		for k := range h {
			key := http.CanonicalHeaderKey(k)
			// Which response headers an admitted page may read is the application's to say; who is admitted is not.
			if key == "Access-Control-Expose-Headers" && c.origin != "" {
				continue
			}
			if strings.HasPrefix(key, "Access-Control-") {
				h.Del(k)
			}
		}
		if c.origin != "" {
			h.Set("Access-Control-Allow-Origin", c.origin)
		}
		h.Add("Vary", "Origin")
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *appHostCORS) Write(b []byte) (int, error) {
	if !c.wrote {
		c.WriteHeader(http.StatusOK)
	}
	return c.ResponseWriter.Write(b)
}

func (c *appHostCORS) Flush() {
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		if !c.wrote {
			c.WriteHeader(http.StatusOK)
		}
		f.Flush()
	}
}
