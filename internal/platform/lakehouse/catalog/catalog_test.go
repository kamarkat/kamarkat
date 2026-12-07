package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type fakePrefixDeleter struct {
	mu      sync.Mutex
	deleted []string
	err     error
}

func (f *fakePrefixDeleter) DeletePrefix(_ context.Context, bucket, prefix string) error {
	if f.err != nil {
		return f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deleted = append(f.deleted, bucket+"/"+prefix)
	return nil
}

type mockLakekeeper struct {
	mu            sync.Mutex
	bootstrapped  bool
	projects      map[string]string // name -> id
	warehouses    map[string]*mockWH
	assignments   map[string]map[string]bool // path -> user|type
	deleteProfile map[string]any
	calls         []string
	failNext      string
}

type mockWH struct {
	id            string
	projectID     string
	name          string
	managedAccess bool
	protected     bool
	active        bool
	deleteProfile map[string]any
	namespaces    map[string]string   // name -> uuid
	tables        map[string][]string // ns -> tables
	views         map[string][]string // ns -> views
}

func newMockLakekeeper() *mockLakekeeper {
	return &mockLakekeeper{
		projects:    map[string]string{},
		warehouses:  map[string]*mockWH{},
		assignments: map[string]map[string]bool{},
	}
}

func (m *mockLakekeeper) server(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.calls = append(m.calls, r.Method+" "+r.URL.Path)

		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}

		if m.failNext != "" && strings.Contains(r.URL.Path, m.failNext) {
			http.Error(w, "upstream failure secret=ak-secret token=tok-leak", http.StatusInternalServerError)
			return
		}

		writeJSON := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			if v != nil {
				_ = json.NewEncoder(w).Encode(v)
			}
		}

		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/management/v1/info":
			writeJSON(http.StatusOK, map[string]any{"bootstrapped": m.bootstrapped})
		case r.Method == http.MethodPost && p == "/management/v1/bootstrap":
			m.bootstrapped = true
			writeJSON(http.StatusNoContent, nil)
		case r.Method == http.MethodGet && p == "/management/v1/project-list":
			var out []map[string]any
			for name, id := range m.projects {
				out = append(out, map[string]any{"project-id": id, "project-name": name})
			}
			writeJSON(http.StatusOK, map[string]any{"projects": out})
		case r.Method == http.MethodPost && p == "/management/v1/project":
			name := body["project-name"].(string)
			id := "proj-" + name
			m.projects[name] = id
			writeJSON(http.StatusCreated, map[string]any{"project-id": id})
		case r.Method == http.MethodDelete && p == "/management/v1/project":
			pid := r.Header.Get("x-project-id")
			for k, v := range m.projects {
				if v == pid {
					delete(m.projects, k)
				}
			}
			writeJSON(http.StatusNoContent, nil)
		case r.Method == http.MethodGet && p == "/management/v1/warehouse":
			pid := r.Header.Get("x-project-id")
			var out []map[string]any
			for _, wh := range m.warehouses {
				if pid == "" || wh.projectID == pid {
					out = append(out, map[string]any{
						"warehouse-id":   wh.id,
						"name":           wh.name,
						"delete-profile": wh.deleteProfile,
					})
				}
			}
			writeJSON(http.StatusOK, map[string]any{"warehouses": out})
		case r.Method == http.MethodPost && p == "/management/v1/warehouse":
			name := body["warehouse-name"].(string)
			pid := body["project-id"].(string)
			id := "wh-" + name
			dp, _ := body["delete-profile"].(map[string]any)
			m.deleteProfile = dp
			m.warehouses[id] = &mockWH{
				id:            id,
				projectID:     pid,
				name:          name,
				active:        true,
				deleteProfile: dp,
				namespaces:    map[string]string{},
				tables:        map[string][]string{},
				views:         map[string][]string{},
			}
			writeJSON(http.StatusCreated, map[string]any{"warehouse-id": id})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/delete-profile"):
			whID := strings.Split(strings.TrimPrefix(p, "/management/v1/warehouse/"), "/")[0]
			if wh := m.warehouses[whID]; wh != nil {
				wh.deleteProfile, _ = body["delete-profile"].(map[string]any)
			}
			writeJSON(http.StatusOK, map[string]any{})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/protection"):
			whID := strings.Split(strings.TrimPrefix(p, "/management/v1/warehouse/"), "/")[0]
			if wh := m.warehouses[whID]; wh != nil {
				wh.protected, _ = body["protected"].(bool)
			}
			writeJSON(http.StatusOK, map[string]any{})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/deactivate"):
			whID := strings.Split(strings.TrimPrefix(p, "/management/v1/warehouse/"), "/")[0]
			if wh := m.warehouses[whID]; wh != nil {
				wh.active = false
			}
			writeJSON(http.StatusOK, map[string]any{})
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/management/v1/warehouse/"):
			whID := strings.TrimPrefix(p, "/management/v1/warehouse/")
			delete(m.warehouses, whID)
			writeJSON(http.StatusNoContent, nil)
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/management/v1/permissions/warehouse/") && !strings.Contains(p, "/assignments"):
			whID := strings.TrimPrefix(p, "/management/v1/permissions/warehouse/")
			ma := false
			if wh := m.warehouses[whID]; wh != nil {
				ma = wh.managedAccess
			}
			writeJSON(http.StatusOK, map[string]any{"managed-access": ma})
		case r.Method == http.MethodPost && strings.HasSuffix(p, "/managed-access"):
			whID := strings.Split(strings.TrimPrefix(p, "/management/v1/permissions/warehouse/"), "/")[0]
			if wh := m.warehouses[whID]; wh != nil {
				wh.managedAccess, _ = body["managed-access"].(bool)
			}
			writeJSON(http.StatusNoContent, nil)
		case strings.HasSuffix(p, "/assignments"):
			cur := m.assignments[p]
			if cur == nil {
				cur = map[string]bool{}
				m.assignments[p] = cur
			}
			if r.Method == http.MethodGet {
				var out []map[string]any
				for key := range cur {
					u, typ, _ := strings.Cut(key, "|")
					out = append(out, map[string]any{"user": u, "type": typ})
				}
				writeJSON(http.StatusOK, map[string]any{"assignments": out})
			} else {
				if writes, ok := body["writes"].([]any); ok {
					for _, raw := range writes {
						wmap := raw.(map[string]any)
						cur[wmap["user"].(string)+"|"+wmap["type"].(string)] = true
					}
				}
				if dels, ok := body["deletes"].([]any); ok {
					for _, raw := range dels {
						dmap := raw.(map[string]any)
						delete(cur, dmap["user"].(string)+"|"+dmap["type"].(string))
					}
				}
				writeJSON(http.StatusNoContent, nil)
			}
		case strings.HasPrefix(p, "/catalog/v1/"):
			rest := strings.TrimPrefix(p, "/catalog/v1/")
			parts := strings.Split(rest, "/")
			wh := m.warehouses[parts[0]]
			if wh == nil {
				http.NotFound(w, r)
				return
			}
			nsKey := func(raw string) string {
				return strings.ReplaceAll(raw, "\x1f", ".")
			}
			switch {
			case len(parts) == 2 && parts[1] == "namespaces" && r.Method == http.MethodGet:
				parent := nsKey(r.URL.Query().Get("parent"))
				var nsList [][]string
				var uuids []string
				for name, uid := range wh.namespaces {
					if parent == "" {
						if strings.Contains(name, ".") {
							continue
						}
					} else {
						if !strings.HasPrefix(name, parent+".") || strings.Contains(strings.TrimPrefix(name, parent+"."), ".") {
							continue
						}
					}
					nsList = append(nsList, strings.Split(name, "."))
					uuids = append(uuids, uid)
				}
				writeJSON(http.StatusOK, map[string]any{"namespaces": nsList, "namespace-uuids": uuids})
			case len(parts) == 2 && parts[1] == "namespaces" && r.Method == http.MethodPost:
				rawNS := body["namespace"].([]any)
				var strs []string
				for _, x := range rawNS {
					strs = append(strs, x.(string))
				}
				name := strings.Join(strs, ".")
				uid := "ns-" + wh.id + "-" + name
				wh.namespaces[name] = uid
				writeJSON(http.StatusOK, map[string]any{"properties": map[string]string{"namespace_id": uid}})
			case len(parts) == 3 && parts[1] == "namespaces" && r.Method == http.MethodDelete:
				delete(wh.namespaces, nsKey(parts[2]))
				writeJSON(http.StatusNoContent, nil)
			case len(parts) == 4 && parts[1] == "namespaces" && parts[3] == "views" && r.Method == http.MethodGet:
				var ids []map[string]any
				for _, v := range wh.views[nsKey(parts[2])] {
					ids = append(ids, map[string]any{"name": v})
				}
				writeJSON(http.StatusOK, map[string]any{"identifiers": ids})
			case len(parts) == 5 && parts[1] == "namespaces" && parts[3] == "views" && r.Method == http.MethodDelete:
				ns := nsKey(parts[2])
				target := parts[4]
				var kept []string
				for _, v := range wh.views[ns] {
					if v != target {
						kept = append(kept, v)
					}
				}
				wh.views[ns] = kept
				writeJSON(http.StatusNoContent, nil)
			case len(parts) == 4 && parts[1] == "namespaces" && parts[3] == "tables" && r.Method == http.MethodGet:
				var ids []map[string]any
				for _, tbl := range wh.tables[nsKey(parts[2])] {
					ids = append(ids, map[string]any{"name": tbl})
				}
				writeJSON(http.StatusOK, map[string]any{"identifiers": ids})
			case len(parts) == 5 && parts[1] == "namespaces" && parts[3] == "tables" && r.Method == http.MethodDelete:
				ns := nsKey(parts[2])
				target := parts[4]
				var kept []string
				for _, tbl := range wh.tables[ns] {
					if tbl != target {
						kept = append(kept, tbl)
					}
				}
				wh.tables[ns] = kept
				writeJSON(http.StatusNoContent, nil)
			default:
				http.NotFound(w, r)
			}
		default:
			writeJSON(http.StatusOK, map[string]any{})
		}
	}))
}

