package emulator

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/open-policy-agent/opa/v1/storage/inmem"
)

//go:embed lakehouse/opa-bridge/lakekeeper/*.rego lakehouse/opa-bridge/trino/*.rego lakehouse/platform.rego
var embeddedLakehouseRegoFS embed.FS

// LakehouseOPAConfig configures the in-process Lakekeeper OPA bridge + ADR-118 §6 platform policy.
type LakehouseOPAConfig struct {
	LakekeeperURL      string
	OIDCTokenEndpoint  string
	ClientID           string
	ClientSecret       string
	CatalogToWarehouse map[string]string
	AdminUsers         []string
	MaintenanceUsers   []string
	ExecutorUsers      []string
	ReconcilerUsers    []string
	OLakeUsers         []string
	Events             *EventLog
}

// LakehouseOPAEngine compiles the real Lakekeeper v0.15.1 OPA bridge policies
// together with the ADR-118 §6 platform policy and serves OPA v1 REST endpoints.
type LakehouseOPAEngine struct {
	cfg           LakehouseOPAConfig
	bridgeAllowQ  rego.PreparedEvalQuery
	bridgeBatchQ  rego.PreparedEvalQuery
	platformAllow rego.PreparedEvalQuery
	platformBatch rego.PreparedEvalQuery
	events        *EventLog
}

// NewLakehouseOPAEngine builds an in-process OPA evaluator combining the
// Lakekeeper OPA bridge and ADR-118 §6 platform enforcement rules.
func NewLakehouseOPAEngine(ctx context.Context, cfg LakehouseOPAConfig) (*LakehouseOPAEngine, error) {
	if cfg.LakekeeperURL == "" {
		cfg.LakekeeperURL = "http://127.0.0.1:8181"
	}
	if len(cfg.CatalogToWarehouse) == 0 {
		cfg.CatalogToWarehouse = map[string]string{"lakehouse": "lakehouse"}
	}
	if len(cfg.MaintenanceUsers) == 0 {
		cfg.MaintenanceUsers = []string{"maintenance"}
	}
	if len(cfg.ExecutorUsers) == 0 {
		cfg.ExecutorUsers = []string{"executor"}
	}
	if len(cfg.ReconcilerUsers) == 0 {
		cfg.ReconcilerUsers = []string{"reconciler"}
	}
	if len(cfg.OLakeUsers) == 0 {
		cfg.OLakeUsers = []string{"olake"}
	}

	modules := map[string]string{
		"configuration.rego": renderOPAConfigurationModule(cfg),
	}
	err := fs.WalkDir(embeddedLakehouseRegoFS, "lakehouse", func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() || !strings.HasSuffix(p, ".rego") {
			return wErr
		}
		b, rErr := embeddedLakehouseRegoFS.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		modules[p] = string(b)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("loading embedded OPA policies: %w", err)
	}

	storeData := map[string]any{
		"platform_config": map[string]any{
			"maintenance_users": cfg.MaintenanceUsers,
			"executor_users":    cfg.ExecutorUsers,
			"reconciler_users":  cfg.ReconcilerUsers,
			"olake_users":       cfg.OLakeUsers,
		},
	}

	prepare := func(query string) (rego.PreparedEvalQuery, error) {
		opts := []func(*rego.Rego){
			rego.Query(query),
			rego.Store(inmem.NewFromObject(storeData)),
		}
		for name, src := range modules {
			opts = append(opts, rego.Module(name, src))
		}
		return rego.New(opts...).PrepareForEval(ctx)
	}

	bAllow, err := prepare("data.trino.allow")
	if err != nil {
		return nil, fmt.Errorf("compiling data.trino.allow: %w", err)
	}
	bBatch, err := prepare("data.trino.batch")
	if err != nil {
		return nil, fmt.Errorf("compiling data.trino.batch: %w", err)
	}
	pAllow, err := prepare("data.trino_platform.allow")
	if err != nil {
		return nil, fmt.Errorf("compiling data.trino_platform.allow: %w", err)
	}
	pBatch, err := prepare("data.trino_platform.batch")
	if err != nil {
		return nil, fmt.Errorf("compiling data.trino_platform.batch: %w", err)
	}

	return &LakehouseOPAEngine{
		cfg:           cfg,
		bridgeAllowQ:  bAllow,
		bridgeBatchQ:  bBatch,
		platformAllow: pAllow,
		platformBatch: pBatch,
		events:        cfg.Events,
	}, nil
}

