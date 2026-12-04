package local

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderKindConfig(t *testing.T) {
	if _, err := RenderKindConfig(ClusterConfigParams{}); err == nil {
		t.Fatal("expected error when StorageHostDir is empty")
	}
	if _, err := RenderKindConfig(ClusterConfigParams{StorageHostDir: "/tmp/s"}); err == nil {
		t.Fatal("expected error when EscrowHostDir is empty")
	}

	out, err := RenderKindConfig(ClusterConfigParams{
		InstanceName:   "dev1",
		StorageHostDir: "/tmp/kamarkat-local-dev1/storage",
		EscrowHostDir:  "/tmp/kamarkat-local-dev1/escrow",
		HTTPPort:       18080,
		HTTPSPort:      18443,
		NodePortStart:  30000,
	})
	if err != nil {
		t.Fatalf("RenderKindConfig: %v", err)
	}

	checks := []string{
		"disableDefaultCNI: true",
		"kubeProxyMode: none",
		PinnedNodeImage,
		"/var/local-path-provisioner",
		"hostPath: /tmp/kamarkat-local-dev1/storage",
		"/var/lib/kamarkat/escrow",
		"hostPath: /tmp/kamarkat-local-dev1/escrow",
		"service-node-port-range: 30000-30009",
		`config_path = "/etc/containerd/certs.d"`,
		"containerPort: 80",
		"hostPort: 18080",
		"containerPort: 443",
		"hostPort: 18443",
	}
	for _, want := range checks {
		if !strings.Contains(out, want) {
			t.Errorf("RenderKindConfig output missing %q\n%s", want, out)
		}
	}
}

func TestExpectedK8sMinor(t *testing.T) {
	minor, err := ExpectedK8sMinor()
	if err != nil {
		t.Fatalf("ExpectedK8sMinor: %v", err)
	}
	if minor < 36 {
		t.Fatalf("ExpectedK8sMinor = %d, want >= 36", minor)
	}
}

func TestCanonicalHashAndWarmReuse(t *testing.T) {
	a := ConfigInput{BundleVersion: "0.3.21", Profile: ProfileMinimal}
	b := ConfigInput{BundleVersion: "0.3.21", Profile: ProfileMinimal}
	c := ConfigInput{BundleVersion: "0.3.21", Profile: ProfileFull}

	if a.CanonicalHash() != b.CanonicalHash() {
		t.Fatal("identical ConfigInput produced different hashes")
	}
	if a.CanonicalHash() == c.CanonicalHash() {
		t.Fatal("changing profile did not change CanonicalHash")
	}

	st := &InstanceState{
		Name:          "dev1",
		Profile:       ProfileMinimal,
		BundleVersion: "0.3.21",
		ConfigHash:    a.CanonicalHash(),
	}
	if err := ValidateWarmReuse(st, b); err != nil {
		t.Fatalf("matching reuse refused: %v", err)
	}
	err := ValidateWarmReuse(st, c)
	if err == nil {
		t.Fatal("expected mismatched profile reuse to be refused")
	}
	if !strings.Contains(err.Error(), "kakt local reset --name dev1") {
		t.Fatalf("mismatch error missing reset instruction: %v", err)
	}
}

func TestAllocatePortsDisjoint(t *testing.T) {
	first, err := AllocatePorts(nil, false)
	if err != nil {
		t.Fatalf("first AllocatePorts: %v", err)
	}
	existing := []*InstanceState{{Name: "first", Ports: first}}
	second, err := AllocatePorts(existing, false)
	if err != nil {
		t.Fatalf("second AllocatePorts: %v", err)
	}

	if first.HTTP == second.HTTP || first.HTTPS == second.HTTPS ||
		first.Registry == second.Registry || first.Gitea == second.Gitea ||
		first.NodePortStart == second.NodePortStart {
		t.Fatalf("parallel instances allocated colliding ports: first=%+v second=%+v", first, second)
	}
}

func TestSubstitutionReportMarksNotVerified(t *testing.T) {
	subs := LocalSubstitutions()
	if len(subs) == 0 {
		t.Fatal("expected non-empty LocalSubstitutions")
	}
	for _, s := range subs {
		if s.Status != "not verified locally" {
			t.Errorf("substitution %q status = %q, want %q", s.Capability, s.Status, "not verified locally")
		}
	}
	var buf bytes.Buffer
	FprintSubstitutionReport(&buf)
	out := buf.String()
	for _, needle := range []string{"SeaweedFS", "mkcert-ca", "Gitea", "file-backed escrow", "not verified locally"} {
		if !strings.Contains(out, needle) {
			t.Errorf("FprintSubstitutionReport missing %q\n%s", needle, out)
		}
	}
}

