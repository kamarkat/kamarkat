package local

import (
	"bytes"
	"strings"
	"testing"
)

func TestRenderKindConfig(t *testing.T) {
	if _, err := RenderKindConfig(ClusterConfigParams{}); err == nil {
		t.Fatal("expected error when StorageHostDir is empty")
	}

	out, err := RenderKindConfig(ClusterConfigParams{
		InstanceName:   "dev1",
		StorageHostDir: "/tmp/kamarkat-local-dev1/storage",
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
		`service-node-port-range: 30000-30009`,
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
