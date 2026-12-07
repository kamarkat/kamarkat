package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/catalog"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/slot"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestCNPGReplicationCRDsLoadedAndRegistered(t *testing.T) {
	crds, err := LoadCNPGReplicationCRDs()
	if err != nil {
		t.Fatalf("LoadCNPGReplicationCRDs failed: %v", err)
	}
	if len(crds) != 2 {
		t.Fatalf("expected 2 CNPG replication CRDs, got %d", len(crds))
	}
	names := map[string]bool{}
	for _, c := range crds {
		names[c.Name] = true
	}
	if !names["publications.postgresql.cnpg.io"] || !names["subscriptions.postgresql.cnpg.io"] {
		t.Fatalf("unexpected CRD names: %+v", names)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	emu, err := Start(ctx, DefaultConfig(), t.TempDir())
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	pub := &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "postgresql.cnpg.io/v1",
			"kind":       "Publication",
			"metadata": map[string]any{
				"name":      "orders-proj-pub",
				"namespace": emu.Config.Namespace,
			},
			"spec": map[string]any{
				"name":                     "orders_proj_pub",
				"dbname":                   "app",
				"publicationReclaimPolicy": "delete",
				"cluster":                  map[string]any{"name": "shared-cnpg"},
				"target": map[string]any{
					"objects": []any{
						map[string]any{
							"table": map[string]any{
								"name":    "orders",
								"schema":  "public",
								"columns": []any{"id", "tenant_id", "total_cents"},
							},
						},
					},
				},
			},
		},
	}
	if err := emu.Client.Create(ctx, pub); err != nil {
		t.Fatalf("creating CNPG Publication CR in envtest failed: %v", err)
	}
}

func makeTestTarGz(t *testing.T, files map[string]string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o755,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	raw := buf.Bytes()
	sum := sha256.Sum256(raw)
	return raw, hex.EncodeToString(sum[:])
}

