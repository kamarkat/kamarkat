package local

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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"sigs.k8s.io/yaml"
)

const registryCADirName = "registry-ca"

// RegistryTLS holds paths and PEM material for the instance's local OCI
// registry CA and leaf server certificate.
type RegistryTLS struct {
	Dir            string
	CACertPath     string
	CAKeyPath      string
	ServerCertPath string
	ServerKeyPath  string
	CACertPEM      []byte
}

// RegistryCADir returns `<instanceDir>/registry-ca`.
func RegistryCADir(instanceDir string) string {
	return filepath.Join(instanceDir, registryCADirName)
}

// EnsureRegistryTLS returns a valid per-instance CA and server cert/key pair
// for `<instanceName>`, generating them under `<instanceDir>/registry-ca` when
// absent, invalid, mismatched for container/localhost SANs, or near expiry.
func EnsureRegistryTLS(instanceDir, instanceName string) (*RegistryTLS, error) {
	dir := RegistryCADir(instanceDir)
	res := &RegistryTLS{
		Dir:            dir,
		CACertPath:     filepath.Join(dir, "ca.crt"),
		CAKeyPath:      filepath.Join(dir, "ca.key"),
		ServerCertPath: filepath.Join(dir, "server.crt"),
		ServerKeyPath:  filepath.Join(dir, "server.key"),
	}

	containerHost := RegistryContainerName(instanceName)
	if caPEM, ok := validRegistryTLS(res, containerHost, time.Now()); ok {
		res.CACertPEM = caPEM
		return res, nil
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create registry CA dir %s: %w", dir, err)
	}

	now := time.Now().UTC()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate registry CA key: %w", err)
	}
	caSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: caSerial,
		Subject: pkix.Name{
			CommonName:   fmt.Sprintf("kamarkat-local-registry-ca-%s", instanceName),
			Organization: []string{"Kamarkat Local Parity"},
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create registry CA cert: %w", err)
	}
	caKeyDER, err := x509.MarshalPKCS8PrivateKey(caKey)
	if err != nil {
		return nil, fmt.Errorf("marshal registry CA key: %w", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: caKeyDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate registry server key: %w", err)
	}
	srvSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		return nil, fmt.Errorf("parse generated CA cert: %w", err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: srvSerial,
		Subject: pkix.Name{
			CommonName:   containerHost,
			Organization: []string{"Kamarkat Local Parity"},
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(2 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames: []string{
			containerHost,
			LocalRegistryServiceHost(),
			LocalRegistryServiceShortHost(),
			LocalRegistryServiceName,
			"localhost",
		},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create registry server cert: %w", err)
	}
	srvKeyDER, err := x509.MarshalPKCS8PrivateKey(srvKey)
	if err != nil {
		return nil, fmt.Errorf("marshal registry server key: %w", err)
	}
	srvPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: srvKeyDER})

	writes := []struct {
		path string
		data []byte
		mode os.FileMode
	}{
		{res.CAKeyPath, caKeyPEM, 0o600},
		{res.CACertPath, caPEM, 0o644},
		{res.ServerKeyPath, srvKeyPEM, 0o600},
		{res.ServerCertPath, srvPEM, 0o644},
	}
	for _, w := range writes {
		if err := os.WriteFile(w.path, w.data, w.mode); err != nil {
			return nil, fmt.Errorf("write %s: %w", w.path, err)
		}
	}

	res.CACertPEM = caPEM
	return res, nil
}

func validRegistryTLS(res *RegistryTLS, containerHost string, now time.Time) ([]byte, bool) {
	for _, p := range []string{res.CAKeyPath, res.ServerKeyPath} {
		if _, err := os.Stat(p); err != nil {
			return nil, false
		}
	}
	caPEM, err := os.ReadFile(res.CACertPath)
	if err != nil {
		return nil, false
	}
	srvPEM, err := os.ReadFile(res.ServerCertPath)
	if err != nil {
		return nil, false
	}
	if _, err := tls.LoadX509KeyPair(res.ServerCertPath, res.ServerKeyPath); err != nil {
		return nil, false
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, false
	}
	block, _ := pem.Decode(srvPEM)
	if block == nil {
		return nil, false
	}
	srvCert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, false
	}
	if srvCert.NotAfter.Before(now.Add(24 * time.Hour)) {
		return nil, false
	}
	for _, host := range []string{
		containerHost,
		LocalRegistryServiceHost(),
		LocalRegistryServiceShortHost(),
		LocalRegistryServiceName,
		"localhost",
		"127.0.0.1",
	} {
		if _, err := srvCert.Verify(x509.VerifyOptions{
			Roots:       pool,
			DNSName:     host,
			CurrentTime: now,
			KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}); err != nil {
			return nil, false
		}
	}
	return caPEM, true
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	return n, nil
}