func TestParseDockerPublishedPorts(t *testing.T) {
	sample := "0.0.0.0:30000-30009->30000-30009/tcp, 127.0.0.1:64209->6443/tcp\n0.0.0.0:5433->5432/tcp, [::]:5433->5432/tcp\n"
	used := parseDockerPublishedPorts(sample)
	for p := 30000; p <= 30009; p++ {
		if !used[p] {
			t.Errorf("expected port %d to be marked used", p)
		}
	}
	if !used[64209] || !used[5433] {
		t.Fatalf("expected 64209 and 5433 to be marked used, got %+v", used)
	}
}

func TestHubOperatorLocalOverlayOnlyOnLocal(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	// Verify kustomize overlays: default must NOT mount local escrow; local MUST.
	if _, err := exec.LookPath("kustomize"); err == nil {
		defOut, err := exec.Command("kustomize", "build", filepath.Join(repoRoot, "operators/hub-operator/config/default")).CombinedOutput()
		if err != nil {
			t.Fatalf("kustomize build default: %v\n%s", err, defOut)
		}
		if strings.Contains(string(defOut), "KAMARKAT_LOCAL_ESCROW_DIR") || strings.Contains(string(defOut), "/var/lib/kamarkat/escrow") {
			t.Fatal("hub-operator config/default must not carry local escrow env or mount")
		}

		locOut, err := exec.Command("kustomize", "build", filepath.Join(repoRoot, "operators/hub-operator/config/local")).CombinedOutput()
		if err != nil {
			t.Fatalf("kustomize build local: %v\n%s", err, locOut)
		}
		for _, want := range []string{"KAMARKAT_LOCAL_ESCROW_DIR", "/var/lib/kamarkat/escrow", "type: Directory"} {
			if !strings.Contains(string(locOut), want) {
				t.Errorf("hub-operator config/local missing %q", want)
			}
		}
	}

	// Verify boundary-03 ApplicationSet picks config/local ONLY for provider=local.
	if _, err := exec.LookPath("helm"); err == nil {
		chart := filepath.Join(repoRoot, "manifests/argocd/environment-manager")
		for _, tc := range []struct {
			provider string
			wantPath string
		}{
			{"hetzner", "operators/hub-operator/config/default"},
			{"hybrid", "operators/hub-operator/config/default"},
			{"local", "operators/hub-operator/config/local"},
		} {
			out, err := exec.Command("helm", "template", "test", chart,
				"--set", "provider="+tc.provider,
				"--set", "boxId=test-1",
				"--set", "alerting.emailTo=dev@localtest.me",
				"--set", "instanceRepoURL=https://github.com/acme/repo",
				"--set", "domain=localtest.me",
				"--set", "publicTlsIssuer=mkcert-ca",
				"--show-only", "templates/03-platform-services-appset.yaml",
			).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template (%s): %v\n%s", tc.provider, err, out)
			}
			if !strings.Contains(string(out), tc.wantPath) {
				t.Errorf("provider=%s missing path %q in 03-platform-services-appset", tc.provider, tc.wantPath)
			}
		}
	}
}

func TestEnsureRegistryClustersPushed(t *testing.T) {
	tmp := t.TempDir()
	remote := filepath.Join(tmp, "remote.git")
	work := filepath.Join(tmp, "work")

	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	run(tmp, "init", "--bare", remote)
	run(tmp, "clone", remote, work)
	run(work, "checkout", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("init\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(work, "add", "README.md")
	run(work, "-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	run(work, "push", "-u", "origin", "main")

	clusterFile := filepath.Join(work, "registry", "clusters", "c1", "values.yaml")
	if err := os.MkdirAll(filepath.Dir(clusterFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clusterFile, []byte("provider: local\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := ensureRegistryClustersPushed(context.Background(), work); err != nil {
		t.Fatalf("ensureRegistryClustersPushed: %v", err)
	}
	// Idempotent second call must succeed cleanly.
	if err := ensureRegistryClustersPushed(context.Background(), work); err != nil {
		t.Fatalf("second ensureRegistryClustersPushed: %v", err)
	}

	out, err := exec.Command("git", "-C", remote, "ls-tree", "-r", "--name-only", "refs/heads/main").Output()
	if err != nil {
		t.Fatalf("ls-tree remote: %v", err)
	}
	if !strings.Contains(string(out), "registry/clusters/c1/values.yaml") {
		t.Fatalf("expected cluster file in remote main, got:\n%s", out)
	}
}
