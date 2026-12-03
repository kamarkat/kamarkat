package escrow

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/rest"
)

func mockNodesAPIServer(t *testing.T, providerIDs ...string) *httptest.Server {
	t.Helper()
	type nodeSpec struct {
		ProviderID string `json:"providerID"`
	}
	type nodeObj struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec nodeSpec `json:"spec"`
	}
	var items []nodeObj
	for i, id := range providerIDs {
		var n nodeObj
		n.Metadata.Name = "node-" + string(rune('a'+i))
		n.Spec.ProviderID = id
		items = append(items, n)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiVersion": "v1",
			"kind":       "NodeList",
			"items":      items,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func mockNodesServer(t *testing.T, providerIDs ...string) (kubeconfigPath string) {
	t.Helper()
	srv := mockNodesAPIServer(t, providerIDs...)
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	cfg := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + srv.URL +
		"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user:\n    token: dummy\n"
	if err := os.WriteFile(kc, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return kc
}

func TestFileEscrowRoundTripAndPermissions(t *testing.T) {
	kc := mockNodesServer(t, "kind://docker/kamarkat-local-default-control-plane")
	t.Setenv("KUBECONFIG", kc)

	rootDir := filepath.Join(t.TempDir(), "escrow")
	ctx := context.Background()
	client, err := NewFileEscrow(ctx, rootDir, "box-1", kc)
	if err != nil {
		t.Fatalf("NewFileEscrow: %v", err)
	}

	scope := ForCluster("box-1", "cluster-1")
	if err := client.BackupArtifact(ctx, scope, ArtifactKubeconfig, "secret-kubeconfig-bytes"); err != nil {
		t.Fatalf("BackupArtifact: %v", err)
	}

	got, err := client.RestoreArtifact(ctx, scope, ArtifactKubeconfig)
	if err != nil {
		t.Fatalf("RestoreArtifact: %v", err)
	}
	if got != "secret-kubeconfig-bytes" {
		t.Fatalf("RestoreArtifact = %q, want secret-kubeconfig-bytes", got)
	}

	// Verify 0700 directory and 0600 file permissions (WP4).
	if info, err := os.Stat(rootDir); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("rootDir mode = %v (err=%v), want 0700", info.Mode().Perm(), err)
	}
	artifactPath := filepath.Join(rootDir, "box-1", escrowPath(scope, ArtifactKubeconfig), ArtifactKubeconfig)
	if info, err := os.Stat(artifactPath); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("artifact mode = %v (err=%v), want 0600 (path=%s)", info.Mode().Perm(), err, artifactPath)
	}

	// Verify project-level backup/restore roundtrip.
	if err := client.BackupProjectArtifact(ctx, "seal-key", "seal-key-bytes"); err != nil {
		t.Fatalf("BackupProjectArtifact: %v", err)
	}
	seal, err := client.RestoreProjectArtifact(ctx, "seal-key")
	if err != nil || seal != "seal-key-bytes" {
		t.Fatalf("RestoreProjectArtifact = %q (err=%v)", seal, err)
	}
}

func TestFileEscrowLogicalURLResolution(t *testing.T) {
	// Reject workstation paths and unset KAMARKAT_LOCAL_ESCROW_DIR.
	t.Setenv(LocalEscrowDirEnv, "")
	if _, err := FileRootFromURL("file://local/dev1"); err == nil {
		t.Fatal("expected missing KAMARKAT_LOCAL_ESCROW_DIR to fail")
	}

	hostDir := t.TempDir()
	t.Setenv(LocalEscrowDirEnv, hostDir)
	for _, bad := range []string{
		"file:///Users/alice/.kamarkat/local/dev1/escrow",
		"file:///tmp/escrow",
		"file://local/",
		"file://local/../escape",
		"https://app.infisical.com",
	} {
		if _, err := FileRootFromURL(bad); err == nil {
			t.Errorf("FileRootFromURL(%q) succeeded, expected logical URL refusal", bad)
		}
	}

	// Same logical URL resolves workstation path in kakt and node path in pod.
	gotHost, err := FileRootFromURL("file://local/dev1")
	if err != nil || gotHost != hostDir {
		t.Fatalf("workstation FileRootFromURL = (%q, %v), want %q", gotHost, err, hostDir)
	}
	podDir := t.TempDir()
	t.Setenv(LocalEscrowDirEnv, podDir)
	gotPod, err := FileRootFromURL("file://local/dev1")
	if err != nil || gotPod != podDir {
		t.Fatalf("pod FileRootFromURL = (%q, %v), want %q", gotPod, err, podDir)
	}
}

func TestFileEscrowRefusesInsideGitRepo(t *testing.T) {
	kc := mockNodesServer(t, "kind://docker/kamarkat-local-default-control-plane")
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	escrowInsideGit := filepath.Join(repoDir, "escrow")

	_, err := NewFileEscrow(context.Background(), escrowInsideGit, "box-1", kc)
	if err == nil || !strings.Contains(err.Error(), "Git working tree") {
		t.Fatalf("expected Git working tree refusal, got: %v", err)
	}
}

func TestRequireKindClusterRefusesOffKindBothKubeconfigAndInPod(t *testing.T) {
	ctx := context.Background()

	// 1. Kubeconfig path: refuses non-kind node, accepts kind node.
	cloudKC := mockNodesServer(t, "hcloud://99999")
	if err := RequireKindCluster(ctx, cloudKC); err == nil || !strings.Contains(err.Error(), "kind://") {
		t.Fatalf("kubeconfig mode did not refuse hcloud node: %v", err)
	}
	kindKC := mockNodesServer(t, "kind://docker/kamarkat-local-default-control-plane")
	if err := RequireKindCluster(ctx, kindKC); err != nil {
		t.Fatalf("kubeconfig mode refused kind node: %v", err)
	}

	// 2. Empty kubeconfig (in-pod rest.InClusterConfig fallback).
	origInCluster := inClusterConfig
	t.Cleanup(func() { inClusterConfig = origInCluster })

	cloudSrv := mockNodesAPIServer(t, "hcloud://99999")
	inClusterConfig = func() (*rest.Config, error) {
		return &rest.Config{Host: cloudSrv.URL}, nil
	}
	if err := RequireKindCluster(ctx, ""); err == nil || !strings.Contains(err.Error(), "kind://") {
		t.Fatalf("in-pod mode did not refuse hcloud node: %v", err)
	}

	kindSrv := mockNodesAPIServer(t, "kind://docker/kamarkat-local-default-control-plane")
	inClusterConfig = func() (*rest.Config, error) {
		return &rest.Config{Host: kindSrv.URL}, nil
	}
	if err := RequireKindCluster(ctx, ""); err != nil {
		t.Fatalf("in-pod mode refused kind node: %v", err)
	}

	inClusterConfig = func() (*rest.Config, error) {
		return nil, rest.ErrNotInCluster
	}
	if err := RequireKindCluster(ctx, ""); err == nil {
		t.Fatal("expected RequireKindCluster to refuse when not in cluster and kubeconfig empty")
	}
}
