package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	cnpgv1 "github.com/cloudnative-pg/cloudnative-pg/api/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kamarkat/kamarkat/operators/hub-operator/internal/openbao"
	"github.com/kamarkat/kamarkat/operators/hub-operator/internal/secrets"
)

func TestDeclaredDatabasesAndRecordProvisionedDatabases(t *testing.T) {
	scheme := runtime.NewScheme()
	gvk := schema.GroupVersionKind{Group: "nutgraf.in", Version: "v1alpha1", Kind: "AINativeSaaS"}
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(gvk)
	xr.SetName("acme-shop")
	_ = unstructured.SetNestedSlice(xr.Object, []interface{}{
		map[string]interface{}{"key": "main"},
		map[string]interface{}{"key": "authz"},
	}, "spec", "databases")
	_ = unstructured.SetNestedStringSlice(xr.Object, []string{"main"}, "status", "provisionedDatabases")

	got := declaredDatabases(xr)
	if len(got) != 2 {
		t.Fatalf("declaredDatabases len=%d; want 2", len(got))
	}
	if !got[0].PreviouslyProvisioned || got[0].Key != "main" {
		t.Fatalf("got[0]=%+v; want main PreviouslyProvisioned=true", got[0])
	}
	if got[1].PreviouslyProvisioned || got[1].Key != "authz" {
		t.Fatalf("got[1]=%+v; want authz PreviouslyProvisioned=false", got[1])
	}

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(xr).WithStatusSubresource(xr).Build()
	r := &AINativeSaaSReconciler{Client: cli}
	if err := r.recordProvisionedDatabases(context.Background(), xr, []string{"main", "authz"}); err != nil {
		t.Fatalf("recordProvisionedDatabases failed: %v", err)
	}
	updated := &unstructured.Unstructured{}
	updated.SetGroupVersionKind(gvk)
	if err := cli.Get(context.Background(), ctrlclient.ObjectKeyFromObject(xr), updated); err != nil {
		t.Fatal(err)
	}
	prov, _, _ := unstructured.NestedStringSlice(updated.Object, "status", "provisionedDatabases")
	if len(prov) != 2 || prov[0] != "authz" || prov[1] != "main" {
		t.Fatalf("status.provisionedDatabases=%v; want [authz main]", prov)
	}
}

type fakeDBSecretStore struct {
	mu      sync.Mutex
	secrets map[string]map[string]string
	genSeq  int
}

func newFakeDBSecretStore() *fakeDBSecretStore {
	return &fakeDBSecretStore{secrets: map[string]map[string]string{}}
}

func (f *fakeDBSecretStore) EnsureTenantFolderAndCredentials(
	ctx context.Context, clusterName, tenantId, appId string,
	databases []secrets.TenantDatabaseSpec, oauthClients []secrets.OAuthClient,
	cacheEnabled, cacheIsFirstTime, gatewayEnabled, privateImages bool,
) (*secrets.EnsureTenantCredentialsResult, error) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, "/v1/")
		switch {
		case strings.HasSuffix(p, "/generate"):
			f.genSeq++
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"password": "pw-" + string(rune('a'+f.genSeq))}})
		case strings.HasPrefix(p, "kv/data/") && r.Method == http.MethodGet:
			k := strings.TrimPrefix(p, "kv/data/")
			d, ok := f.secrets[k]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"data": d, "metadata": map[string]any{"version": 1}}})
		case strings.HasPrefix(p, "kv/data/"):
			k := strings.TrimPrefix(p, "kv/data/")
			var body struct {
				Data map[string]string `json:"data"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.secrets[k] = body.Data
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := secrets.NewStore(openbao.NewWithClient(srv.URL, srv.Client(), "tok"))
	return s.EnsureTenantFolderAndCredentials(ctx, clusterName, tenantId, appId, databases, oauthClients, cacheEnabled, cacheIsFirstTime, gatewayEnabled, privateImages)
}

func (f *fakeDBSecretStore) GetSecret(context.Context, string, string) (string, error) {
	return "", nil
}
func (f *fakeDBSecretStore) SecretExists(context.Context, string, string) (bool, error) {
	return false, nil
}
func (f *fakeDBSecretStore) CreateSecret(context.Context, string, string, string) error { return nil }
func (f *fakeDBSecretStore) UpdateSecret(context.Context, string, string, string) error { return nil }
func (f *fakeDBSecretStore) DeleteSecret(context.Context, string, string) error         { return nil }
func (f *fakeDBSecretStore) EnsureTenantAuth(context.Context, string, string, string, string) error {
	return nil
}
func (f *fakeDBSecretStore) RemoveTenantAuth(context.Context, string, string, string) error {
	return nil
}
func (f *fakeDBSecretStore) HexKey(context.Context, int) (string, error)                 { return "deadbeef", nil }
func (f *fakeDBSecretStore) GenerationAllowed(context.Context) error                     { return nil }
func (f *fakeDBSecretStore) EnsureAnalytics(context.Context, string, string, bool) error { return nil }

func TestAINativeSaaSReconcileDatabasesAndMissingPasswordError(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = cnpgv1.AddToScheme(scheme)
	gvk := schema.GroupVersionKind{Group: "nutgraf.in", Version: "v1alpha1", Kind: "AINativeSaaS"}
	xr := &unstructured.Unstructured{}
	xr.SetGroupVersionKind(gvk)
	xr.SetName("acme-shop")
	xr.SetUID(types.UID("uid-1"))
	xr.SetFinalizers([]string{openBaoFinalizer})
	_ = unstructured.SetNestedField(xr.Object, "acme", "spec", "tenantId")
	_ = unstructured.SetNestedField(xr.Object, "shop", "spec", "appId")
	_ = unstructured.SetNestedField(xr.Object, "c1", "spec", "clusterName")
	_ = unstructured.SetNestedSlice(xr.Object, []interface{}{
		map[string]interface{}{"key": "main"},
		map[string]interface{}{"key": "authz"},
	}, "spec", "databases")

	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(xr).WithStatusSubresource(xr).Build()
	store := newFakeDBSecretStore()
	r := &AINativeSaaSReconciler{Client: cli, Store: store}

	req := ctrl.Request{NamespacedName: types.NamespacedName{Name: "acme-shop"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatalf("first Reconcile failed: %v", err)
	}
	scope := store.secrets[openbao.TenantScope("c1", "shop")]
	if scope["main-db-password"] == "" || scope["authz-db-password"] == "" || scope["main-db-password"] == scope["authz-db-password"] {
		t.Fatalf("expected distinct main-db-password and authz-db-password in %v", scope)
	}

	// Simulate authz password lost after provisioning -> Reconcile must stop with error.
	delete(scope, "authz-db-password")
	if _, err := r.Reconcile(context.Background(), req); err == nil || !strings.Contains(err.Error(), "authz-db-password") {
		t.Fatalf("expected Reconcile error naming authz-db-password when missing, got %v", err)
	}
}
