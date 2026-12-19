package vm

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"go/ast"
	"go/parser"
	"go/token"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"
)

func TestDriverKnownYAMLPropertiesParityWithLima(t *testing.T) {
	cases := []struct {
		vmType string
		rel    string
	}{
		{"vz", filepath.Join("..", "..", "..", "waypoint", "feature-references", "desktop", "lima", "pkg", "driver", "vz", "vz_driver_darwin.go")},
		{"wsl2", filepath.Join("..", "..", "..", "waypoint", "feature-references", "desktop", "lima", "pkg", "driver", "wsl2", "wsl_driver_windows.go")},
	}
	for _, tc := range cases {
		if _, err := os.Stat(tc.rel); os.IsNotExist(err) {
			t.Skipf("vendored lima source not present at %s", tc.rel)
		}
		want := parseKnownYAMLPropertiesFromGoFile(t, tc.rel)
		got, ok := KnownYAMLProperties(tc.vmType)
		if !ok {
			t.Fatalf("KnownYAMLProperties(%q) missing", tc.vmType)
		}
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s allowlist mismatch:\n got: %v\nwant: %v", tc.vmType, got, want)
		}
	}
}

func parseKnownYAMLPropertiesFromGoFile(t *testing.T, path string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.VAR {
			continue
		}
		for _, spec := range gd.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range vs.Names {
				if name.Name != "knownYamlProperties" {
					continue
				}
				cl, ok := vs.Values[i].(*ast.CompositeLit)
				if !ok {
					t.Fatalf("knownYamlProperties not a CompositeLit")
				}
				var out []string
				for _, elt := range cl.Elts {
					bl, ok := elt.(*ast.BasicLit)
					if !ok || bl.Kind != token.STRING {
						continue
					}
					u, err := strconv.Unquote(bl.Value)
					if err != nil {
						t.Fatalf("unquote %s: %v", bl.Value, err)
					}
					out = append(out, u)
				}
				return out
			}
		}
	}
	t.Fatalf("knownYamlProperties not found in %s", path)
	return nil
}

func TestBuildInstanceConfig_AllRefusals(t *testing.T) {
	if _, err := DriverForHost("plan9", "amd64"); RefusalCode(err) != RefusalVMHostUnsupported {
		t.Fatalf("expected VMHostUnsupported, got %v", err)
	}
	if _, err := BuildInstanceConfig(RenderOptions{
		Name: "waypoint", VMType: "wsl2", GOArch: "amd64", Memory: "3GiB",
		GatewayHostPort: 18443, PreviewHostPort: 18444,
	}); RefusalCode(err) != RefusalWSLSizingUnsupported {
		t.Fatalf("expected WSLSizingUnsupported, got %v", err)
	}
	if _, err := BuildInstanceConfig(RenderOptions{
		Name: "waypoint", VMType: "vz", GOArch: "arm64", Memory: "4GiB",
		GatewayHostPort: 18443, PreviewHostPort: 18444,
	}); RefusalCode(err) != RefusalVMMemoryInsufficient {
		t.Fatalf("expected VMMemoryInsufficient above 3GiB ceiling, got %v", err)
	}
	if _, err := BuildInstanceConfig(RenderOptions{
		Name: "waypoint", VMType: "vz", GOArch: "arm64", Memory: "3GiB",
		GatewayHostPort: 18443, PreviewHostPort: 18444,
		CustomImage: &ImageSpec{Location: "https://example.com/u.img", Arch: "aarch64"},
	}); RefusalCode(err) != RefusalImageDigestMissing {
		t.Fatalf("expected ImageDigestMissing, got %v", err)
	}

	// Unsupported field on wsl2 (e.g. User or AdditionalDisks) must trigger VMDriverFieldUnsupported.
	badWSL := &LimaInstanceConfig{
		VMType: "wsl2",
		Arch:   "x86_64",
		User:   &UserConfig{Home: "/var/lib/kamarkat/home/{{.User}}"},
	}
	if err := ValidateDriverProperties("wsl2", badWSL); RefusalCode(err) != RefusalVMDriverFieldUnsupported {
		t.Fatalf("expected VMDriverFieldUnsupported for User on wsl2, got %v", err)
	}
}