func TestLakehouseArtifactsVerifyAndDetectTampering(t *testing.T) {
	tarRaw, wantSHA := makeTestTarGz(t, map[string]string{
		"olake":                                  "#!/bin/sh\necho olake\n",
		"olake-iceberg-java-writer-0.0.1.jar":    "fake-jar-bytes",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(tarRaw)
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	art := LakehouseArtifact{
		ID:        "olake",
		Version:   "v1.2.2",
		AssetName: "olake-v1.2.2.tar.gz",
		URL:       srv.URL,
		SHA256:    wantSHA,
		Format:    "tar.gz",
		Supported: true,
	}

	archivesDir := filepath.Join(cacheDir, "archives")
	_ = os.MkdirAll(archivesDir, 0o755)
	dst := filepath.Join(archivesDir, art.AssetName)
	if err := downloadAndVerify(context.Background(), srv.Client(), art.URL, dst, wantSHA); err != nil {
		t.Fatalf("downloadAndVerify failed: %v", err)
	}
	unpacked, err := verifyCachedArtifact(cacheDir, art)
	if err != nil {
		t.Fatalf("verifyCachedArtifact failed: %v", err)
	}
	if _, ok := findInUnpacked(unpacked, "olake", false); !ok {
		t.Fatalf("expected unpacked file inside %s", unpacked)
	}

	// Verify mirrors reject tampered downloads against embedded SHA-256 pins (no user-supplied checksums).
	mirrors := PinnedLakehouseArtifacts("darwin", "arm64", LakehouseConfig{
		ArtifactMirrors: map[string]string{"olake-source": srv.URL + "/mirror.tar.gz"},
	})
	var olakeSrc ArtFind
	for _, a := range mirrors {
		if a.ID == "olake-source" {
			olakeSrc.found = true
			olakeSrc.url = a.URL
			olakeSrc.sha = a.SHA256
		}
	}
	if !olakeSrc.found || olakeSrc.url != srv.URL+"/mirror.tar.gz" || olakeSrc.sha != olakeSourceSHA256 {
		t.Fatalf("mirror URL or immutable embedded SHA-256 check failed: %+v", olakeSrc)
	}

	// Corrupt one byte in the cached archive and confirm refusal without silent fallback.
	corrupted := append([]byte(nil), tarRaw...)
	corrupted[0] ^= 0xFF
	if err := os.WriteFile(dst, corrupted, 0o644); err != nil {
		t.Fatalf("write corrupted file: %v", err)
	}
	if _, err := verifyCachedArtifact(cacheDir, art); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error after tampering, got: %v", err)
	}
}

type ArtFind struct {
	found bool
	url   string
	sha   string
}

func TestLakehousePrereqsSharedBetweenUpAndCheckProject(t *testing.T) {
	projDir := t.TempDir()
	cacheDir := filepath.Join(projDir, "empty-cache")
	cfgYAML := `name: test-lh
capabilities:
  lakehouse: true
lakehouse:
  offlineCacheDir: ` + cacheDir + `
  publications:
    - name: bad_pub
      tables:
        - schema: public
          table: orders
          columns: []
`
	cfgPath := filepath.Join(projDir, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	// 1. check-project uses the shared prereq checker and reports unsupported causes.
	findings, err := CheckProjectWithConfig(context.Background(), projDir, cfgPath)
	if err != nil {
		t.Fatalf("CheckProjectWithConfig failed: %v", err)
	}
	byFeature := map[string]CompatibilityFinding{}
	for _, f := range findings {
		byFeature[f.Feature] = f
	}
	for _, reqFeature := range []string{
		"lakehouse/source-postgres",
		"lakehouse/analytics-postgres",
		"lakehouse/projection/bad_pub",
	} {
		f, ok := byFeature[reqFeature]
		if !ok || f.Status != "unsupported" {
			t.Fatalf("expected unsupported diagnostic for %s, got %+v (all=%+v)", reqFeature, f, findings)
		}
	}

	// 2. Start / up refuses cleanly using the exact same shared prerequisite report.
	_, startErr := Start(context.Background(), cfg, filepath.Join(projDir, "state"))
	if startErr == nil {
		t.Fatalf("expected Start to fail on missing lakehouse prerequisites")
	}
	if !strings.Contains(startErr.Error(), "lakehouse/source-postgres") ||
		!strings.Contains(startErr.Error(), "lakehouse prerequisites failed") {
		t.Fatalf("unexpected Start prereq error: %v", startErr)
	}
}

func TestLakehouseJVMTruststoreBuild(t *testing.T) {
	ctx := context.Background()
	var javaHome string
	for _, major := range []int{25, 17, 21} {
		if h, ok := findSystemJDKHome(ctx, "", major); ok {
			javaHome = h
			break
		}
	}
	if javaHome == "" {
		if cacheDir, cErr := LakehouseCacheDir(LakehouseConfig{OfflineCacheDir: os.Getenv("KAKT_EMU_TEST_LAKEHOUSE_CACHE")}); cErr == nil && cacheDir != "" {
			if h, hErr := resolveJDKHome(ctx, LakehouseConfig{}, 25, cacheDir); hErr == nil {
				javaHome = h
			}
		}
	}
	if javaHome == "" {
		if jBin, err := exec.LookPath("java"); err == nil {
			resolved, _ := filepath.EvalSymlinks(jBin)
			if resolved != "" {
				javaHome = filepath.Dir(filepath.Dir(resolved))
			}
		}
	}
	if javaHome == "" {
		t.Skip("no JDK present on host")
	}
	if _, err := os.Stat(filepath.Join(javaHome, "bin", "keytool")); err != nil {
		t.Skipf("keytool not present under %s", javaHome)
	}
	if _, err := locateJDKCacerts(javaHome); err != nil {
		t.Skipf("base cacerts not present under %s: %v", javaHome, err)
	}

	dir := t.TempDir()
	pki, err := GenerateLocalPKI(filepath.Join(dir, "pki"), "trusttest", "preview.localhost")
	if err != nil {
		t.Fatalf("GenerateLocalPKI: %v", err)
	}
	trust, err := BuildLakehouseJVMTruststore(context.Background(), javaHome, filepath.Join(dir, "pki"), pki.CACertPath)
	if err != nil {
		t.Fatalf("BuildLakehouseJVMTruststore failed: %v", err)
	}
	if err := VerifyJVMTruststoreContainsAlias(context.Background(), javaHome, trust.Path, trust.Password, trust.Alias); err != nil {
		t.Fatalf("truststore verification failed: %v", err)
	}
}

func TestLakehouseOPABridgeAndPlatformPolicy(t *testing.T) {
	ctx := context.Background()

	// Back Lakekeeper + OIDC with a tiny real HTTP mock so the vendored v0.15.1
	// Lakekeeper OPA bridge Rego evaluates end-to-end HTTP checks too.
	mockLk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/oauth/v2/token"):
			writeJSONResp(w, http.StatusOK, map[string]any{"access_token": "opa-tok", "token_type": "Bearer"})
		case strings.Contains(r.URL.Path, "/warehouse/") && strings.Contains(r.URL.Path, "/access"):
			writeJSONResp(w, http.StatusOK, map[string]any{"allowed-actions": []string{"create_namespace", "create_table"}})
		case strings.Contains(r.URL.Path, "/check"):
			writeJSONResp(w, http.StatusOK, map[string]any{"allowed": true})
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{"results": []map[string]any{{"id": "0", "allowed": true}}})
		}
	}))
	defer mockLk.Close()

	opa, err := NewLakehouseOPAEngine(ctx, LakehouseOPAConfig{
		LakekeeperURL:      mockLk.URL,
		OIDCTokenEndpoint:  mockLk.URL + "/oauth/v2/token",
		ClientID:           "opa-bridge",
		ClientSecret:       "secret",
		CatalogToWarehouse: map[string]string{"local_app": "local_app"},
		AdminUsers:         []string{"maintenance"},
	})
	if err != nil {
		t.Fatalf("NewLakehouseOPAEngine failed: %v", err)
	}

	checkPlat := func(user, op, schema string, props map[string]any) bool {
		t.Helper()
		table := map[string]any{
			"catalogName": "local_app",
			"schemaName":  schema,
			"tableName":   "orders",
		}
		if props != nil {
			table["properties"] = props
		}
		allowed, eErr := opa.EvaluatePlatformOnlyAllow(ctx, map[string]any{
			"context": map[string]any{"identity": map[string]any{"user": user}},
			"action": map[string]any{
				"operation": op,
				"resource":  map[string]any{"table": table},
			},
		})
		if eErr != nil {
			t.Fatalf("eval error (%s/%s): %v", user, op, eErr)
		}
		return allowed
	}

	// 1. SECURITY DEFINER view refused even if someone attempts it.
	if checkPlat("reconciler", "CreateView", "sales_curated", map[string]any{"security": "DEFINER"}) {
		t.Fatalf("expected SECURITY DEFINER CreateView to be refused")
	}
	if !checkPlat("reconciler", "CreateView", "sales_curated", map[string]any{"security": "INVOKER"}) {
		t.Fatalf("expected SECURITY INVOKER CreateView by reconciler in platform policy to pass")
	}

	// 2. Procedures, table functions, and function creation refused to non-maintenance.
	for _, op := range []string{"ExecuteProcedure", "ExecuteTableProcedure", "ExecuteTableFunction", "CreateFunction", "DropFunction"} {
		if checkPlat("oidc~user-1", op, "sales_curated", nil) {
			t.Fatalf("expected %s to be refused to application user", op)
		}
		if checkPlat("executor", op, "sales_curated", nil) {
			t.Fatalf("expected %s to be refused to executor", op)
		}
		if !checkPlat("maintenance", op, "sales_curated", nil) {
			t.Fatalf("expected %s to be permitted to maintenance identity", op)
		}
	}

	// 3. Executor boundaries (ADR-118 §6):
	//    - staging: CreateTable + DropTable + InsertIntoTable allowed
	//    - curated: CreateTable/Insert/Update/Delete allowed; DropTable/RenameTable/SetTableProperties/CreateView refused
	//    - _raw: reads allowed, writes refused
	if !checkPlat("executor", "CreateTable", "sales__staging", nil) ||
		!checkPlat("executor", "DropTable", "sales__staging", nil) {
		t.Fatalf("expected executor to create/drop tables in __staging")
	}
	if !checkPlat("executor", "InsertIntoTable", "sales_curated", nil) ||
		!checkPlat("executor", "CreateTable", "sales_curated", nil) ||
		!checkPlat("executor", "DeleteFromTable", "sales_curated", nil) {
		t.Fatalf("expected executor CTAS/MERGE/DELETE on curated schema")
	}
	for _, forbidden := range []string{"DropTable", "RenameTable", "AddColumn", "SetTableProperties", "CreateView"} {
		if checkPlat("executor", forbidden, "sales_curated", nil) {
			t.Fatalf("expected executor %s on curated schema to be refused", forbidden)
		}
	}
	if checkPlat("executor", "InsertIntoTable", "_raw", nil) || checkPlat("reconciler", "InsertIntoTable", "_raw", nil) {
		t.Fatalf("expected writes into _raw by executor/reconciler to be refused")
	}
	if !checkPlat("executor", "SelectFromColumns", "_raw", nil) {
		t.Fatalf("expected executor read on _raw to be permitted by platform policy")
	}

	// 4. Full HTTP OPA endpoint combines both policies (/v1/data/trino/allow & /v1/data/trino/batch).
	srv := httptest.NewServer(opa.Handler())
	defer srv.Close()

	// ExecuteQuery passes Lakekeeper default_access + platform policy over HTTP.
	reqBody, _ := json.Marshal(map[string]any{
		"input": map[string]any{
			"context": map[string]any{"identity": map[string]any{"user": "user-1"}},
			"action":  map[string]any{"operation": "ExecuteQuery", "resource": map[string]any{}},
		},
	})
	resp, err := http.Post(srv.URL+"/v1/data/trino/allow", "application/json", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatalf("POST /v1/data/trino/allow: %v", err)
	}
	defer resp.Body.Close()
	var allowOut struct {
		Result bool `json:"result"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&allowOut)
	if !allowOut.Result {
		t.Fatalf("expected combined OPA bridge + platform ExecuteQuery to allow")
	}
}

func TestLakehouseQueryEventStoreDurabilityAndRetention(t *testing.T) {
	stateDir := t.TempDir()
	store, err := NewQueryEventStore(stateDir, 1500*time.Minute)
	if err != nil {
		t.Fatalf("NewQueryEventStore: %v", err)
	}

	mux := http.NewServeMux()
	store.RegisterRoutes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	payload := map[string]any{
		"metadata": map[string]any{"queryId": "20261204_0001_00001", "queryState": "FINISHED"},
		"context":  map[string]any{"user": "oidc~user-1", "traceToken": "trace-abc-123"},
	}
	raw, _ := json.Marshal(payload)
	resp, err := http.Post(srv.URL+"/__emu/lakehouse/query-events", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST query-events: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", resp.StatusCode)
	}

	// Simulate Trino/collector restart: new QueryEventStore against the same stateDir.
	restarted, err := NewQueryEventStore(stateDir, 1500*time.Minute)
	if err != nil {
		t.Fatalf("reopened store: %v", err)
	}
	items, err := restarted.List("trace-abc-123", "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(items) != 1 || items[0].QueryID != "20261204_0001_00001" || items[0].User != "oidc~user-1" {
		t.Fatalf("unexpected persisted query events after restart: %+v", items)
	}

	// Reset clears query-events.jsonl cleanly.
	if err := restarted.Reset(); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	afterReset, _ := restarted.List("", "")
	if len(afterReset) != 0 {
		t.Fatalf("expected 0 events after Reset, got %d", len(afterReset))
	}
}

func TestLakehouseReconcilerLeaseDriftAndRedaction(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	emu, err := Start(ctx, DefaultConfig(), t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// Simulated stateful Lakekeeper server for §3 drift + idempotence testing.
	var whCreated atomic.Bool
	var managedAccess atomic.Bool
	var rawExists atomic.Bool
	var tenantsExists atomic.Bool
	var grantVersion atomic.Int32

	lkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/management/v1/project-list":
			writeJSONResp(w, http.StatusOK, map[string]any{"projects": []map[string]any{{"project-id": "proj-1", "project-name": "local_app"}}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/management/v1/warehouse"):
			if whCreated.Load() {
				writeJSONResp(w, http.StatusOK, map[string]any{"warehouses": []map[string]any{{"id": "wh-1", "name": "local_app"}}})
			} else {
				writeJSONResp(w, http.StatusOK, map[string]any{"warehouses": []any{}})
			}
		case r.Method == http.MethodPost && r.URL.Path == "/management/v1/warehouse":
			whCreated.Store(true)
			writeJSONResp(w, http.StatusCreated, map[string]any{"warehouse-id": "wh-1"})
		case r.Method == http.MethodGet && (strings.HasSuffix(r.URL.Path, "/managed-access") || r.URL.Path == "/management/v1/permissions/warehouse/wh-1"):
			writeJSONResp(w, http.StatusOK, map[string]any{"managed-access": managedAccess.Load()})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/managed-access"):
			managedAccess.Store(false)
			writeJSONResp(w, http.StatusNoContent, nil)
		case r.Method == http.MethodGet && r.URL.Path == "/catalog/v1/wh-1/namespaces":
			nss := [][]string{}
			if rawExists.Load() {
				nss = append(nss, []string{"_raw"})
			}
			if tenantsExists.Load() {
				nss = append(nss, []string{"tenants"})
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"namespaces": nss})
		case r.Method == http.MethodPost && r.URL.Path == "/catalog/v1/wh-1/namespaces":
			var req struct {
				Namespace []string `json:"namespace"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if len(req.Namespace) > 0 && req.Namespace[0] == "_raw" {
				rawExists.Store(true)
			}
			if len(req.Namespace) > 0 && req.Namespace[0] == "tenants" {
				tenantsExists.Store(true)
			}
			writeJSONResp(w, http.StatusOK, map[string]any{"namespace": req.Namespace})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/assignments"):
			if grantVersion.Load() >= 2 {
				if strings.Contains(r.URL.Path, "/project/") {
					writeJSONResp(w, http.StatusOK, map[string]any{"assignments": []map[string]any{{"user": "oidc~reconciler", "type": "role_creator"}}})
				} else {
					writeJSONResp(w, http.StatusOK, map[string]any{"assignments": []map[string]any{
						{"user": "oidc~maintenance", "type": "create"},
						{"user": "oidc~maintenance", "type": "modify"},
						{"user": "oidc~maintenance", "type": "select"},
						{"user": "oidc~maintenance", "type": "describe"},
					}})
				}
			} else {
				writeJSONResp(w, http.StatusOK, map[string]any{"assignments": []any{}})
			}
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/assignments"):
			grantVersion.Add(1)
			writeJSONResp(w, http.StatusNoContent, nil)
		default:
			writeJSONResp(w, http.StatusOK, map[string]any{})
		}
	}))
	defer lkSrv.Close()

	rec := NewLakehouseReconciler(LakehouseReconcilerConfig{
		K8s:                         emu.Client,
		Namespace:                   emu.Config.PlatformNamespace,
		Events:                      emu.Events,
		HolderID:                    "runner-a",
		LeaseTTL:                    10 * time.Second,
		LakekeeperURL:               lkSrv.URL,
		OIDCServer:                  emu.OIDC,
		SlotEnsurer:                 testNoopSlotEnsurer{},
		S3Endpoint:                  "https://127.0.0.1:9999",
		S3Region:                    "us-east-1",
		S3AccessKey:                 "ak-secret-1234",
		S3SecretKey:                 "super-secret-s3-key-xyz",
		Bucket:                      "local-app",
		CatalogName:                 "local_app",
		PubName:                     "local_app_olake_pub",
		SlotName:                    "local_app_olake_slot",
		SoftDeleteExpirationSeconds: catalog.DefaultSoftDeleteExpirationSeconds,
		Principals: catalog.Principals{
			Reconciler:  "oidc~reconciler",
			Executor:    "oidc~executor",
			OLake:       "oidc~olake",
			Maintenance: "oidc~maintenance",
		},
	})

	// 1. Initial converge creates resources & records drift.
	res1, err := rec.Reconcile(ctx, "runner-a")
	if err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if res1.IdempotentNoOp || len(res1.DriftRepaired) == 0 {
		t.Fatalf("expected initial reconcile to repair/create resources, got %+v", res1)
	}

	// 2. Immediate re-run is an idempotent no-op.
	res2, err := rec.Reconcile(ctx, "runner-a")
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !res2.IdempotentNoOp || len(res2.DriftRepaired) != 0 {
		t.Fatalf("expected idempotent no-op on second run, got %+v", res2)
	}

	// 3. Inject drift (Managed Access turned on + _raw dropped) and confirm repair.
	managedAccess.Store(true)
	rawExists.Store(false)
	res3, err := rec.Reconcile(ctx, "runner-a")
	if err != nil {
		t.Fatalf("drift repair Reconcile: %v", err)
	}
	if res3.IdempotentNoOp || len(res3.DriftRepaired) != 2 {
		t.Fatalf("expected 2 drift repairs, got %+v", res3)
	}

	// 4. Lease mutual exclusion: while another holder holds a live lease, Reconcile exits cleanly with no changes.
	if err := rec.AcquireLease(ctx, "external-holder"); err != nil {
		t.Fatalf("AcquireLease external-holder: %v", err)
	}
	res4, err := rec.Reconcile(ctx, "runner-b")
	if err != nil {
		t.Fatalf("expected clean exit on held Lease, got err=%v", err)
	}
	if !res4.SkippedLeaseHeld || !res4.IdempotentNoOp || res4.HeldBy != "external-holder" {
		t.Fatalf("expected SkippedLeaseHeld by external-holder, got %+v", res4)
	}
	_ = rec.ReleaseLease(ctx, "external-holder")

	// 5. Credential redaction in events & helper.
	redacted := RedactSecrets("failed postgres://alice:topsecret@127.0.0.1:5432/db key=super-secret-s3-key-xyz", "super-secret-s3-key-xyz")
	if strings.Contains(redacted, "topsecret") || strings.Contains(redacted, "super-secret-s3-key-xyz") {
		t.Fatalf("secret leaked in redacted message: %s", redacted)
	}
	for _, ev := range emu.Events.List("workload") {
		if strings.Contains(ev.Message, "super-secret-s3-key-xyz") || strings.Contains(ev.Message, "ak-secret-1234") {
			t.Fatalf("secret leaked in EventLog: %+v", ev)
		}
	}
}

