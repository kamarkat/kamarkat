package emulator

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/binaries"
)

// LocalPKI holds an ephemeral per-instance local Certificate Authority and
// leaf TLS certificate covering loopback and *.preview.localhost.
type LocalPKI struct {
	CACertPath     string
	CABundlePath   string
	ServerCertPath string
	ServerKeyPath  string
	CACertPEM      []byte
	CABundlePEM    []byte
	ServerCertPEM  []byte
	ServerKeyPEM   []byte

	caCert *x509.Certificate
	caKey  *ecdsa.PrivateKey
}

// IssueHostCert mints an ephemeral leaf certificate signed by this LocalPKI's CA
// for host MITM interception (IP literal or DNS name).
func (p *LocalPKI) IssueHostCert(host string) (tls.Certificate, error) {
	if p == nil || p.caCert == nil || p.caKey == nil {
		return tls.Certificate{}, fmt.Errorf("local PKI CA not initialized")
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serialLeaf, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	now := time.Now().Add(-1 * time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber: serialLeaf,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    now,
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else if host != "" {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p.caCert, &leafKey.PublicKey, p.caKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return tls.X509KeyPair(certPEM, keyPEM)
}

// GenerateLocalPKI mints an isolated ECDSA Root CA and wildcard leaf cert
// inside dir (mkcert-compatible local trust without requiring external mkcert).
func GenerateLocalPKI(dir, instanceID, previewDomain string) (*LocalPKI, error) {
	return GenerateLocalPKIWithSANs(dir, instanceID, previewDomain, nil, nil)
}

// GenerateLocalPKIWithSANs mints a Root CA and leaf cert with additional DNS/IP SANs (used for k3s nodeIP / cluster services).
func GenerateLocalPKIWithSANs(dir, instanceID, previewDomain string, extraDNS []string, extraIPs []net.IP) (*LocalPKI, error) {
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
	dnsNames = append(dnsNames, extraDNS...)
	ipAddrs := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	ipAddrs = append(ipAddrs, extraIPs...)
	leafTmpl := &x509.Certificate{
		SerialNumber: serialLeaf,
		Subject:      pkix.Name{CommonName: "kakt-emu-" + instanceID},
		NotBefore:    now,
		NotAfter:     now.Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		DNSNames:     dnsNames,
		IPAddresses:  ipAddrs,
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
		ServerCertPEM:  leafPEM,
		ServerKeyPEM:   leafKeyPEM,
		caCert:         caCert,
		caKey:          caKey,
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
	pki.CABundlePEM = bundlePEM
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

// ResolveEnvtestAssets returns the directory containing kube-apiserver and
// etcd, honoring KUBEBUILDER_ASSETS as an explicit override and otherwise
// provisioning the pinned envtest binaries through internal/kakt-cli/binaries.
func ResolveEnvtestAssets() (string, error) {
	if env := os.Getenv("KUBEBUILDER_ASSETS"); env != "" {
		if !hasEnvtestBins(env) {
			return "", fmt.Errorf("KUBEBUILDER_ASSETS=%q does not contain kube-apiserver and etcd", env)
		}
		return env, nil
	}

	mgr, err := binaries.NewEnvtestManager()
	if err != nil {
		return "", err
	}
	if err := mgr.EnsureInstalled(context.Background()); err != nil {
		return "", err
	}
	dir := mgr.GetAssetsDir()
	if !hasEnvtestBins(dir) {
		return "", fmt.Errorf("envtest assets dir %q is missing kube-apiserver or etcd", dir)
	}
	return dir, nil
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
