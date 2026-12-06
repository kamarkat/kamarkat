package local

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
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
		"serializeImagePulls: false",
		"maxParallelImagePulls: 2",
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
	for _, needle := range []string{"SeaweedFS", "mkcert-ca", "Gitea", "file-backed escrow", "Public certificate trust", "agentgateway", "not verified locally"} {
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

	// Verify boundary-03 ApplicationSet enables hub-operator from the staged bundle
	// and sets global.provider cleanly across hetzner, hybrid, and local.
	if _, err := exec.LookPath("helm"); err == nil {
		stagedDir := t.TempDir()
		bundleScript := filepath.Join(repoRoot, "scripts", "package", "bundle-chart.sh")
		bundleCmd := exec.Command("bash", bundleScript, "0.0.0-test", stagedDir)
		bundleCmd.Dir = repoRoot
		if out, err := bundleCmd.CombinedOutput(); err != nil {
			t.Fatalf("bundle-chart.sh: %v\n%s", err, out)
		}
		chart := filepath.Join(stagedDir, "platform-bundle")
		for _, tc := range []struct {
			provider string
		}{
			{"hetzner"},
			{"hybrid"},
			{"local"},
		} {
			out, err := exec.Command("helm", "template", "test", chart,
				"--set", "provider="+tc.provider,
				"--set", "boxId=test-1",
				"--set", "alerting.emailTo=dev@localtest.me",
				"--set", "instanceRepoURL=https://github.com/acme/repo",
				"--set", "domain=localtest.me",
				"--set", "publicTlsIssuer=mkcert-ca",
				"--set", "bundleVersion=0.0.0-test",
				"--show-only", "templates/03-platform-services-appset.yaml",
			).CombinedOutput()
			if err != nil {
				t.Fatalf("helm template (%s): %v\n%s", tc.provider, err, out)
			}
			s := string(out)
			if !strings.Contains(s, "hub-operator:") {
				t.Errorf("provider=%s: expected hub-operator enabled in 03-platform-services-appset:\n%s", tc.provider, s)
			}
			if !strings.Contains(s, "provider: \""+tc.provider+"\"") {
				t.Errorf("provider=%s: expected global.provider=%q in 03-platform-services-appset:\n%s", tc.provider, tc.provider, s)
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

func TestEnsureRegistryTLS(t *testing.T) {
	dir := t.TempDir()
	res, err := EnsureRegistryTLS(dir, "default")
	if err != nil {
		t.Fatalf("EnsureRegistryTLS: %v", err)
	}
	// Second call must reuse the same CA and cert untouched.
	res2, err := EnsureRegistryTLS(dir, "default")
	if err != nil {
		t.Fatalf("second EnsureRegistryTLS: %v", err)
	}
	if string(res.CACertPEM) != string(res2.CACertPEM) {
		t.Fatalf("expected CA cert to be reused on second EnsureRegistryTLS call")
	}

	srvPEM, err := os.ReadFile(res.ServerCertPath)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(srvPEM)
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(res.CACertPEM) {
		t.Fatal("failed to parse CA cert")
	}
	for _, host := range []string{
		"kakt-local-registry-default",
		LocalRegistryServiceHost(),
		LocalRegistryServiceShortHost(),
		LocalRegistryServiceName,
		"localhost",
		"127.0.0.1",
	} {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: host}); err != nil {
			t.Errorf("server cert did not verify for %q: %v", host, err)
		}
	}

	pair, err := tls.LoadX509KeyPair(res.ServerCertPath, res.ServerKeyPath)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	srv.StartTLS()
	defer srv.Close()

	// Unconfigured client must reject the self-signed per-instance CA.
	if _, err := http.Get(srv.URL); err == nil {
		t.Fatal("expected default HTTP client to reject untrusted CA")
	}

	client, err := RegistryHTTPClient(res.CACertPath)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("RegistryHTTPClient GET failed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
}

func TestComputeDevBundleVersion(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init")
	if err := os.MkdirAll(filepath.Join(dir, "manifests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifests", "a.yaml"), []byte("x: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "manifests/a.yaml")
	run("-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-m", "init")

	cleanVer, err := ComputeDevBundleVersion(context.Background(), dir)
	if err != nil {
		t.Fatalf("ComputeDevBundleVersion clean: %v", err)
	}
	if !strings.HasPrefix(cleanVer, "0.0.0-dev.") || strings.HasSuffix(cleanVer, ".dirty") {
		t.Fatalf("unexpected clean version %q", cleanVer)
	}

	if err := os.WriteFile(filepath.Join(dir, "manifests", "a.yaml"), []byte("x: 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyVer1, err := ComputeDevBundleVersion(context.Background(), dir)
	if err != nil {
		t.Fatalf("ComputeDevBundleVersion dirty1: %v", err)
	}
	wantPrefix := cleanVer + ".dirty."
	if !strings.HasPrefix(dirtyVer1, wantPrefix) || len(dirtyVer1) != len(wantPrefix)+8 {
		t.Fatalf("dirty1 version = %q, want prefix %q + 8 hex chars", dirtyVer1, wantPrefix)
	}

	if err := os.WriteFile(filepath.Join(dir, "manifests", "a.yaml"), []byte("x: 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyVer2, err := ComputeDevBundleVersion(context.Background(), dir)
	if err != nil {
		t.Fatalf("ComputeDevBundleVersion dirty2: %v", err)
	}
	if dirtyVer2 == dirtyVer1 {
		t.Fatalf("distinct dirty contents produced identical version %q", dirtyVer2)
	}

	if err := os.WriteFile(filepath.Join(dir, "manifests", "new.yaml"), []byte("y: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirtyVer3, err := ComputeDevBundleVersion(context.Background(), dir)
	if err != nil {
		t.Fatalf("ComputeDevBundleVersion dirty3: %v", err)
	}
	if dirtyVer3 == dirtyVer2 {
		t.Fatalf("adding untracked file did not change dirty version %q", dirtyVer3)
	}
}

func TestBuildExternalServiceBridgeManifests(t *testing.T) {
	if _, err := BuildExternalServiceBridgeManifests("", "172.18.0.6"); err == nil {
		t.Fatal("expected error for empty registry IP")
	}
	if _, err := BuildExternalServiceBridgeManifests("172.18.0.5", ""); err == nil {
		t.Fatal("expected error for empty gitea IP")
	}

	yml, err := BuildExternalServiceBridgeManifests("172.18.0.5", "172.18.0.6")
	if err != nil {
		t.Fatalf("BuildExternalServiceBridgeManifests: %v", err)
	}
	for _, want := range []string{
		"name: kakt-local-registry",
		"name: kakt-local-gitea",
		"namespace: platform-local-infra",
		"kind: EndpointSlice",
		"kubernetes.io/service-name: kakt-local-registry",
		"kubernetes.io/service-name: kakt-local-gitea",
		"172.18.0.5",
		"172.18.0.6",
		"port: 5000",
		"port: 3000",
	} {
		if !strings.Contains(yml, want) {
			t.Errorf("service bridge manifests missing %q\n%s", want, yml)
		}
	}
	if strings.Contains(yml, "selector:") {
		t.Errorf("selectorless Services must not emit selector:\n%s", yml)
	}
}

func TestEnsureLocalCustody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/nodes" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"apiVersion":"v1","kind":"NodeList","items":[{"metadata":{"name":"cp"},"spec":{"providerID":"kind://docker/test/cp"}}]}`))
	}))
	defer srv.Close()

	tmp := t.TempDir()
	kc := filepath.Join(tmp, "kubeconfig")
	cfg := "apiVersion: v1\nkind: Config\nclusters:\n- name: test\n  cluster:\n    server: " + srv.URL +
		"\ncontexts:\n- name: test\n  context:\n    cluster: test\n    user: test\ncurrent-context: test\nusers:\n- name: test\n  user:\n    token: dummy\n"
	if err := os.WriteFile(kc, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	escrowDir := filepath.Join(tmp, "escrow")
	ctx := context.Background()
	if err := EnsureLocalCustody(ctx, escrowDir, "default", kc); err != nil {
		t.Fatalf("EnsureLocalCustody first run: %v", err)
	}
	// Idempotent second run must reuse custody artifacts cleanly.
	if err := EnsureLocalCustody(ctx, escrowDir, "default", kc); err != nil {
		t.Fatalf("EnsureLocalCustody second run: %v", err)
	}

	for _, rel := range []string{
		filepath.Join("custody", "openbao", "pki-root"),
		filepath.Join("custody", "openbao", "openbao-recovery-pgp-private"),
		filepath.Join("default", "openbao", "pki-root-certificate"),
		filepath.Join("default", "openbao", "openbao-recovery-pgp-public"),
		filepath.Join("default", "openbao", "custody-project-id"),
	} {
		data, err := os.ReadFile(filepath.Join(escrowDir, rel))
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			t.Errorf("expected non-empty custody artifact %s (err=%v)", rel, err)
		}
	}
}

func TestBuildInstanceEnvSMTPURLHasCredentials(t *testing.T) {
	env := BuildInstanceEnv(&InstanceState{
		Name:           "default",
		KubeconfigPath: "/tmp/kubeconfig",
		EscrowDir:      "/tmp/escrow",
		GiteaToken:     "tok",
		S3AccessKey:    "k",
		S3SecretKey:    "s",
	})
	var raw string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "IDENTITY_PROVIDER_SMTP_URL="); ok {
			raw = v
			break
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse IDENTITY_PROVIDER_SMTP_URL %q: %v", raw, err)
	}
	if u.User == nil || u.User.Username() == "" {
		t.Fatalf("IDENTITY_PROVIDER_SMTP_URL %q missing user credentials", raw)
	}
	if _, ok := u.User.Password(); !ok {
		t.Fatalf("IDENTITY_PROVIDER_SMTP_URL %q missing password credentials", raw)
	}
}

func TestCombineCABundles(t *testing.T) {
	got := string(CombineCABundles([]byte("SYS\n"), []byte("MKCERT\n")))
	if got != "SYS\nMKCERT\n" {
		t.Fatalf("CombineCABundles = %q, want %q", got, "SYS\nMKCERT\n")
	}
	if gotEmpty := string(CombineCABundles(nil, []byte("MKCERT"))); gotEmpty != "MKCERT\n" {
		t.Fatalf("CombineCABundles(nil, MKCERT) = %q, want %q", gotEmpty, "MKCERT\n")
	}
}
