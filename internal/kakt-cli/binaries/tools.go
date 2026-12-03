package binaries

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const (
	kindVersion   = "v0.33.0"
	ciliumVersion = "v0.20.3"
	mkcertVersion = "v1.4.4"
)

var kindChecksums = map[string]string{
	"linux/amd64":  "aee6151561422756b764a4ae28e7f44cda5af5a9eead3cc9985112b1de8d8e0d",
	"linux/arm64":  "20022bee6cfcd5086cb7234d218e3454e6090022f2a8f55d1fa7fcf42c3867a2",
	"darwin/amd64": "5a99f26f57246dc9319dd294803313197a0f34d33c525b3ea8b655db5916ece0",
	"darwin/arm64": "0c8c7dbe5e23594a198b786c4bc13dacc101fa6196b0cb0b23a1ca44e61f4b4f",
}

var ciliumChecksums = map[string]string{
	"linux/amd64":  "b987ad0d195310d3fc96553aa7bcd41d1e97b64713ecdfee3eb48dd27e1ec7d7",
	"linux/arm64":  "fa1bd66b407ec205e88746fc0b17590a247f255bf71bb9dfb0008b14d158f68d",
	"darwin/amd64": "6141f85d8ddb9c2b26fb0ab7eb2ed7a5d0e9efe1fe59006419f30d8c2434b60c",
	"darwin/arm64": "5a53acbe09f1515f52b7e625517872dd0d0e02e2f6082c919527cc507b110a15",
}

var mkcertChecksums = map[string]string{
	"linux/amd64":  "6d31c65b03972c6dc4a14ab429f2928300518b26503f58723e532d1b0a3bbb52",
	"linux/arm64":  "b98f2cc69fd9147fe4d405d859c57504571adec0d3611c3eefd04107c7ac00d0",
	"darwin/amd64": "a32dfab51f1845d51e810db8e47dcf0e6b51ae3422426514bf5a2b8302e97d4e",
	"darwin/arm64": "c8af0df44bce04359794dad8ea28d750437411d632748049d08644ffb66a60c6",
}

// ToolSpec describes a pinned binary managed for local parity mode.
type ToolSpec struct {
	Name      string
	Version   string
	Checksums map[string]string
	URLFunc   func(version, osName, arch string) string
	TarGz     bool
}

// ToolManager installs and resolves a pinned CLI binary under ~/.zero-ops/bin
// while respecting any existing system binary in PATH.
type ToolManager struct {
	spec    ToolSpec
	binPath string
}

// NewKindManager returns a manager for the pinned kind binary.
func NewKindManager() (*ToolManager, error) {
	return newToolManager(ToolSpec{
		Name:      "kind",
		Version:   kindVersion,
		Checksums: kindChecksums,
		URLFunc: func(v, osName, arch string) string {
			return fmt.Sprintf("https://github.com/kubernetes-sigs/kind/releases/download/%s/kind-%s-%s", v, osName, arch)
		},
	})
}

// NewCiliumManager returns a manager for the pinned cilium CLI binary.
func NewCiliumManager() (*ToolManager, error) {
	return newToolManager(ToolSpec{
		Name:      "cilium",
		Version:   ciliumVersion,
		Checksums: ciliumChecksums,
		TarGz:     true,
		URLFunc: func(v, osName, arch string) string {
			return fmt.Sprintf("https://github.com/cilium/cilium-cli/releases/download/%s/cilium-%s-%s.tar.gz", v, osName, arch)
		},
	})
}

// NewMkcertManager returns a manager for the pinned mkcert binary.
func NewMkcertManager() (*ToolManager, error) {
	return newToolManager(ToolSpec{
		Name:      "mkcert",
		Version:   mkcertVersion,
		Checksums: mkcertChecksums,
		URLFunc: func(v, osName, arch string) string {
			return fmt.Sprintf("https://github.com/FiloSottile/mkcert/releases/download/%s/mkcert-%s-%s-%s", v, v, osName, arch)
		},
	})
}

func newToolManager(spec ToolSpec) (*ToolManager, error) {
	manager, err := NewManager()
	if err != nil {
		return nil, err
	}
	return &ToolManager{
		spec:    spec,
		binPath: filepath.Join(manager.binDir, spec.Name),
	}, nil
}

// EnsureInstalled checks PATH, then ~/.zero-ops/bin, and downloads and verifies
// the pinned binary when absent.
func (m *ToolManager) EnsureInstalled(ctx context.Context) error {
	if path, err := exec.LookPath(m.spec.Name); err == nil {
		m.binPath = path
		return nil
	}
	osName, arch := runtime.GOOS, runtime.GOARCH
	if !isSupportedPlatform(osName, arch) {
		return fmt.Errorf("unsupported architecture (%s/%s) for %s; install it in PATH", osName, arch, m.spec.Name)
	}
	if exists(m.binPath) {
		return nil
	}
	key := fmt.Sprintf("%s/%s", osName, arch)
	expectedHash, ok := m.spec.Checksums[key]
	if !ok {
		return fmt.Errorf("no checksum pinned for %s %s", m.spec.Name, key)
	}

	url := m.spec.URLFunc(m.spec.Version, osName, arch)
	downloadPath := m.binPath
	if m.spec.TarGz {
		downloadPath = m.binPath + ".tar.gz"
	}

	if err := downloadFile(ctx, url, downloadPath); err != nil {
		return fmt.Errorf("download %s: %w", m.spec.Name, err)
	}
	if err := verifyFileHash(downloadPath, expectedHash); err != nil {
		_ = os.Remove(downloadPath)
		return fmt.Errorf("checksum verification failed for %s: %w", m.spec.Name, err)
	}
	if m.spec.TarGz {
		defer os.Remove(downloadPath)
		if err := extractBinaryFromTarGz(downloadPath, m.spec.Name, m.binPath); err != nil {
			return fmt.Errorf("extract %s: %w", m.spec.Name, err)
		}
	}
	if err := os.Chmod(m.binPath, 0o755); err != nil {
		return fmt.Errorf("chmod %s: %w", m.spec.Name, err)
	}
	return nil
}

// GetPath returns the resolved path to the binary, preferring PATH.
func (m *ToolManager) GetPath() string {
	if path, err := exec.LookPath(m.spec.Name); err == nil {
		return path
	}
	return m.binPath
}

func extractBinaryFromTarGz(archivePath, binaryName, destPath string) error {
	return extractBinariesFromTarGz(archivePath, map[string]string{binaryName: destPath})
}

func extractBinariesFromTarGz(archivePath string, targets map[string]string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()

	remaining := make(map[string]string, len(targets))
	for name, dest := range targets {
		remaining[name] = dest
	}

	tr := tar.NewReader(gz)
	for len(remaining) > 0 {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		base := filepath.Base(strings.TrimSpace(hdr.Name))
		destPath, ok := remaining[base]
		if !ok {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		out, err := os.OpenFile(destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, tr)
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		delete(remaining, base)
	}

	if len(remaining) > 0 {
		for missing := range remaining {
			return fmt.Errorf("binary %q not found in %s", missing, archivePath)
		}
	}
	return nil
}