// RegistryHTTPClient returns an HTTP client that verifies TLS against caCertPath
// without skipping certificate verification.
func RegistryHTTPClient(caCertPath string) (*http.Client, error) {
	caPEM, err := os.ReadFile(caCertPath)
	if err != nil {
		return nil, fmt.Errorf("read registry CA %s: %w", caCertPath, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("parse registry CA PEM %s", caCertPath)
	}
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
	}, nil
}

// EnsureArgoCDRegistryTrust writes registryHost's CA PEM into ArgoCD's
// `argocd-tls-certs-cm` ConfigMap (namespace platform-ops) via Server-Side
// Apply under a dedicated field manager so Helm reconciles of platform-argocd
// preserve it. When the ConfigMap entry is newly added or changed, it restarts
// argocd-repo-server so `/app/config/tls/<host>` is mounted immediately without
// waiting up to 60s for kubelet ConfigMap propagation.
func EnsureArgoCDRegistryTrust(ctx context.Context, kubeconfigPath, registryHost string, caPEM []byte) error {
	host := strings.TrimSpace(registryHost)
	if host == "" {
		return fmt.Errorf("argocd registry trust: host is empty")
	}
	if i := strings.IndexByte(host, ':'); i >= 0 {
		host = host[:i]
	}
	if len(caPEM) == 0 {
		return fmt.Errorf("argocd registry trust: empty CA PEM for %s", host)
	}

	// Check current value so unchanged runs stay fast and idempotent.
	existingOut, _ := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"-n", "platform-ops", "get", "configmap", "argocd-tls-certs-cm",
		"-o", fmt.Sprintf("jsonpath={.data.%s}", strings.ReplaceAll(host, ".", `\.`))).Output()
	unchanged := strings.TrimSpace(string(existingOut)) == strings.TrimSpace(string(caPEM))

	cm := map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "argocd-tls-certs-cm",
			"namespace": "platform-ops",
		},
		"data": map[string]string{
			host: string(caPEM),
		},
	}
	raw, err := yaml.Marshal(cm)
	if err != nil {
		return fmt.Errorf("marshal argocd-tls-certs-cm patch: %w", err)
	}
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"apply", "--server-side", "--field-manager=kamarkat-local-registry-tls", "-f", "-")
	cmd.Stdin = strings.NewReader(string(raw))
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apply argocd-tls-certs-cm for %s: %w\n%s", host, err, strings.TrimSpace(string(out)))
	}

	if !unchanged {
		restart := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"-n", "platform-ops", "rollout", "restart", "deployment/argocd-repo-server")
		if out, err := restart.CombinedOutput(); err != nil {
			return fmt.Errorf("restart argocd-repo-server after TLS trust update: %w\n%s", err, strings.TrimSpace(string(out)))
		}
		wait := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"-n", "platform-ops", "rollout", "status", "deployment/argocd-repo-server", "--timeout=120s")
		if out, err := wait.CombinedOutput(); err != nil {
			return fmt.Errorf("wait for argocd-repo-server rollout: %w\n%s", err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// TrustLocalRegistryForCluster injects the instance's local registry CA into
// ArgoCD's `argocd-tls-certs-cm` using KAKT_LOCAL_REGISTRY_CA/HOST env vars or
// matching the persisted local instance state for clusterName.
func TrustLocalRegistryForCluster(ctx context.Context, kubeconfigPath, clusterName string) error {
	caPath := strings.TrimSpace(os.Getenv("KAKT_LOCAL_REGISTRY_CA"))
	host := strings.TrimSpace(os.Getenv("KAKT_LOCAL_REGISTRY_HOST"))
	if caPath == "" || host == "" {
		states, err := ListStates()
		if err == nil {
			for _, st := range states {
				if st.ClusterName == clusterName || st.MgmtClusterName == clusterName {
					if dir, derr := InstanceDir(st.Name); derr == nil {
						caPath = filepath.Join(RegistryCADir(dir), "ca.crt")
						host = LocalRegistryServiceHost()
						break
					}
				}
			}
		}
	}
	if caPath == "" || host == "" {
		return nil
	}
	caPEM, err := os.ReadFile(caPath)
	if err != nil {
		return fmt.Errorf("read local registry CA %s: %w", caPath, err)
	}
	return EnsureArgoCDRegistryTrust(ctx, kubeconfigPath, host, caPEM)
}