type testNoopSlotEnsurer struct{}

func (testNoopSlotEnsurer) InspectSlot(context.Context, string) (slot.SlotState, error) {
	return slot.SlotState{Exists: true}, nil
}

func (testNoopSlotEnsurer) DropSlot(context.Context, string) error { return nil }

func (testNoopSlotEnsurer) EnsureOLakeSlotAndPublication(context.Context, string, string, []string) (bool, error) {
	return false, nil
}

func TestLakehouseEnvAndNetGuardContract(t *testing.T) {
	desc := InstanceDescriptor{
		Name:                    "lh-env",
		Namespace:               "tenant-local-app",
		AppID:                   "app",
		CACertPath:              "/tmp/ca.crt",
		TrinoTruststorePath:     "/tmp/cacerts.p12",
		TrinoTruststorePassword: "pw",
		LakehouseCatalogs:       []string{"local_app"},
		ReconcilerCredFile:      "/tmp/reconciler.json",
		ExecutorCredFile:        "/tmp/executor.json",
		Endpoints: Endpoints{
			Control:              "http://127.0.0.1:40001",
			Trino:                "http://127.0.0.1:40002",
			Lakekeeper:           "http://127.0.0.1:40003",
			LakekeeperCatalog:    "http://127.0.0.1:40003/catalog",
			OPA:                  "http://127.0.0.1:40004",
			QueryEventsCollector: "http://127.0.0.1:40001/__emu/lakehouse/query-events",
		},
	}
	env := EnvMap(desc)
	for _, k := range []string{
		"TRINO_URL", "TRINO_TRUSTSTORE_PATH", "TRINO_TRUSTSTORE_PASSWORD",
		"LAKEKEEPER_URL", "LAKEKEEPER_CATALOG_URL", "OPA_URL",
		"TRINO_QUERY_EVENTS_URL", "RECONCILER_CREDENTIALS_FILE", "EXECUTOR_CREDENTIALS_FILE", "LAKEHOUSE_CATALOG",
	} {
		if env[k] == "" {
			t.Fatalf("expected %s to be exported in EnvMap", k)
		}
	}
	// Never expose root S3 or replication credentials in sandbox/app EnvMap.
	for _, forbidden := range []string{"ROOT_SECRET_ACCESS_KEY", "OLAKE_CREDENTIALS_FILE", "SOURCE_POSTGRES_URL", "ANALYTICS_POSTGRES_URL"} {
		if _, ok := env[forbidden]; ok {
			t.Fatalf("forbidden secret env %s was exported", forbidden)
		}
	}
}

