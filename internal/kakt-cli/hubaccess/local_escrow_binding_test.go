package hubaccess

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

func TestLocalEscrowBindingMatchesAcrossWorkstationAndPod(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "v1",
			"kind":       "NodeList",
			"items": []map[string]any{
				{
					"metadata": map[string]any{"name": "kamarkat-local-dev1-control-plane"},
					"spec":     map[string]any{"providerID": "kind://docker/kamarkat-local-dev1-control-plane"},
				},
			},
		})
	}))
	t.Cleanup(srv.Close)

	kc := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + srv.URL +
		"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user:\n    token: dummy\n"
	if err := os.WriteFile(kc, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	sharedDir := filepath.Join(t.TempDir(), "escrow")
	t.Setenv("KUBECONFIG", kc)
	t.Setenv("KAKT_IDENTITY", "")

	coords := Coordinates{
		Identity: Identity{
			BoxID:       "dev1-123456",
			ClusterName: "dev1-mgmt-123456",
		},
		Provider:        constants.ProviderLocal,
		EscrowURL:       "file://local/dev1",
		EscrowProjectID: "dev1",
	}

	// Binding record carries only the logical URL and project id, never the host path.
	wantBinding := DestinationRecord(coords)
	if wantBinding != "file://local/dev1 dev1" || strings.Contains(wantBinding, sharedDir) {
		t.Fatalf("unexpected DestinationRecord = %q (must be logical, free of host path)", wantBinding)
	}

	// Workstation side opens and writes the binding + kubeconfig artifact.
	t.Setenv(escrow.LocalEscrowDirEnv, sharedDir)
	ctx := context.Background()
	kaktAccess, err := OpenUnbound(ctx, coords)
	if err != nil {
		t.Fatalf("workstation OpenUnbound: %v", err)
	}
	id := Identity{BoxID: coords.BoxID, ClusterName: coords.ClusterName}
	if err := kaktAccess.PutArtifact(ctx, id, escrow.ArtifactEscrowDestination, wantBinding); err != nil {
		t.Fatalf("PutArtifact binding: %v", err)
	}

	// Pod side receives the same logical URL & project ID + its own mount dir.
	t.Setenv("ESCROW_PROVIDER_URL", "file://local/dev1")
	t.Setenv("ESCROW_PROVIDER_PROJECT_ID", "dev1")
	t.Setenv("ESCROW_PROVIDER_CLIENT_ID", "local")
	t.Setenv("ESCROW_PROVIDER_CLIENT_SECRET", "local")
	t.Setenv(escrow.LocalEscrowDirEnv, sharedDir)

	podClient, err := escrow.NewEscrowClient(ctx, "")
	if err != nil {
		t.Fatalf("pod NewEscrowClient: %v", err)
	}
	recorded, err := podClient.RestoreArtifact(ctx, escrow.ForCluster(coords.BoxID, coords.BoxID), escrow.ArtifactEscrowDestination)
	if err != nil {
		t.Fatalf("pod RestoreArtifact binding: %v", err)
	}
	if recorded != wantBinding {
		t.Fatalf("pod read binding %q != workstation DestinationRecord %q", recorded, wantBinding)
	}
}

func TestRewriteLocalSpokeKubeconfigTranslatesBridgeIPToHostPort(t *testing.T) {
	spokeCfg := `apiVersion: v1
kind: Config
clusters:
- name: default-dev-01
  cluster:
    certificate-authority-data: dGVzdA==
    server: https://172.18.0.5:6443
contexts:
- name: default-dev-01
  context:
    cluster: default-dev-01
    user: admin
current-context: default-dev-01
users:
- name: admin
  user:
    token: tok
`
	got := rewriteLocalSpokeKubeconfig(context.Background(), "default-dev-01", spokeCfg, func(_ context.Context, cluster string) string {
		if cluster != "default-dev-01" {
			return ""
		}
		return "55000"
	})
	if !strings.Contains(got, "https://127.0.0.1:55000") {
		t.Fatalf("expected rewritten server https://127.0.0.1:55000, got:\n%s", got)
	}
	if strings.Contains(got, "172.18.0.5") {
		t.Fatalf("bridge IP still present after rewrite:\n%s", got)
	}

	// Already loopback stays untouched.
	hubCfg := strings.ReplaceAll(spokeCfg, "https://172.18.0.5:6443", "https://127.0.0.1:54321")
	gotHub := rewriteLocalSpokeKubeconfig(context.Background(), "default-mgmt", hubCfg, func(context.Context, string) string {
		t.Fatal("lookupPort must not be called for loopback kubeconfig")
		return ""
	})
	if gotHub != hubCfg {
		t.Fatalf("loopback kubeconfig modified:\n%s", gotHub)
	}
}
