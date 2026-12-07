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

	"github.com/kamarkat/kamarkat/internal/kakt-cli/cluster"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/state"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/versions"
)

func TestLocalProviderContract(t *testing.T) {
	p := NewLocalProvider("kamarkat-local-dev", false)
	if p.Name() != "local" {
		t.Fatalf("Name() = %q, want local", p.Name())
	}
	if !p.SingleNodeSchedulable() {
		t.Fatal("expected SingleNodeSchedulable() = true")
	}
	provs := p.CAPIProviders()
	if len(provs) != 4 {
		t.Fatalf("expected 4 CAPI providers on local (including CAPD docker), got %v", provs)
	}
	wantKinds := map[string]string{
		"CoreProvider":           versions.CAPIVersion,
		"BootstrapProvider":      versions.KubeadmBootstrapProviderVersion,
		"ControlPlaneProvider":   versions.KubeadmControlPlaneProviderVersion,
		"InfrastructureProvider": versions.DockerInfraProviderVersion,
	}
	for _, pr := range provs {
		if wantVer, ok := wantKinds[pr.Kind]; !ok {
			t.Fatalf("unexpected CAPI provider %+v on local", pr)
		} else if pr.Version != wantVer {
			t.Fatalf("%s version = %q, want %q", pr.Kind, pr.Version, wantVer)
		}
		delete(wantKinds, pr.Kind)
	}
	if len(wantKinds) != 0 {
		t.Fatalf("missing CAPI providers on local: %v", wantKinds)
	}
	if paths := p.ClusterClassPaths(); len(paths) != 0 {
		t.Fatalf("expected no ClusterClassPaths in Phase 1 (C7), got %v", paths)
	}
	patterns := p.OperatorWebhookPatterns()
	if len(patterns) != 1 || patterns[0] != "capd" {
		t.Fatalf("expected [capd] webhook pattern, got %v", patterns)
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
	for _, want := range []string{"kind: ConfigMap", "namespace: platform-ops", "provider: local", "replicas: 1", "replicas: 0", "schedulable: true"} {
		if !strings.Contains(content, want) {
			t.Errorf("topology file missing %q\n%s", want, content)
		}
	}
	if strings.Contains(content, "LocalClusterTopology") {
		t.Errorf("local topology must not reference non-existent LocalClusterTopology CRD:\n%s", content)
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
		"type: Recreate",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered Cilium manifest missing %q", want)
		}
	}
	if strings.Contains(out, "maxSurge: 25%") {
		t.Errorf("rendered local Cilium manifest still contains RollingUpdate maxSurge for cilium-operator")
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

func TestScaleCiliumOperatorPreservesCloudRollingUpdate(t *testing.T) {
	fromRepoRoot(t)
	ciliumRaw, err := readTemplateManifest(
		filepath.Dir(localCiliumAddonPath)+string(filepath.Separator),
		filepath.Base(localCiliumAddonPath),
		"cilium.yaml",
	)
	if err != nil {
		t.Fatalf("read cilium addon template: %v", err)
	}

	// Cloud/Hybrid drivers call cluster.ScaleCiliumOperator directly without
	// switching strategy, so RollingUpdate must remain intact on that path.
	cloudScaled := cluster.ScaleCiliumOperator(string(ciliumRaw), 1)
	if !strings.Contains(cloudScaled, "type: RollingUpdate") || strings.Contains(cloudScaled, "type: Recreate") {
		t.Fatalf("cloud ScaleCiliumOperator unexpectedly altered strategy away from RollingUpdate")
	}

	// LocalProvider applies Recreate on top for 1-node local kind clusters.
	localOut, err := BuildLocalCiliumManifest("172.18.0.2", "6443")
	if err != nil {
		t.Fatalf("BuildLocalCiliumManifest: %v", err)
	}
	if !strings.Contains(localOut, "type: Recreate") || strings.Contains(localOut, "maxSurge: 25%") {
		t.Fatalf("local BuildLocalCiliumManifest did not switch cilium-operator strategy to Recreate")
	}
}

func TestHubIngressAddressProviderGating(t *testing.T) {
	ctx := context.Background()
	localOrch := &Orchestrator{
		Provider:    NewLocalProvider("acme-local-hub", false),
		ClusterName: "acme-local-hub",
	}
	if got := localOrch.hubIngressAddress(ctx, "/nonexistent"); got != "127.0.0.1" {
		t.Fatalf("local hubIngressAddress = %q, want 127.0.0.1", got)
	}

	// Even if a local env var were set, a cloud provider must stay on the cloud path.
	t.Setenv("KAKT_LOCAL_REGISTRY_HOST", "kakt-local-registry.platform-local-infra.svc.cluster.local")
	hetznerDriver := &HetznerDriver{ClusterName: "acme-hub"}
	cloudOrch := &Orchestrator{
		Provider:    &CloudProvider{driver: hetznerDriver, clusterName: "acme-hub"},
		ClusterName: "acme-hub",
	}
	if got := cloudOrch.hubIngressAddress(ctx, filepath.Join(t.TempDir(), "missing-kubeconfig")); got != "" {
		t.Fatalf("cloud hubIngressAddress with missing kubeconfig = %q, want empty (never local 127.0.0.1)", got)
	}
}

func TestRecordInfrastructureNameSkipsWhenNoInfraProvider(t *testing.T) {
	o := &Orchestrator{
		Provider:    NewLocalProvider("acme-local-hub", false),
		ClusterName: "acme-local-hub",
	}
	bs := &state.BootstrapState{Metadata: map[string]string{}}
	if err := o.recordInfrastructureName(context.Background(), nil, bs, filepath.Join(t.TempDir(), "missing-kubeconfig")); err != nil {
		t.Fatalf("recordInfrastructureName should skip when no InfrastructureProvider is configured: %v", err)
	}
	if bs.Metadata[state.MetadataInfrastructureName] != "" {
		t.Fatalf("unexpected infrastructureName recorded: %q", bs.Metadata[state.MetadataInfrastructureName])
	}
	if got := o.providerName(); got != constants.ProviderLocal {
		t.Fatalf("providerName = %q, want %q", got, constants.ProviderLocal)
	}
}