func testCatalogConfig(urlStr string, deleter PrefixDeleter, events *[]string) Config {
	return Config{
		LakekeeperURL:               urlStr,
		TokenProvider:               func(context.Context) (string, error) { return "tok-secret-value", nil },
		ProjectName:                 "acme_waypoint",
		WarehouseName:               "acme_waypoint_dev1",
		StoragePrefix:               "acme/waypoint/",
		S3Endpoint:                  "https://s3.local",
		S3Region:                    "local",
		S3AccessKey:                 "ak-secret",
		S3SecretKey:                 "sk-super-secret",
		Bucket:                      "dev1-lakehouse",
		SoftDeleteExpirationSeconds: DefaultSoftDeleteExpirationSeconds,
		Principals: Principals{
			Reconciler:  "oidc~wp-reconciler",
			Executor:    "oidc~wp-executor",
			OLake:       "oidc~wp-olake-dev1",
			Maintenance: "oidc~dev1-maint",
		},
		PrefixDeleter: deleter,
		ExtraSecrets:  []string{"tok-secret-value"},
		OnEvent: func(target, msg string) {
			if events != nil {
				*events = append(*events, target+": "+msg)
			}
		},
	}
}

func TestNewRequiresDeclaredPrincipalsAndFields(t *testing.T) {
	base := testCatalogConfig("http://lk.local", nil, nil)
	base.Principals.Executor = ""
	if _, err := New(base); err == nil || !strings.Contains(err.Error(), "principals.executor") {
		t.Fatalf("expected missing principals.executor error, got %v", err)
	}

	base = testCatalogConfig("http://lk.local", nil, nil)
	base.SoftDeleteExpirationSeconds = 0
	if _, err := New(base); err == nil || !strings.Contains(err.Error(), "softDeleteExpirationSeconds") {
		t.Fatalf("expected missing softDeleteExpirationSeconds error, got %v", err)
	}
}

