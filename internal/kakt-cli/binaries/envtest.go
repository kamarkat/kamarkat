package binaries

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// EnvtestVersion pins the kubernetes-sigs/controller-tools envtest archive
// matching hub-operator's ENVTEST_K8S_VERSION (k8s.io/api minor 1.35 -> v1.35.0),
// bundling kube-apiserver v1.35.0 and etcd v3.6.6.
const EnvtestVersion = "v1.35.0"

// SHA-256 digests from kubernetes-sigs/controller-tools release envtest-v1.35.0.
var envtestSHA256 = map[string]string{
	"linux/amd64":  "5716719def14a3fec3ed285e5e8c4280e6268854039b5073a96e8c0adafb1c02",
	"linux/arm64":  "5057fb45eecf246929da768b21d32434b8c96e22a78ef6cdfe912f1a67aae45a",
	"darwin/amd64": "e733f72effc8a8076f2c8eb892de4aeb4bb54ea02082808ce3e51f80f2ff85e2",
	"darwin/arm64": "3c6b1ebd745b82daed47605fb565f7c670c8a3344b57a377a914d013b6b9eef0",
}

// SHA-512 hashes published in kubernetes-sigs/controller-tools envtest-releases.yaml.
var envtestSHA512 = map[string]string{
	"linux/amd64":  "130369c16f076e724d089189afaede960316f5f5dea6cf57be7a4fc6f09c77342893192509790e4056e116e232dff832ed863f5bd55dcb55d38f3ab834828a11",
	"linux/arm64":  "e53e2b88398f5b9503e3f074d82a2dcb090c708b34940848607ce658138a5d4a25962e042ab683ccc026a8a6c90c0be7f658e42dde0887369d73c3b68e2fc86c",
	"darwin/amd64": "fccc583ba6d322c88a8c56f7876090a7ad63460046a4bcae414093b23ce68a75f172ca7484b7c7475b707657eca5108a8ad3fd85e1b4f70a6c99ca2f22dbd6b2",
	"darwin/arm64": "bb5d0bb3975956331b0aa0c039955b4c4dc6c5c288e5af369364c7d2fbeac11a025227dabb127569080b259dd29b697cc77fa77abd27ae26721ddb23e8ee0613",
}

// EnvtestManager downloads, verifies, and caches pinned kube-apiserver and
// etcd binaries from kubernetes-sigs/controller-tools envtest releases.
type EnvtestManager struct {
	assetsDir string
}

// NewEnvtestManager returns a manager storing pinned assets under ~/.zero-ops/bin/envtest/<version>.
func NewEnvtestManager() (*EnvtestManager, error) {
	m, err := NewManager()
	if err != nil {
		return nil, err
	}
	return &EnvtestManager{
		assetsDir: filepath.Join(m.binDir, "envtest", EnvtestVersion),
	}, nil
}

// GetAssetsDir returns the directory containing kube-apiserver and etcd.
func (m *EnvtestManager) GetAssetsDir() string {
	return m.assetsDir
}

// EnsureInstalled downloads and verifies the pinned envtest tarball when either
// kube-apiserver or etcd is absent from assetsDir.
func (m *EnvtestManager) EnsureInstalled(ctx context.Context) error {
	apiServerPath := filepath.Join(m.assetsDir, "kube-apiserver")
	etcdPath := filepath.Join(m.assetsDir, "etcd")
	if exists(apiServerPath) && exists(etcdPath) {
		return nil
	}

	osName, arch := runtime.GOOS, runtime.GOARCH
	if !isSupportedPlatform(osName, arch) {
		return fmt.Errorf("unsupported architecture (%s/%s) for envtest %s; set KUBEBUILDER_ASSETS", osName, arch, EnvtestVersion)
	}
	key := fmt.Sprintf("%s/%s", osName, arch)
	expected256, ok256 := envtestSHA256[key]
	expected512, ok512 := envtestSHA512[key]
	if !ok256 || !ok512 {
		return fmt.Errorf("no envtest checksum pinned for %s %s", EnvtestVersion, key)
	}

	if err := os.MkdirAll(m.assetsDir, 0o755); err != nil {
		return fmt.Errorf("creating envtest assets dir: %w", err)
	}

	url := fmt.Sprintf(
		"https://github.com/kubernetes-sigs/controller-tools/releases/download/envtest-%s/envtest-%s-%s-%s.tar.gz",
		EnvtestVersion, EnvtestVersion, osName, arch,
	)
	archivePath := filepath.Join(m.assetsDir, fmt.Sprintf("envtest-%s-%s-%s.tar.gz", EnvtestVersion, osName, arch))
	if err := downloadFile(ctx, url, archivePath); err != nil {
		return fmt.Errorf("download envtest %s: %w", EnvtestVersion, err)
	}
	defer os.Remove(archivePath)

	if err := verifyFileHash(archivePath, expected256); err != nil {
		return fmt.Errorf("envtest %s sha256 verification failed: %w", EnvtestVersion, err)
	}
	if err := verifyFileHash(archivePath, expected512); err != nil {
		return fmt.Errorf("envtest %s sha512 verification failed: %w", EnvtestVersion, err)
	}

	if err := extractBinariesFromTarGz(archivePath, map[string]string{
		"kube-apiserver": apiServerPath,
		"etcd":           etcdPath,
	}); err != nil {
		return fmt.Errorf("extract envtest %s: %w", EnvtestVersion, err)
	}
	return nil
}
