package emulator

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"time"
)

// LocalPKI holds an ephemeral per-instance local Certificate Authority and
// leaf TLS certificate covering loopback and *.preview.localhost.
type LocalPKI struct {
	CACertPath     string
	CABundlePath   string
	ServerCertPath string
	ServerKeyPath  string
	CACertPEM      []byte
}

// GenerateLocalPKI mints an isolated ECDSA Root CA and wildcard leaf cert
// inside dir (mkcert-compatible local trust without requiring external mkcert).
func GenerateLocalPKI(dir, instanceID, previewDomain string) (*LocalPKI, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating PKI dir: %w", err)
	}
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialCA, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	now := time.Now().Add(-1 * time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          serialCA,
		Subject:               pkix.Name{CommonName: "kakt-emu-ca-" + instanceID, Organization: []string{"Kamarkat Emulator"}},
		NotBefore:             now,
		NotAfter:              now.Add(7 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serialLeaf, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	dnsNames := []string{"localhost", "127.0.0.1", "emu.local"}
	if previewDomain != "" {
		dnsNames = append(dnsNames, previewDomain, "*."+previewDomain)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: serialLeaf,
		Subject:      pkix.Name{CommonName: "kakt-emu-" + instanceID},
		NotBefore:    now,
		NotAfter:     now.Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return nil, err
	}
	leafKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})

	pki := &LocalPKI{
		CACertPath:     filepath.Join(dir, "ca.crt"),
		CABundlePath:   filepath.Join(dir, "ca-bundle.crt"),
		ServerCertPath: filepath.Join(dir, "server.crt"),
		ServerKeyPath:  filepath.Join(dir, "server.key"),
		CACertPEM:      caPEM,
	}
	if err := os.WriteFile(pki.CACertPath, caPEM, 0o644); err != nil {
		return nil, err
	}
	var bundlePEM []byte
	for _, sysCA := range []string{
		"/etc/ssl/cert.pem",
		"/etc/ssl/certs/ca-certificates.crt",
		"/etc/pki/tls/certs/ca-bundle.crt",
		"/etc/ssl/ca-bundle.pem",
	} {
		if b, err := os.ReadFile(sysCA); err == nil && len(b) > 0 {
			bundlePEM = append(bundlePEM, b...)
			bundlePEM = append(bundlePEM, '\n')
			break
		}
	}
	bundlePEM = append(bundlePEM, caPEM...)
	if err := os.WriteFile(pki.CABundlePath, bundlePEM, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(pki.ServerCertPath, leafPEM, 0o644); err != nil {
		return nil, err
	}
	if err := os.WriteFile(pki.ServerKeyPath, leafKeyPEM, 0o600); err != nil {
		return nil, err
	}
	return pki, nil
}

// ResolveEnvtestAssets locates kube-apiserver and etcd binaries following
// kubefirst's self-contained pinned tool discovery pattern.
func ResolveEnvtestAssets() (string, error) {
	if env := os.Getenv("KUBEBUILDER_ASSETS"); env != "" && hasEnvtestBins(env) {
		return env, nil
	}

	var candidates []string
	// 1. Repo-local hub-operator bin/k8s (walk upwards from cwd and executable)
	for _, start := range searchRoots() {
		k8sDir := filepath.Join(start, "operators", "hub-operator", "bin", "k8s")
		if matches, _ := filepath.Glob(filepath.Join(k8sDir, "*")); len(matches) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			candidates = append(candidates, matches...)
		}
	}

	// 2. XDG / ~/.cache/kakt-emu/tools/k8s/*
	if cacheDir, err := os.UserCacheDir(); err == nil {
		k8sCache := filepath.Join(cacheDir, "kakt-emu", "tools", "k8s")
		if matches, _ := filepath.Glob(filepath.Join(k8sCache, "*")); len(matches) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			candidates = append(candidates, matches...)
		}
	}

	// 3. Standard controller-runtime envtest user cache
	if cfgDir, err := os.UserConfigDir(); err == nil {
		kbDir := filepath.Join(cfgDir, "io.kubebuilder.envtest", "k8s")
		if matches, _ := filepath.Glob(filepath.Join(kbDir, "*")); len(matches) > 0 {
			sort.Sort(sort.Reverse(sort.StringSlice(matches)))
			candidates = append(candidates, matches...)
		}
	}

	for _, c := range candidates {
		if hasEnvtestBins(c) {
			return c, nil
		}
	}

	// 4. Attempt automatic bootstrap via setup-envtest into ~/.cache/kakt-emu/tools
	if setupBin := findSetupEnvtest(); setupBin != "" {
		if cacheDir, err := os.UserCacheDir(); err == nil {
			toolsRoot := filepath.Join(cacheDir, "kakt-emu", "tools")
			_ = os.MkdirAll(toolsRoot, 0o755)
			out, err := exec.Command(setupBin, "use", "1.35.x", "--bin-dir", toolsRoot, "-p", "path").Output()
			if err == nil {
				p := string(trimSpaceBytes(out))
				if hasEnvtestBins(p) {
					return p, nil
				}
			}
		}
	}

	return "", fmt.Errorf("could not locate kube-apiserver and etcd for %s/%s; set KUBEBUILDER_ASSETS or place binaries under ~/.cache/kakt-emu/tools/k8s/", runtime.GOOS, runtime.GOARCH)
}

func hasEnvtestBins(dir string) bool {
	if dir == "" {
		return false
	}
	for _, bin := range []string{"kube-apiserver", "etcd"} {
		info, err := os.Stat(filepath.Join(dir, bin))
		if err != nil || info.IsDir() {
			return false
		}
	}
	return true
}

func findSetupEnvtest() string {
	if p, err := exec.LookPath("setup-envtest"); err == nil {
		return p
	}
	for _, start := range searchRoots() {
		p := filepath.Join(start, "operators", "hub-operator", "bin", "setup-envtest")
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	return ""
}

func searchRoots() []string {
	seen := map[string]bool{}
	var roots []string
	addUp := func(dir string) {
		for dir != "" && dir != "/" {
			if !seen[dir] {
				seen[dir] = true
				roots = append(roots, dir)
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	if wd, err := os.Getwd(); err == nil {
		addUp(wd)
	}
	if exe, err := os.Executable(); err == nil {
		addUp(filepath.Dir(exe))
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		addUp(filepath.Dir(file))
	}
	if len(roots) == 0 {
		return nil
	}
	return roots
}

func trimSpaceBytes(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	for len(b) > 0 && (b[0] == '\n' || b[0] == '\r' || b[0] == ' ') {
		b = b[1:]
	}
	return b
}
