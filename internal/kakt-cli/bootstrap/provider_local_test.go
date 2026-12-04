package bootstrap

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalProviderContract(t *testing.T) {
	p := NewLocalProvider("kamarkat-local-dev", false)
	if p.Name() != "local" {
		t.Fatalf("Name() = %q, want local", p.Name())
	}
	if !p.SingleNodeSchedulable() {
		t.Fatal("expected SingleNodeSchedulable() = true")
	}
	if len(p.CAPIProviders()) != 0 {
		t.Fatalf("expected 0 CAPI providers in Phase 1, got %v", p.CAPIProviders())
	}
	if paths := p.ClusterClassPaths(); len(paths) != 0 {
		t.Fatalf("expected no ClusterClassPaths in Phase 1 (C7), got %v", paths)
	}
	if patterns := p.OperatorWebhookPatterns(); len(patterns) != 0 {
		t.Fatalf("expected no extra webhook patterns, got %v", patterns)
	}
	caps := p.Capabilities()
	if caps.MaxNodes != 1 || caps.StorageClass != "local-path" {
		t.Fatalf("unexpected Capabilities(): %+v", caps)
	}
}

func TestLocalProviderEnsureTopologyRecorded(t *testing.T) {
	dir := t.TempDir()
	p := NewLocalProvider("acme-mgmt-1", false)
	if err := p.EnsureTopologyRecorded(dir); err != nil {
		t.Fatalf("EnsureTopologyRecorded: %v", err)
	}
	target := filepath.Join(dir, "registry", "clusters", "acme-mgmt-1", "generated", "hub-cluster.yaml")
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read %s: %v", target, err)
	}
	content := string(raw)
	for _, want := range []string{"provider: local", "replicas: 1", "replicas: 0", "schedulable: true"} {
		if !strings.Contains(content, want) {
			t.Errorf("topology file missing %q\n%s", want, content)
		}
	}
	if strings.Contains(content, "cluster-class") || strings.Contains(content, "hetzner-") {
		t.Errorf("local topology must not reference ClusterClass or hetzner:\n%s", content)
	}

	// Must not overwrite existing operator edits on subsequent runs.
	custom := "# custom\n"
	if err := os.WriteFile(target, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureTopologyRecorded(dir); err != nil {
		t.Fatalf("second EnsureTopologyRecorded: %v", err)
	}
	got, _ := os.ReadFile(target)
	if string(got) != custom {
		t.Fatalf("EnsureTopologyRecorded overwrote existing file: %q", string(got))
	}
}

func TestBuildLocalCiliumManifest(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs(filepath.Join(origWD, "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(repoRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	out, err := BuildLocalCiliumManifest("172.18.0.2", "6443")
	if err != nil {
		t.Fatalf("BuildLocalCiliumManifest: %v", err)
	}
	for _, want := range []string{
		"k8s-service-host: 172.18.0.2",
		`k8s-service-port: "6443"`,
		"kube-proxy-replacement: \"true\"",
		"namespace: kube-system",
		"replicas: 1",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered Cilium manifest missing %q", want)
		}
	}
}

func TestLocalProviderRefusesNonKindCluster(t *testing.T) {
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
					"metadata": map[string]any{"name": "hetzner-cp-1"},
					"spec":     map[string]any{"providerID": "hcloud://12345"},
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

	p := NewLocalProvider("acme-mgmt-1", false)
	ctx := context.Background()

	checkRefused := func(name string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "kind://") {
			t.Fatalf("%s did not refuse non-kind node providerID: %v", name, err)
		}
	}

	checkRefused("ProvisionDayZero", p.ProvisionDayZero(ctx, kc))
	checkRefused("ProvisionManagementCluster", p.ProvisionManagementCluster(ctx, &ProvisionConfig{BootstrapKubeconfig: kc}))
	_, err := p.PivotMove(ctx, &PivotConfig{BootstrapKubeconfig: kc})
	checkRefused("PivotMove", err)
	checkRefused("PivotReady", p.PivotReady(ctx, kc))
	checkRefused("OnPlatformPreReqs", p.OnPlatformPreReqs(ctx, kc))
	_, err = p.Finalize(ctx, &FinalizeConfig{MgmtKubeconfig: kc})
	checkRefused("Finalize", err)
}
