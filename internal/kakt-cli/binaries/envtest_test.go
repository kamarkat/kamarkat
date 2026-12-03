package binaries

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestEnvtestVersionMatchesGoModK8sAPI(t *testing.T) {
	goModPath := filepath.Join("..", "..", "..", "go.mod")
	raw, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatalf("read go.mod: %v", err)
	}
	re := regexp.MustCompile(`(?m)^\s*k8s\.io/api\s+v0\.(\d+)\.\d+`)
	m := re.FindSubmatch(raw)
	if m == nil {
		t.Fatal("k8s.io/api version not found in go.mod")
	}
	wantPrefix := "v1." + string(m[1]) + "."
	if !strings.HasPrefix(EnvtestVersion, wantPrefix) {
		t.Fatalf("EnvtestVersion=%q does not match k8s.io/api minor (%s*)", EnvtestVersion, wantPrefix)
	}
}

func TestVerifyFileHashAndExtractBinaries(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "envtest.tar.gz")

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	files := map[string]string{
		"controller-tools/envtest/kube-apiserver": "fake-apiserver",
		"controller-tools/envtest/etcd":           "fake-etcd",
		"controller-tools/envtest/kubectl":        "fake-kubectl",
	}
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	s256 := sha256.Sum256(buf.Bytes())
	s512 := sha512.Sum512(buf.Bytes())
	if err := verifyFileHash(archive, hex.EncodeToString(s256[:])); err != nil {
		t.Fatalf("sha256 verify failed: %v", err)
	}
	if err := verifyFileHash(archive, hex.EncodeToString(s512[:])); err != nil {
		t.Fatalf("sha512 verify failed: %v", err)
	}

	outDir := filepath.Join(dir, "out")
	if err := extractBinariesFromTarGz(archive, map[string]string{
		"kube-apiserver": filepath.Join(outDir, "kube-apiserver"),
		"etcd":           filepath.Join(outDir, "etcd"),
	}); err != nil {
		t.Fatalf("extractBinariesFromTarGz: %v", err)
	}
	for _, name := range []string{"kube-apiserver", "etcd"} {
		b, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read extracted %s: %v", name, err)
		}
		if len(b) == 0 {
			t.Fatalf("extracted %s is empty", name)
		}
	}
}