func TestResolveLimaHomeAndDriftChecks(t *testing.T) {
	// Long socket path on darwin must trigger LimaHomePathTooLong.
	longTmp := t.TempDir()
	if err := os.MkdirAll(filepath.Join(longTmp, "very-long-subdir-to-exceed-104-bytes-on-unix-socket"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLimaHome(filepath.Join(longTmp, "very-long-subdir-to-exceed-104-bytes-on-unix-socket"), "waypoint"); RefusalCode(err) != RefusalLimaHomePathTooLong {
		t.Fatalf("expected LimaHomePathTooLong, got %v", err)
	}

	tmp, err := os.MkdirTemp("/tmp", "kaktvm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	// Global overlay files must trigger LimaGlobalConfigPresent.
	cfgDir := filepath.Join(tmp, "_config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "override.yaml"), []byte("cpus: 4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveLimaHome(tmp, "waypoint"); RefusalCode(err) != RefusalLimaGlobalConfigPresent {
		t.Fatalf("expected LimaGlobalConfigPresent, got %v", err)
	}

	// Config drift triggers VMConfigDrift; WSL2 image change triggers WSLBaseImageUpgradeUnsupported.
	cfg, err := BuildInstanceConfig(RenderOptions{
		Name: "waypoint", VMType: "vz", GOArch: "arm64", CPUs: 2, Memory: "3GiB",
		GatewayHostPort: 18443, PreviewHostPort: 18444,
	})
	if err != nil {
		t.Fatal(err)
	}
	y1, err := RenderInstanceYAML(cfg)
	if err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(tmp, "lima.yaml")
	if err := os.WriteFile(existing, y1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckExistingInstanceDrift("vz", existing, y1); err != nil {
		t.Fatalf("identical config should not drift: %v", err)
	}
	cfg.CPUs = 4
	y2, _ := RenderInstanceYAML(cfg)
	if err := CheckExistingInstanceDrift("vz", existing, y2); RefusalCode(err) != RefusalVMConfigDrift {
		t.Fatalf("expected VMConfigDrift, got %v", err)
	}

	wslCfg, err := BuildInstanceConfig(RenderOptions{
		Name: "waypoint", VMType: "wsl2", GOArch: "amd64",
		GatewayHostPort: 18443, PreviewHostPort: 18444,
	})
	if err != nil {
		t.Fatal(err)
	}
	w1, _ := RenderInstanceYAML(wslCfg)
	if err := os.WriteFile(existing, w1, 0o600); err != nil {
		t.Fatal(err)
	}
	wslCfg.Images[0].Location = "https://example.com/newer-rootfs.tar.xz"
	w2, _ := RenderInstanceYAML(wslCfg)
	if err := CheckExistingInstanceDrift("wsl2", existing, w2); RefusalCode(err) != RefusalWSLBaseImageUpgradeUnsupported {
		t.Fatalf("expected WSLBaseImageUpgradeUnsupported, got %v", err)
	}
}

func TestLimaLogParserWarningsAndDigestMismatch(t *testing.T) {
	stderrWarn := []byte(`{"level":"info","msg":"booting"}` + "\n" + `{"level":"warning","msg":"ignoring field cpus"}` + "\n")
	warns, digestErr, _ := parseLimaJSONLogs(stderrWarn)
	if digestErr != nil || len(warns) != 1 {
		t.Fatalf("expected 1 warning, got warns=%v digestErr=%v", warns, digestErr)
	}
	stderrDigest := []byte(`{"level":"error","msg":"digest does not match: sha256:aaa != sha256:bbb"}` + "\n")
	_, digestErr, _ = parseLimaJSONLogs(stderrDigest)
	if RefusalCode(digestErr) != RefusalImageDigestMismatch {
		t.Fatalf("expected ImageDigestMismatch, got %v", digestErr)
	}
}

func TestSSHConfigIncludeAndConflict(t *testing.T) {
	tmp := t.TempDir()
	sshCfg := filepath.Join(tmp, "config")
	if err := os.WriteFile(sshCfg, []byte("Host existing\n  HostName 1.2.3.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSSHConfigInclude(sshCfg, "/Users/u/.kakt/lima", "waypoint"); err != nil {
		t.Fatalf("EnsureSSHConfigInclude: %v", err)
	}
	// Idempotent update should succeed.
	if err := EnsureSSHConfigInclude(sshCfg, "/Users/u/.kakt/lima", "waypoint"); err != nil {
		t.Fatalf("idempotent EnsureSSHConfigInclude: %v", err)
	}
	if err := RemoveSSHConfigInclude(sshCfg, "waypoint"); err != nil {
		t.Fatalf("RemoveSSHConfigInclude: %v", err)
	}
	// Conflicting unmanaged host must trigger SSHConfigConflict.
	if err := os.WriteFile(sshCfg, []byte("Host lima-kakt-waypoint\n  User custom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSSHConfigInclude(sshCfg, "/Users/u/.kakt/lima", "waypoint"); RefusalCode(err) != RefusalSSHConfigConflict {
		t.Fatalf("expected SSHConfigConflict, got %v", err)
	}
}

func TestDoctorRefusals(t *testing.T) {
	shortHome, err := os.MkdirTemp("/tmp", "kakt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortHome) })

	if _, err := RunDoctor(context.Background(), DoctorOptions{
		InstanceName: "wp", LimaHome: shortHome, GOOS: "darwin", GOARCH: "arm64",
		LimactlLocatorFn: func() (string, error) { return "/usr/local/bin/limactl", nil },
		HostRAMFn:        func() (int64, error) { return 4 * (1 << 30), nil },
		FreeDiskFn:       func(string) (int64, error) { return 100 * (1 << 30), nil },
		MacOSVersionFn:   func(context.Context) (string, error) { return "15.1", nil },
	}); RefusalCode(err) != RefusalVMMemoryInsufficient {
		t.Fatalf("expected VMMemoryInsufficient, got %v", err)
	}

	if _, err := RunDoctor(context.Background(), DoctorOptions{
		InstanceName: "wp", LimaHome: shortHome, GOOS: "darwin", GOARCH: "arm64",
		LimactlLocatorFn: func() (string, error) { return "/usr/local/bin/limactl", nil },
		HostRAMFn:        func() (int64, error) { return 16 * (1 << 30), nil },
		FreeDiskFn:       func(string) (int64, error) { return 10 * (1 << 30), nil },
		MacOSVersionFn:   func(context.Context) (string, error) { return "15.1", nil },
	}); RefusalCode(err) != RefusalHostDiskInsufficient {
		t.Fatalf("expected HostDiskInsufficient, got %v", err)
	}
}

func TestVerifyPortForwardsIdentityProbe(t *testing.T) {
	caPEM, serverCert := makeTestCert(t)
	caFile := filepath.Join(t.TempDir(), "ca-bundle.crt")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	startSrv := func(id string) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/__emu/instance" {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"instanceId": id})
		}))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{serverCert}}
		srv.StartTLS()
		return srv
	}

	gwSrv := startSrv("inst-1")
	defer gwSrv.Close()
	pvSrv := startSrv("inst-1")
	defer pvSrv.Close()

	urls := &VMURLs{
		GatewayURL:     gwSrv.URL,
		PreviewHostURL: pvSrv.URL,
		CACertPath:     caFile,
	}
	if err := VerifyPortForwards(context.Background(), urls, "inst-1"); err != nil {
		t.Fatalf("matching instanceId should pass: %v", err)
	}
	if err := VerifyPortForwards(context.Background(), urls, "inst-other"); RefusalCode(err) != RefusalPortForwardUnreachable {
		t.Fatalf("expected PortForwardUnreachable on mismatch, got %v", err)
	}
}

func makeTestCert(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-emu"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:              []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, _ := x509.MarshalECPrivateKey(key)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	return certPEM, pair
}