func TestCatalogReconcileSoftDeleteGrantsDriftDeactivateAndPurge(t *testing.T) {
	ctx := context.Background()
	lk := newMockLakekeeper()
	srv := lk.server(t)
	defer srv.Close()

	deleter := &fakePrefixDeleter{}
	var events []string
	rec, err := New(testCatalogConfig(srv.URL, deleter, &events))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// 1. Initial converge uses soft deletion and declared principals on Project/Warehouse/_raw/tenants only.
	res1, err := rec.Reconcile(ctx)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if res1.IdempotentNoOp || res1.DeleteProfile != "soft" || !reflect.DeepEqual(res1.Namespaces, []string{"_raw", "tenants"}) {
		t.Fatalf("unexpected initial result: %+v", res1)
	}
	if lk.deleteProfile["type"] != "soft" || lk.deleteProfile["expiration-seconds"] != float64(DefaultSoftDeleteExpirationSeconds) {
		t.Fatalf("expected soft delete-profile, got %+v", lk.deleteProfile)
	}

	// Verify baseline grants went strictly to declared principals on the 4 platform-owned scopes.
	lk.mu.Lock()
	projAssign := lk.assignments["/management/v1/permissions/project/"+res1.ProjectID+"/assignments"]
	whAssign := lk.assignments["/management/v1/permissions/warehouse/"+res1.WarehouseID+"/assignments"]
	rawAssign := lk.assignments["/management/v1/permissions/namespace/ns-"+res1.WarehouseID+"-_raw/assignments"]
	tenAssign := lk.assignments["/management/v1/permissions/namespace/ns-"+res1.WarehouseID+"-tenants/assignments"]
	lk.mu.Unlock()
	if !projAssign["oidc~wp-reconciler|role_creator"] ||
		!whAssign["oidc~dev1-maint|select"] ||
		!rawAssign["oidc~wp-olake-dev1|create"] ||
		!rawAssign["oidc~wp-executor|select"] ||
		!rawAssign["oidc~wp-reconciler|describe"] ||
		!tenAssign["oidc~wp-reconciler|create"] ||
		!tenAssign["oidc~wp-executor|select"] {
		t.Fatalf("missing expected baseline grants: proj=%v wh=%v raw=%v ten=%v", projAssign, whAssign, rawAssign, tenAssign)
	}

	// 2. Second pass is idempotent no-op.
	res2, err := rec.Reconcile(ctx)
	if err != nil || !res2.IdempotentNoOp || len(res2.DriftRepaired) != 0 {
		t.Fatalf("expected idempotent no-op, got err=%v res=%+v", err, res2)
	}

	// 3. Inject Managed Access + hard delete profile drift + missing grant; verify repair.
	lk.mu.Lock()
	wh := lk.warehouses[res1.WarehouseID]
	wh.managedAccess = true
	wh.deleteProfile = map[string]any{"type": "hard"}
	delete(tenAssign, "oidc~wp-reconciler|create")
	lk.mu.Unlock()

	res3, err := rec.Reconcile(ctx)
	if err != nil {
		t.Fatalf("drift reconcile: %v", err)
	}
	if res3.IdempotentNoOp || len(res3.DriftRepaired) != 3 {
		t.Fatalf("expected 3 drift repairs (managed-access, delete-profile, grant), got %+v", res3)
	}

	// 4. Deactivate protects warehouse, sets inactive, and revokes reconciler + executor grants.
	deact, err := rec.Deactivate(ctx)
	if err != nil {
		t.Fatalf("Deactivate: %v", err)
	}
	if !deact.Protected || !deact.Deactivated || len(deact.RevokedTargets) != 3 {
		t.Fatalf("unexpected Deactivate result: %+v", deact)
	}
	lk.mu.Lock()
	if projAssign["oidc~wp-reconciler|role_creator"] || tenAssign["oidc~wp-reconciler|create"] || tenAssign["oidc~wp-executor|select"] {
		t.Fatalf("expected reconciler/executor grants revoked on deactivate")
	}
	// Seed a table & second warehouse to prove Project is kept until last warehouse is purged.
	wh.tables["_raw"] = []string{"orders"}
	wh.views["tenants"] = []string{"summary"}
	lk.warehouses["wh-other"] = &mockWH{
		id: "wh-other", projectID: res1.ProjectID, name: "acme_waypoint_dev2",
		namespaces: map[string]string{}, tables: map[string][]string{}, views: map[string][]string{},
	}
	lk.mu.Unlock()

	// 5. Purge first warehouse: drops views & tables, deletes warehouse & prefix, KEEPS Project.
	purge1, err := rec.Purge(ctx)
	if err != nil {
		t.Fatalf("Purge(1): %v", err)
	}
	if !purge1.WarehouseDeleted || !purge1.PrefixDeleted || purge1.ProjectDeleted {
		t.Fatalf("expected project kept when sibling warehouse remains: %+v", purge1)
	}
	if len(purge1.DroppedTables) != 1 || len(purge1.DroppedViews) != 1 {
		t.Fatalf("expected table & view dropped before warehouse delete: %+v", purge1)
	}

	// 6. Purge last warehouse: Project is deleted only now.
	cfg2 := testCatalogConfig(srv.URL, deleter, nil)
	cfg2.WarehouseName = "acme_waypoint_dev2"
	rec2, _ := New(cfg2)
	purge2, err := rec2.Purge(ctx)
	if err != nil {
		t.Fatalf("Purge(2): %v", err)
	}
	if !purge2.WarehouseDeleted || !purge2.PrefixDeleted || !purge2.ProjectDeleted {
		t.Fatalf("expected final warehouse purge to delete Project too: %+v", purge2)
	}
}