func renderOPAConfigurationModule(cfg LakehouseOPAConfig) string {
	catalogs := make([]map[string]string, 0, len(cfg.CatalogToWarehouse))
	for cat, wh := range cfg.CatalogToWarehouse {
		catalogs = append(catalogs, map[string]string{
			"name":                 cat,
			"lakekeeper_id":        "default",
			"lakekeeper_warehouse": wh,
		})
	}
	catJSON, _ := json.Marshal(catalogs)
	adminJSON, _ := json.Marshal(cfg.AdminUsers)
	return fmt.Sprintf(`package configuration

lakekeeper := [{
	"id": "default",
	"url": %q,
	"openid_token_endpoint": %q,
	"client_id": %q,
	"client_secret": %q,
	"scope": "lakekeeper",
	"max_batch_check_size": 1000,
	"list_everything_grants_tabular_metadata": true,
}]

trino_allow_unmanaged_catalogs := false

trino_admin_users := %s

trino_catalog := %s
`, strings.TrimRight(cfg.LakekeeperURL, "/"), cfg.OIDCTokenEndpoint, cfg.ClientID, cfg.ClientSecret, string(adminJSON), string(catJSON))
}

// EvaluateAllow evaluates both the Lakekeeper OPA bridge (`data.trino.allow`)
// and the ADR-118 §6 platform policy (`data.trino_platform.allow`).
func (o *LakehouseOPAEngine) EvaluateAllow(ctx context.Context, input any) (bool, error) {
	platOK, err := evalBoolQuery(ctx, o.platformAllow, input)
	if err != nil || !platOK {
		return false, err
	}
	return evalBoolQuery(ctx, o.bridgeAllowQ, input)
}

// EvaluatePlatformOnlyAllow evaluates only the platform policy layer (`data.trino_platform.allow`).
func (o *LakehouseOPAEngine) EvaluatePlatformOnlyAllow(ctx context.Context, input any) (bool, error) {
	return evalBoolQuery(ctx, o.platformAllow, input)
}

// EvaluateBatch returns indices permitted by BOTH the platform policy AND Lakekeeper bridge.
func (o *LakehouseOPAEngine) EvaluateBatch(ctx context.Context, input any) ([]int, error) {
	platIdx, err := evalIntSetQuery(ctx, o.platformBatch, input)
	if err != nil {
		return nil, err
	}
	bridgeIdx, err := evalIntSetQuery(ctx, o.bridgeBatchQ, input)
	if err != nil {
		return nil, err
	}
	platSet := map[int]bool{}
	for _, i := range platIdx {
		platSet[i] = true
	}
	out := make([]int, 0, len(bridgeIdx))
	for _, i := range bridgeIdx {
		if platSet[i] {
			out = append(out, i)
		}
	}
	return out, nil
}

// Handler returns the OPA REST API handler consumed by Trino (`opa-access-control`).
func (o *LakehouseOPAEngine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{})
	})
	mux.HandleFunc("POST /v1/data/trino/allow", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		allowed, err := o.EvaluateAllow(r.Context(), body.Input)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if !allowed && o.events != nil {
			o.events.Record(EventRecord{Kind: "opa_deny", Target: "trino", Message: "OPA refused Trino operation"})
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"result": allowed})
	})
	mux.HandleFunc("POST /v1/data/trino/batch", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Input any `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		indices, err := o.EvaluateBatch(r.Context(), body.Input)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if indices == nil {
			indices = []int{}
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"result": indices})
	})
	return mux
}

func evalBoolQuery(ctx context.Context, pq rego.PreparedEvalQuery, input any) (bool, error) {
	rs, err := pq.Eval(ctx, rego.EvalInput(input))
	if err != nil || len(rs) == 0 || len(rs[0].Expressions) == 0 {
		return false, err
	}
	b, _ := rs[0].Expressions[0].Value.(bool)
	return b, nil
}

func evalIntSetQuery(ctx context.Context, pq rego.PreparedEvalQuery, input any) ([]int, error) {
	rs, err := pq.Eval(ctx, rego.EvalInput(input))
	if err != nil || len(rs) == 0 || len(rs[0].Expressions) == 0 {
		return nil, err
	}
	slice, ok := rs[0].Expressions[0].Value.([]any)
	if !ok {
		return nil, nil
	}
	out := make([]int, 0, len(slice))
	for _, item := range slice {
		switch v := item.(type) {
		case json.Number:
			if n, nErr := v.Int64(); nErr == nil {
				out = append(out, int(n))
			}
		case float64:
			out = append(out, int(v))
		case int:
			out = append(out, v)
		}
	}
	return out, nil
}