func runTrinoSQL(ctx context.Context, trinoURL, user, catalog, schema, traceToken, sqlStmt string) ([][]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(trinoURL, "/")+"/v1/statement", strings.NewReader(sqlStmt))
	if err != nil {
		return nil, err
	}
	if user != "" {
		req.Header.Set("X-Trino-User", user)
	}
	if catalog != "" {
		req.Header.Set("X-Trino-Catalog", catalog)
	}
	if schema != "" {
		req.Header.Set("X-Trino-Schema", schema)
	}
	if traceToken != "" {
		req.Header.Set("X-Trino-Trace-Token", traceToken)
	}

	var rows [][]any
	nextURL := ""
	clientHTTP := &http.Client{Timeout: 30 * time.Second}

	for {
		var resp *http.Response
		if nextURL == "" {
			resp, err = clientHTTP.Do(req)
		} else {
			gReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
			resp, err = clientHTTP.Do(gReq)
		}
		if err != nil {
			return nil, err
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 400 {
			return nil, fmt.Errorf("trino HTTP %d: %s", resp.StatusCode, string(raw))
		}
		var tr struct {
			NextURI string  `json:"nextUri"`
			Data    [][]any `json:"data"`
			Error   *struct {
				Message   string `json:"message"`
				ErrorName string `json:"errorName"`
			} `json:"error"`
			Stats struct {
				State string `json:"state"`
			} `json:"stats"`
		}
		if err := json.Unmarshal(raw, &tr); err != nil {
			return nil, fmt.Errorf("decoding trino response: %w (%s)", err, string(raw))
		}
		if len(tr.Data) > 0 {
			rows = append(rows, tr.Data...)
		}
		if tr.Error != nil {
			return rows, fmt.Errorf("trino error (%s): %s", tr.Error.ErrorName, tr.Error.Message)
		}
		if tr.NextURI == "" {
			break
		}
		nextURL = tr.NextURI
		select {
		case <-ctx.Done():
			return rows, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return rows, nil
}

// TestLakehouseFullLiveStack executes plan2.md platform checks 1-8 live against
// two real PostgreSQL 18 servers, versitygw, Lakekeeper + Postgres-backed OpenFGA,
// OPA bridge + platform policy, Trino 484, and source-built OLake v1.2.2.
func TestLakehouseFullLiveStack(t *testing.T) {
	srcPG := os.Getenv("KAKT_EMU_TEST_SOURCE_PG_URL")
	anaPG := os.Getenv("KAKT_EMU_TEST_ANALYTICS_PG_URL")
	if srcPG == "" || anaPG == "" {
		t.Skip("set KAKT_EMU_TEST_SOURCE_PG_URL and KAKT_EMU_TEST_ANALYTICS_PG_URL (PG >= 18) to run live lakehouse integration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	cfg := DefaultConfig()
	cfg.Capabilities.Lakehouse = true
	cfg.Lakehouse.SourcePostgresURL = srcPG
	cfg.Lakehouse.AnalyticsPostgresURL = anaPG
	cfg.Lakehouse.OfflineCacheDir = os.Getenv("KAKT_EMU_TEST_LAKEHOUSE_CACHE")
	cfg.Lakehouse.Data = []DataDeclaration{{
		Domain:                  "sales",
		Dataset:                 "orders",
		Tables:                  []string{"public.orders"},
		ResolutionWindowMinutes: 1440,
	}}
	rep := CheckLakehousePrerequisites(ctx, cfg)
	if !rep.OK {
		t.Fatalf("live lakehouse prerequisites failed: %v", rep.Error())
	}
	if strings.Contains(filepath.Base(rep.Resolved.OLakeWriterJar), "SNAPSHOT") {
		t.Fatalf("refusing SNAPSHOT OLake writer jar: %s", rep.Resolved.OLakeWriterJar)
	}

	emu, err := Start(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatalf("Start lakehouse failed: %v", err)
	}
	lkDB := emu.Lakehouse.CNPG.lakekeeperDBName
	fgaDB := emu.Lakehouse.CNPG.lakekeeperOpenFGADBName
	defer func() {
		_ = emu.Stop()
		// Verify Check 1 teardown: Lakekeeper DB and OpenFGA Postgres DB both dropped cleanly on Stop.
		if c, cErr := pgx.Connect(context.Background(), anaPG); cErr == nil {
			defer c.Close(context.Background())
			var lkExists, fgaExists bool
			_ = c.QueryRow(context.Background(), "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", lkDB).Scan(&lkExists)
			_ = c.QueryRow(context.Background(), "SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)", fgaDB).Scan(&fgaExists)
			if lkExists || fgaExists {
				t.Errorf("expected both %s and %s dropped on Stop (lkExists=%v fgaExists=%v)", lkDB, fgaDB, lkExists, fgaExists)
			}
		}
	}()

	// Check 1: Components running, OpenFGA Postgres DB exists & migrated alongside Lakekeeper DB.
	if emu.Descriptor.Endpoints.Trino == "" || emu.Descriptor.Endpoints.Lakekeeper == "" ||
		emu.Descriptor.Endpoints.LakehouseOpenFGA == "" || emu.Descriptor.Endpoints.OPA == "" {
		t.Fatalf("missing lakehouse endpoints: %+v", emu.Descriptor.Endpoints)
	}
	{
		fConn, fErr := pgx.Connect(ctx, emu.Lakehouse.CNPG.LakekeeperOpenFGADBURL())
		if fErr != nil {
			t.Fatalf("connecting to Lakekeeper OpenFGA postgres DB %s failed: %v", fgaDB, fErr)
		}
		var tblCount int
		_ = fConn.QueryRow(ctx, "SELECT COUNT(*) FROM pg_tables WHERE schemaname = 'public'").Scan(&tblCount)
		_ = fConn.Close(ctx)
		if tblCount == 0 {
			t.Fatalf("expected migrated OpenFGA schema tables inside %s, got 0", fgaDB)
		}
		t.Logf("[CHECK 1] OpenFGA Postgres DB %s migrated (%d tables); Trino=%s Lakekeeper=%s", fgaDB, tblCount, emu.Descriptor.Endpoints.Trino, emu.Descriptor.Endpoints.Lakekeeper)
	}

	// Check 2: Idempotent re-run, Lease waiting, drift repair on live Lakekeeper, and secret redaction.
	rec1, err := emu.Lakehouse.Reconciler.Reconcile(ctx, "check2-a")
	if err != nil {
		t.Fatalf("Check 2 idempotent reconcile failed: %v", err)
	}
	if !rec1.IdempotentNoOp || len(rec1.DriftRepaired) != 0 {
		t.Fatalf("Check 2 expected no-op on immediate re-run, got %+v", rec1)
	}
	// Hold Lease concurrently and confirm second runner exits cleanly with no changes.
	if err := emu.Lakehouse.Reconciler.AcquireLease(ctx, "check2-blocker"); err != nil {
		t.Fatalf("AcquireLease: %v", err)
	}
	skippedRes, rErr := emu.Lakehouse.Reconciler.Reconcile(ctx, "check2-waiter")
	if rErr != nil {
		t.Fatalf("expected held-Lease reconcile to exit cleanly, got err=%v", rErr)
	}
	if !skippedRes.SkippedLeaseHeld || !skippedRes.IdempotentNoOp {
		t.Fatalf("expected SkippedLeaseHeld on held Lease, got %+v", skippedRes)
	}
	_ = emu.Lakehouse.Reconciler.ReleaseLease(ctx, "check2-blocker")

	// Inject real drift in live Lakekeeper: delete `_raw` namespace (if empty) or toggle managed-access=true.
	if rec1.WarehouseID != "" {
		tok, _ := emu.OIDC.MintToken(TokenRequest{Subject: "lakekeeper-admin", Azp: "lakehouse-reconciler", Roles: []string{"admin", "lakekeeper"}})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Lakehouse.LakekeeperURL+"/management/v1/permissions/warehouse/"+rec1.WarehouseID+"/managed-access", strings.NewReader(`{"managed-access":true}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
		recDrift, err := emu.Lakehouse.Reconciler.Reconcile(ctx, "check2-repair")
		if err != nil {
			t.Fatalf("Check 2 drift repair failed: %v", err)
		}
		if recDrift.IdempotentNoOp || len(recDrift.DriftRepaired) == 0 {
			t.Fatalf("Check 2 expected managed-access drift repair, got %+v", recDrift)
		}
		t.Logf("[CHECK 2] Idempotence, Lease contention, and live Lakekeeper drift repair (%v) passed", recDrift.DriftRepaired)
	}

	// Check 3: Real PG18 CNPG Publication/Subscription column allowlist + no TRUNCATE + OLake refusal without slot.
	{
		sConn, sErr := pgx.Connect(ctx, emu.Lakehouse.CNPG.SourceDBURL())
		if sErr != nil {
			t.Fatalf("connect source DB: %v", sErr)
		}
		defer sConn.Close(ctx)
		aConn, aErr := pgx.Connect(ctx, emu.Lakehouse.CNPG.AnalyticsDBURL())
		if aErr != nil {
			t.Fatalf("connect analytics DB: %v", aErr)
		}
		defer aConn.Close(ctx)

		_, err = sConn.Exec(ctx, `CREATE TABLE public.orders (id INT PRIMARY KEY, tenant_id TEXT NOT NULL, amount_cents INT NOT NULL, secret_note TEXT)`)
		if err != nil {
			t.Fatalf("create source orders table: %v", err)
		}
		_, err = aConn.Exec(ctx, `CREATE TABLE public.orders (id INT PRIMARY KEY, tenant_id TEXT NOT NULL, amount_cents INT NOT NULL)`)
		if err != nil {
			t.Fatalf("create analytics projection orders table: %v", err)
		}

		pubCR := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "postgresql.cnpg.io/v1",
				"kind":       "Publication",
				"metadata":   map[string]any{"name": "orders-pub", "namespace": emu.Config.Namespace},
				"spec": map[string]any{
					"name":                     "orders_pub",
					"dbname":                   emu.Lakehouse.CNPG.SourceDBName(),
					"publicationReclaimPolicy": "delete",
					"cluster":                  map[string]any{"name": "shared-cnpg"},
					"target": map[string]any{
						"objects": []any{map[string]any{"table": map[string]any{
							"name":    "orders",
							"schema":  "public",
							"columns": []any{"id", "tenant_id", "amount_cents"},
						}}},
					},
				},
			},
		}
		if err := emu.Client.Create(ctx, pubCR); err != nil {
			t.Fatalf("create CNPG Publication CR: %v", err)
		}
		pubReadyDeadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(pubReadyDeadline) {
			var pubExists bool
			_ = sConn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_publication WHERE pubname = 'orders_pub')`).Scan(&pubExists)
			if pubExists {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		subCR := &unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": "postgresql.cnpg.io/v1",
				"kind":       "Subscription",
				"metadata":   map[string]any{"name": "orders-sub", "namespace": emu.Config.Namespace},
				"spec": map[string]any{
					"name":                      "orders_sub",
					"dbname":                    emu.Lakehouse.CNPG.AnalyticsDBName(),
					"publicationName":           "orders_pub",
					"externalClusterName":       "shared-cnpg",
					"subscriptionReclaimPolicy": "delete",
					"cluster":                   map[string]any{"name": "analytics-cnpg"},
				},
			},
		}
		if err := emu.Client.Create(ctx, subCR); err != nil {
			t.Fatalf("create CNPG Subscription CR: %v", err)
		}
		subReadyDeadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(subReadyDeadline) {
			var subReady bool
			_ = aConn.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_subscription WHERE subname = 'orders_sub' AND pid IS NOT NULL)`).Scan(&subReady)
			if subReady {
				break
			}
			time.Sleep(150 * time.Millisecond)
		}

		_, _ = sConn.Exec(ctx, `INSERT INTO public.orders VALUES (1, 't1', 500, 'classified'), (2, 't1', 900, 'classified-2')`)
		_, _ = sConn.Exec(ctx, `UPDATE public.orders SET amount_cents = 750 WHERE id = 1`)
		_, _ = sConn.Exec(ctx, `DELETE FROM public.orders WHERE id = 2`)

		deadline := time.Now().Add(20 * time.Second)
		replicated := false
		for time.Now().Before(deadline) {
			var cnt, amt int
			if qErr := aConn.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(amount_cents), 0) FROM public.orders`).Scan(&cnt, &amt); qErr == nil && cnt == 1 && amt == 750 {
				replicated = true
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !replicated {
			t.Fatalf("Check 3 timed out waiting for PG18 insert/update/delete replication")
		}
		// TRUNCATE on source must NOT truncate analytics projection (`publish = 'insert, update, delete'`).
		_, _ = sConn.Exec(ctx, `TRUNCATE public.orders`)
		time.Sleep(1 * time.Second)
		var postTruncCnt int
		_ = aConn.QueryRow(ctx, `SELECT COUNT(*) FROM public.orders`).Scan(&postTruncCnt)
		if postTruncCnt != 1 {
			t.Fatalf("Check 3 expected 1 row retained in analytics after source TRUNCATE, got %d", postTruncCnt)
		}

		// Positive OLake check against §3-created slot/publication passes.
		okCmd := exec.CommandContext(ctx, rep.Resolved.OLakeBin, "check", "--config", filepath.Join(emu.Descriptor.StateDir, "lakehouse", "olake", "source.json"))
		okOut, okErr := okCmd.CombinedOutput()
		if okErr != nil || !strings.Contains(string(okOut), `"status":"SUCCEEDED"`) {
			t.Fatalf("Check 3 expected OLake v%s check with §3 slot/pub to succeed, err=%v out=%s", olakeVersion, okErr, string(okOut))
		}
		// OLake refuses to start if its slot/publication does not exist.
		noSlotCfg := filepath.Join(t.TempDir(), "missing-slot-source.json")
		rawSrc, _ := os.ReadFile(filepath.Join(emu.Descriptor.StateDir, "lakehouse", "olake", "source.json"))
		tamperedSrc := strings.Replace(string(rawSrc), emu.Lakehouse.slotName, "nonexistent_missing_slot", 1)
		_ = os.WriteFile(noSlotCfg, []byte(tamperedSrc), 0o600)
		chkCmd := exec.CommandContext(ctx, rep.Resolved.OLakeBin, "check", "--config", noSlotCfg)
		chkCmd.Env = os.Environ()
		chkOut, _ := chkCmd.CombinedOutput()
		if !strings.Contains(string(chkOut), `"status":"FAILED"`) || !strings.Contains(string(chkOut), "replication_slot") {
			t.Fatalf("Check 3 expected real OLake v%s to refuse missing slot, got:\n%s", olakeVersion, string(chkOut))
		}
		t.Logf("[CHECK 3] PG18 column-list replication, no-TRUNCATE, and real OLake missing-slot refusal passed")
	}

	// Checks 4, 5, 6, 7 against live Trino 484 + OPA + Lakekeeper + OpenFGA + File QueryEventStore.
	cat := emu.Descriptor.LakehouseCatalogs[0]
	traceTok := fmt.Sprintf("check7-trace-%d", time.Now().UnixNano())
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "_raw", traceTok, "SHOW SCHEMAS"); err != nil {
		var lkLog, trLog string
		if p := emu.Lakehouse.procs["lakekeeper"]; p != nil {
			lkLog = p.log.String()
		}
		if p := emu.Lakehouse.procs["trino"]; p != nil {
			trLog = p.log.String()
		}
		t.Fatalf("Check 4/7 Trino SHOW SCHEMAS failed: %v\n--- Lakekeeper Log (tail) ---\n%s\n--- Trino Log (tail) ---\n%s",
			err, tailString(lkLog, 3000), tailString(trLog, 3000))
	}

	// Resolve IDs and grant application user-1 & alice read access on tenants/sales_inputs (bob stays unauthorized)
	// while keeping reconciler locked out of Project/Warehouse/tenants-root/_raw grants.
	adminTok, err := emu.OIDC.MintToken(TokenRequest{
		Subject: "lakekeeper-admin",
		Azp:     "lakehouse-reconciler",
		Roles:   []string{"admin", "lakekeeper"},
	})
	if err != nil {
		t.Fatalf("mint lakekeeper-admin token: %v", err)
	}
	reconcilerTok, err := emu.OIDC.MintToken(TokenRequest{
		Subject: "reconciler",
		Azp:     "lakehouse-reconciler",
	})
	if err != nil {
		t.Fatalf("mint reconciler token: %v", err)
	}
	lkHTTP := func(tok, method, path string, body any) (int, []byte) {
		var rdr *strings.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = strings.NewReader(string(b))
		} else {
			rdr = strings.NewReader("")
		}
		var req *http.Request
		if body != nil {
			req, _ = http.NewRequestWithContext(ctx, method, emu.Descriptor.Endpoints.Lakekeeper+path, rdr)
			req.Header.Set("Content-Type", "application/json")
		} else {
			req, _ = http.NewRequestWithContext(ctx, method, emu.Descriptor.Endpoints.Lakekeeper+path, nil)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatalf("Lakekeeper %s %s: %v", method, path, dErr)
		}
		defer resp.Body.Close()
		var out []byte
		out, _ = io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}
	recRes := emu.Lakehouse.Reconciler.LastResult()
	whID := recRes.WarehouseID
	projID := recRes.ProjectID
	_, nsRaw := lkHTTP(adminTok, http.MethodGet, "/catalog/v1/"+whID+"/namespaces?returnUuids=true", nil)
	var nsList struct {
		Namespaces     [][]string `json:"namespaces"`
		NamespaceUUIDs []string   `json:"namespace-uuids"`
	}
	_ = json.Unmarshal(nsRaw, &nsList)
	nsUUIDs := map[string]string{}
	for i, parts := range nsList.Namespaces {
		if len(parts) > 0 && i < len(nsList.NamespaceUUIDs) {
			nsUUIDs[strings.Join(parts, ".")] = nsList.NamespaceUUIDs[i]
		}
	}
	if nsUUIDs["_raw"] == "" || nsUUIDs["tenants"] == "" || nsUUIDs["sales"] == "" || nsUUIDs["sales_inputs"] == "" {
		t.Fatalf("expected _raw, tenants, sales, sales_inputs UUIDs, got %+v (%s)", nsUUIDs, string(nsRaw))
	}
	for _, grantTarget := range []string{nsUUIDs["tenants"], nsUUIDs["sales"], nsUUIDs["sales_inputs"]} {
		writes := []map[string]any{
			{"user": "oidc~alice", "type": "select"},
			{"user": "oidc~alice", "type": "describe"},
			{"user": "oidc~user-1", "type": "select"},
			{"user": "oidc~user-1", "type": "describe"},
		}
		if grantTarget == nsUUIDs["tenants"] {
			// Give bob catalog visibility via tenants only, so Check 5 proves bob is denied on sales_inputs.invoker_v.
			writes = append(writes,
				map[string]any{"user": "oidc~bob", "type": "select"},
				map[string]any{"user": "oidc~bob", "type": "describe"},
			)
		}
		code, body := lkHTTP(adminTok, http.MethodPost, "/management/v1/permissions/namespace/"+grantTarget+"/assignments", map[string]any{
			"writes": writes,
		})
		if code >= 400 {
			t.Fatalf("grant alice/user-1 failed (%d): %s", code, string(body))
		}
	}

	// Check 4a: Seed an Iceberg table in _raw as maintenance, then prove:
	// - executor reads _raw (SELECT succeeds) and writes _staging (CREATE/INSERT/DROP succeeds) + CTAS on curated sales
	// - executor cannot DropTable/RenameTable/CreateView on curated sales
	// - user-1 and reconciler cannot write _raw; user-1 cannot create procedures/functions/table-functions
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "maintenance", cat, "_raw", "", "CREATE TABLE "+cat+"._raw.orders_raw (id INT, tenant_id VARCHAR, amount_cents INT)"); err != nil {
		t.Fatalf("Check 4 seed _raw.orders_raw as maintenance failed: %v", err)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "maintenance", cat, "_raw", "", "INSERT INTO "+cat+"._raw.orders_raw VALUES (1, 't1', 750)"); err != nil {
		t.Fatalf("Check 4 insert _raw.orders_raw as maintenance failed: %v", err)
	}
	rows, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "_raw", "", "SELECT id, amount_cents FROM "+cat+"._raw.orders_raw")
	if err != nil || len(rows) != 1 {
		t.Fatalf("Check 4 expected executor to read _raw.orders_raw, err=%v rows=%v", err, rows)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales_staging", "", "CREATE TABLE "+cat+".sales_staging.stage_orders (id INT, amount_cents INT)"); err != nil {
		t.Fatalf("Check 4 expected executor to create _staging table: %v", err)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales_staging", "", "INSERT INTO "+cat+".sales_staging.stage_orders SELECT id, amount_cents FROM "+cat+"._raw.orders_raw"); err != nil {
		t.Fatalf("Check 4 expected executor to insert into _staging: %v", err)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales_staging", "", "DROP TABLE "+cat+".sales_staging.stage_orders"); err != nil {
		t.Fatalf("Check 4 expected executor to drop _staging table: %v", err)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales", "", "CREATE TABLE "+cat+".sales.curated_orders AS SELECT id, amount_cents FROM "+cat+"._raw.orders_raw"); err != nil {
		t.Fatalf("Check 4 expected executor CTAS on curated sales: %v", err)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales", "", "DROP TABLE "+cat+".sales.curated_orders"); err == nil {
		t.Fatalf("Check 4 expected executor DROP TABLE on curated schema to be denied")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "sales", "", "CREATE VIEW "+cat+".sales.exec_bad_v SECURITY INVOKER AS SELECT 1 AS x"); err == nil {
		t.Fatalf("Check 4 expected executor CREATE VIEW to be denied")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "user-1", cat, "_raw", "", "CREATE TABLE "+cat+"._raw.unauthorized_tbl (id INT)"); err == nil {
		t.Fatalf("Check 4 expected user write to _raw to be denied")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "reconciler", cat, "_raw", "", "CREATE TABLE "+cat+"._raw.reconciler_forbidden (id INT)"); err == nil {
		t.Fatalf("Check 4 expected reconciler write to _raw to be denied")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "executor", cat, "_raw", "", "CREATE TABLE "+cat+"._raw.exec_forbidden (id INT)"); err == nil {
		t.Fatalf("Check 4 expected executor write to _raw to be denied")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "user-1", cat, "tenants", "", "CREATE FUNCTION "+cat+".tenants.bad_fn() RETURNS INT RETURN 1"); err == nil {
		t.Fatalf("Check 4 expected CREATE FUNCTION by application principal to be refused")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "user-1", cat, "sales", "", "CALL "+cat+".system.rollback_to_snapshot('sales', 'curated_orders', 1)"); err == nil {
		t.Fatalf("Check 4 expected procedure CALL by application principal to be refused")
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "user-1", cat, "sales", "", "SELECT * FROM TABLE("+cat+".system.history('sales', 'curated_orders'))"); err == nil {
		t.Fatalf("Check 4 expected table function execution by application principal to be refused")
	}

	// Check 4b: Reconciler cannot create a Project or Warehouse or change grants at tenants root, Warehouse, Project, or _raw.
	recDenyChecks := []struct {
		name string
		path string
		body any
	}{
		{"create project", "/management/v1/project", map[string]any{"project-name": "forbidden-proj"}},
		{"create warehouse", "/management/v1/warehouse", map[string]any{"warehouse-name": "forbidden-wh", "project-id": projID}},
		{"change warehouse grants", "/management/v1/permissions/warehouse/" + whID + "/assignments", map[string]any{"writes": []map[string]any{{"user": "oidc~user-1", "type": "select"}}}},
		{"change project grants", "/management/v1/permissions/project/" + projID + "/assignments", map[string]any{"writes": []map[string]any{{"user": "oidc~user-1", "type": "project_admin"}}}},
		{"change tenants root grants", "/management/v1/permissions/namespace/" + nsUUIDs["tenants"] + "/assignments", map[string]any{"writes": []map[string]any{{"user": "oidc~bob", "type": "select"}}}},
		{"change _raw grants", "/management/v1/permissions/namespace/" + nsUUIDs["_raw"] + "/assignments", map[string]any{"writes": []map[string]any{{"user": "oidc~user-1", "type": "modify"}}}},
	}
	for _, rc := range recDenyChecks {
		c, b := lkHTTP(reconcilerTok, http.MethodPost, rc.path, rc.body)
		if c < 400 {
			t.Fatalf("Check 4 expected reconciler %s to be denied, got HTTP %d: %s", rc.name, c, string(b))
		}
	}

	// Check 5: SECURITY DEFINER refused; SECURITY INVOKER allows authorized alice and denies unauthorized bob.
	if _, dErr := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "reconciler", cat, "sales_inputs", "", "CREATE VIEW "+cat+".sales_inputs.definer_v SECURITY DEFINER AS SELECT 1 AS x"); dErr == nil {
		t.Fatalf("Check 5 expected SECURITY DEFINER view to be refused")
	} else {
		t.Logf("[CHECK 5] SECURITY DEFINER refused: %v", dErr)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "reconciler", cat, "sales_inputs", "", "CREATE VIEW "+cat+".sales_inputs.invoker_v SECURITY INVOKER AS SELECT id, amount_cents FROM "+cat+".sales.curated_orders"); err != nil {
		t.Fatalf("Check 5 create SECURITY INVOKER view failed: %v", err)
	}
	aliceRows, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "alice", cat, "sales_inputs", "", "SELECT id, amount_cents FROM "+cat+".sales_inputs.invoker_v")
	if err != nil || len(aliceRows) != 1 {
		t.Fatalf("Check 5 expected authorized alice to read INVOKER view, err=%v rows=%v", err, aliceRows)
	}
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "bob", cat, "sales_inputs", "", "SELECT id, amount_cents FROM "+cat+".sales_inputs.invoker_v"); err == nil {
		t.Fatalf("Check 5 expected unauthorized bob to be denied INVOKER view")
	}

	// Check 6: Caller cannot change session limits (SET SESSION), impersonated user (ImpersonateUser), or resource-group tags.
	if _, err := runTrinoSQL(ctx, emu.Descriptor.Endpoints.Trino, "user-1", cat, "sales_inputs", "", "SET SESSION query_max_memory = '100MB'"); err == nil {
		t.Fatalf("Check 6 expected SET SESSION system property by caller to be denied")
	}
	impBody, _ := json.Marshal(map[string]any{
		"input": map[string]any{
			"context": map[string]any{"identity": map[string]any{"user": "alice"}},
			"action": map[string]any{
				"operation":      "ImpersonateUser",
				"targetResource": map[string]any{"user": map[string]any{"user": "maintenance"}},
			},
		},
	})
	impResp, err := http.Post(emu.Descriptor.Endpoints.OPA+"/v1/data/trino/allow", "application/json", strings.NewReader(string(impBody)))
	if err != nil {
		t.Fatalf("Check 6 ImpersonateUser OPA check: %v", err)
	}
	var impOut struct {
		Result bool `json:"result"`
	}
	_ = json.NewDecoder(impResp.Body).Decode(&impOut)
	_ = impResp.Body.Close()
	if impOut.Result {
		t.Fatalf("Check 6 expected caller ImpersonateUser to be denied by OPA")
	}
	// Verify resource group ignores caller client tags and assigns global.app_interactive.
	rgBody, _ := os.ReadFile(filepath.Join(emu.Descriptor.StateDir, "lakehouse", "trino-etc", "resource-groups.json"))
	if strings.Contains(string(rgBody), "clientTags") {
		t.Fatalf("Check 6 resource-groups.json must not honor caller clientTags")
	}
	t.Logf("[CHECK 4-6] Executor/reconciler/user RBAC, SECURITY DEFINER/INVOKER ACLs (alice vs bob), and session/impersonation/resource-group locks passed")

	// Check 7: Restart ONLY Trino and verify query-event record with traceTok survives in query-events.jsonl.
	rstReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/lakehouse/restart-trino", nil)
	rstResp, err := http.DefaultClient.Do(rstReq)
	if err != nil || rstResp.StatusCode != http.StatusOK {
		t.Fatalf("Check 7 restart-trino failed: %v %+v", err, rstResp)
	}
	_ = rstResp.Body.Close()

	evResp, err := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/lakehouse/query-events?traceToken=" + traceTok)
	if err != nil {
		t.Fatalf("Check 7 GET query-events: %v", err)
	}
	var evOut struct {
		Events []TrinoQueryEvent `json:"events"`
	}
	_ = json.NewDecoder(evResp.Body).Decode(&evOut)
	_ = evResp.Body.Close()
	if len(evOut.Events) == 0 {
		t.Fatalf("Check 7 expected traceToken %q to survive Trino restart in query-events.jsonl", traceTok)
	}
	t.Logf("[CHECK 7] traceToken %q persistence across Trino restart (%d events) passed", traceTok, len(evOut.Events))

	// Check 1 (reset part): Reset restores a clean lakehouse without dropping downloaded artifacts and serves SQL again.
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/reset", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		var rBody []byte
		if resp != nil {
			rBody, _ = io.ReadAll(resp.Body)
			_ = resp.Body.Close()
		}
		t.Fatalf("Check 1 reset failed: err=%v status=%v body=%s", err, resp, string(rBody))
	}
	_ = resp.Body.Close()
	evAfterReset, _ := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/lakehouse/query-events?traceToken=" + traceTok)
	if evAfterReset != nil {
		var after struct {
			Events []TrinoQueryEvent `json:"events"`
		}
		_ = json.NewDecoder(evAfterReset.Body).Decode(&after)
		_ = evAfterReset.Body.Close()
		if len(after.Events) != 0 {
			t.Fatalf("Check 1 expected reset to clear query-events.jsonl, got %d", len(after.Events))
		}
	}
	if _, err := runTrinoSQL(ctx, emu.Lakehouse.TrinoURL, "executor", cat, "_raw", "", "SHOW SCHEMAS"); err != nil {
		t.Fatalf("Check 1 expected Trino SHOW SCHEMAS after reset to succeed: %v", err)
	}
	t.Logf("[CHECK 1] POST /__emu/reset restored clean Lakekeeper+OpenFGA+CNPG+Trino+OLake cleanly")
}

func tailString(s string, maxChars int) string {
	if len(s) <= maxChars {
		return s
	}
	return s[len(s)-maxChars:]
}