func TestCatalogRedactionAndOrphanSuspensionMark(t *testing.T) {
	ctx := context.Background()
	lk := newMockLakekeeper()
	srv := lk.server(t)
	defer srv.Close()

	lk.failNext = "/management/v1/project"
	var events []string
	rec, err := New(testCatalogConfig(srv.URL, &fakePrefixDeleter{}, &events))
	if err != nil {
		t.Fatal(err)
	}
	_, err = rec.Reconcile(ctx)
	if err == nil {
		t.Fatal("expected error from failing project call")
	}
	if strings.Contains(err.Error(), "ak-secret") || strings.Contains(err.Error(), "tok-leak") || strings.Contains(err.Error(), "sk-super-secret") {
		t.Fatalf("error leaked sensitive value: %v", err)
	}

	// Orphan suspension mark lifecycle: suspend on restore, refuse maintenance, keep on failed compare, clear on success.
	store := NewMemoryOrphanStore()
	if err := SuspendOrphanRemovalForAll(ctx, store, []string{"wh-1", "wh-2"}, "lakekeeper-db restored"); err != nil {
		t.Fatal(err)
	}
	if err := AssertOrphanRemovalAllowed(ctx, store, "wh-1"); err == nil {
		t.Fatal("expected orphan removal to be refused while suspended")
	}
	if err := CompleteCatalogComparison(ctx, store, "wh-1", func(context.Context, string) error {
		return errors.New("storage list failed")
	}); err == nil {
		t.Fatal("expected comparison failure error")
	}
	if err := AssertOrphanRemovalAllowed(ctx, store, "wh-1"); err == nil {
		t.Fatal("mark must remain suspended after failed comparison")
	}
	if err := CompleteCatalogComparison(ctx, store, "wh-1", func(context.Context, string) error { return nil }); err != nil {
		t.Fatalf("CompleteCatalogComparison: %v", err)
	}
	if err := AssertOrphanRemovalAllowed(ctx, store, "wh-1"); err != nil {
		t.Fatalf("expected wh-1 allowed after comparison completed: %v", err)
	}
	if err := AssertOrphanRemovalAllowed(ctx, store, "wh-2"); err == nil {
		t.Fatal("expected wh-2 to remain suspended independently of wh-1")
	}
}
