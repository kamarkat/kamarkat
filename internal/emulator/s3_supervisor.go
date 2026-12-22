package emulator

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Config configures capabilities.s3 backed by supervised versitygw v1.11.0.
type S3Config struct {
	Buckets         []string          `yaml:"buckets,omitempty" json:"buckets,omitempty"`
	Region          string            `yaml:"region,omitempty" json:"region,omitempty"`
	OfflineCacheDir string            `yaml:"offlineCacheDir,omitempty" json:"offlineCacheDir,omitempty"`
	ArtifactMirrors map[string]string `yaml:"artifactMirrors,omitempty" json:"artifactMirrors,omitempty"`
}

// S3CacheDir returns the shared versitygw download cache directory.
func S3CacheDir(cfg S3Config) (string, error) {
	if p := strings.TrimSpace(cfg.OfflineCacheDir); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_S3_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "s3"), nil
}

// FetchS3Artifacts downloads (from upstream or mirror) and SHA-256 verifies
// pinned versitygw v1.11.0 for the host platform.
func FetchS3Artifacts(ctx context.Context, cfg S3Config) (string, error) {
	if bin, ok := ResolveCachedVersityGW(cfg); ok {
		return bin, nil
	}
	art := versitygwArtifact(runtime.GOOS, runtime.GOARCH)
	if !art.Supported {
		return "", fmt.Errorf("artifact %s unsupported: %s", art.ID, art.Unsupported)
	}
	if mirror := strings.TrimSpace(cfg.ArtifactMirrors[art.ID]); mirror != "" {
		if strings.HasPrefix(mirror, "http://") || strings.HasPrefix(mirror, "https://") {
			art.URL = mirror
		} else {
			art.MirrorPath = strings.TrimPrefix(mirror, "file://")
		}
	}
	cacheDir, err := S3CacheDir(cfg)
	if err != nil {
		return "", err
	}
	archivesDir := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archivesDir, 0o755); err != nil {
		return "", err
	}
	dstArchive := filepath.Join(archivesDir, art.AssetName)
	client := &http.Client{Timeout: 10 * time.Minute}
	if art.MirrorPath != "" {
		if err := verifyFileSHA256(art.MirrorPath, art.SHA256); err != nil {
			return "", fmt.Errorf("mirror artifact %s (%q) failed pinned checksum: %w", art.ID, art.MirrorPath, err)
		}
		if err := copyFile(art.MirrorPath, dstArchive, 0o644); err != nil {
			return "", err
		}
	} else if _, err := os.Stat(dstArchive); os.IsNotExist(err) {
		if err := downloadAndVerify(ctx, client, art.URL, dstArchive, art.SHA256); err != nil {
			return "", fmt.Errorf("downloading %s: %w", art.ID, err)
		}
	} else if err := verifyFileSHA256(dstArchive, art.SHA256); err != nil {
		return "", fmt.Errorf("cached artifact %s (%s): %w", art.ID, dstArchive, err)
	}
	unpackedDir := filepath.Join(cacheDir, "unpacked", art.ID+"-"+art.Version)
	if err := ensureUnpacked(dstArchive, unpackedDir, art.SHA256); err != nil {
		return "", fmt.Errorf("unpacking %s: %w", art.ID, err)
	}
	bin, ok := findInUnpacked(unpackedDir, "versitygw", false)
	if !ok {
		return "", fmt.Errorf("versitygw binary missing inside unpacked %s", unpackedDir)
	}
	return bin, nil
}

// ResolveCachedVersityGW checks both the shared S3 cache and the lakehouse cache
// for a SHA-256-verified unpacked versitygw v1.11.0 binary without downloading.
func ResolveCachedVersityGW(cfg S3Config) (string, bool) {
	art := versitygwArtifact(runtime.GOOS, runtime.GOARCH)
	if !art.Supported {
		return "", false
	}
	var candidates []string
	if dir, err := S3CacheDir(cfg); err == nil {
		candidates = append(candidates, dir)
	}
	if lhDir, err := LakehouseCacheDir(LakehouseConfig{}); err == nil {
		candidates = append(candidates, lhDir)
	}
	wantStamp := "hardlinks-v2:" + art.SHA256
	for _, base := range candidates {
		unpackedDir := filepath.Join(base, "unpacked", art.ID+"-"+art.Version)
		data, err := os.ReadFile(unpackedDir + ".sha256")
		if err != nil || !strings.EqualFold(strings.TrimSpace(string(data)), wantStamp) {
			continue
		}
		if bin, ok := findInUnpacked(unpackedDir, "versitygw", false); ok {
			return bin, true
		}
	}
	return "", false
}

// S3Supervisor supervises a real versitygw v1.11.0 process with POSIX storage
// on an ephemeral loopback port, providing real SigV4 + presigned URL S3 semantics.
type S3Supervisor struct {
	URL          string
	Port         int
	AccessKeyID  string
	SecretKey    string
	Region       string
	Buckets      []string
	DataDir      string
	CredFilePath string

	proc *supervisedProc
}

// StartS3 starts supervised versitygw using verified cached assets (offline).
func StartS3(ctx context.Context, cfg Config, pki *LocalPKI, stateDir string, preferredPort int, usedPorts map[int]bool) (*S3Supervisor, error) {
	bin, ok := ResolveCachedVersityGW(cfg.S3)
	if !ok {
		return nil, fmt.Errorf("capabilities.s3 requires versitygw v1.11.0 in cache (run `kakt emu fetch s3`)")
	}

	s3Root := filepath.Join(stateDir, "s3")
	dataDir := filepath.Join(s3Root, "data")
	sidecarDir := filepath.Join(s3Root, "sidecar")
	versioningDir := filepath.Join(s3Root, "versions")
	secDir := filepath.Join(s3Root, "secrets")
	for _, d := range []string{dataDir, sidecarDir, versioningDir, secDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("creating s3 directories: %w", err)
		}
	}

	accessKey, secretKey, err := loadOrCreateS3Keys(secDir)
	if err != nil {
		return nil, err
	}
	credFile := filepath.Join(secDir, "credentials")
	credBody := fmt.Sprintf("[default]\naws_access_key_id = %s\naws_secret_access_key = %s\n", accessKey, secretKey)
	if err := os.WriteFile(credFile, []byte(credBody), 0o600); err != nil {
		return nil, err
	}

	buckets := append([]string(nil), cfg.S3.Buckets...)
	if fleetID := strings.ToLower(strings.TrimSpace(cfg.AppID)); fleetID != "" {
		defBucket := sanitizeS3Bucket(fleetID + "-s3-dev")
		seen := false
		for _, b := range buckets {
			if b == defBucket {
				seen = true
				break
			}
		}
		if !seen {
			buckets = append(buckets, defBucket)
		}
	}
	for _, b := range buckets {
		clean := sanitizeS3Bucket(b)
		if err := os.MkdirAll(filepath.Join(dataDir, clean), 0o755); err != nil {
			return nil, fmt.Errorf("creating S3 bucket dir %q: %w", clean, err)
		}
	}

	region := strings.TrimSpace(cfg.S3.Region)
	if region == "" {
		region = "us-east-1"
	}

	port, err := FindAvailablePort(preferredPort, usedPorts, os.Stderr)
	if err != nil {
		return nil, err
	}
	usedPorts[port] = true
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	listenAddr := addr
	if prov, pErr := NewSubstrateProvider(cfg); pErr == nil {
		listenAddr = prov.S3ListenAddr(port)
	}
	// kagent egress policies require a DNS name (not an IP literal like 127.0.0.1);
	// the emulator's leaf certificate already includes DNS:localhost.
	endpointURL := fmt.Sprintf("https://localhost:%d", port)

	var logBuf bytes.Buffer
	args := []string{
		"--port", listenAddr,
		"--cert", pki.ServerCertPath,
		"--key", pki.ServerKeyPath,
		"--region", region,
		"posix",
		"--sidecar", sidecarDir,
		"--versioning-dir", versioningDir,
		"--object-lock-mode", "flock",
		dataDir,
	}
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = mergeEnv(map[string]string{
		"ROOT_ACCESS_KEY_ID":     accessKey,
		"ROOT_SECRET_ACCESS_KEY": secretKey,
	})
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting versitygw: %w", err)
	}
	proc := &supervisedProc{name: "versitygw", cmd: cmd, log: &logBuf}
	if err := waitHTTPSReady(ctx, endpointURL, pki.CACertPEM, 15*time.Second, proc); err != nil {
		proc.stop()
		return nil, err
	}
	if err := enableS3BucketVersioning(ctx, endpointURL, pki.CACertPEM, accessKey, secretKey, region, buckets); err != nil {
		proc.stop()
		return nil, fmt.Errorf("enabling S3 bucket versioning: %w", err)
	}

	return &S3Supervisor{
		URL:          endpointURL,
		Port:         port,
		AccessKeyID:  accessKey,
		SecretKey:    secretKey,
		Region:       region,
		Buckets:      buckets,
		DataDir:      dataDir,
		CredFilePath: credFile,
		proc:         proc,
	}, nil
}

// Stop terminates the supervised versitygw process cleanly.
func (s *S3Supervisor) Stop() {
	if s == nil {
		return
	}
	if s.proc != nil {
		s.proc.stop()
	}
}

func loadOrCreateS3Keys(secDir string) (string, string, error) {
	akPath := filepath.Join(secDir, "access-key")
	skPath := filepath.Join(secDir, "secret-key")
	akRaw, akErr := os.ReadFile(akPath)
	skRaw, skErr := os.ReadFile(skPath)
	if akErr == nil && skErr == nil {
		ak := strings.TrimSpace(string(akRaw))
		sk := strings.TrimSpace(string(skRaw))
		if ak != "" && sk != "" {
			return ak, sk, nil
		}
	}
	ak := "kakt-" + randomHex(8)
	sk := randomHex(24)
	if err := os.WriteFile(akPath, []byte(ak+"\n"), 0o600); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(skPath, []byte(sk+"\n"), 0o600); err != nil {
		return "", "", err
	}
	return ak, sk, nil
}

func enableS3BucketVersioning(ctx context.Context, endpointURL string, caPEM []byte, accessKey, secretKey, region string, buckets []string) error {
	if len(buckets) == 0 {
		return nil
	}
	pool := x509.NewCertPool()
	if len(caPEM) > 0 {
		pool.AppendCertsFromPEM(caPEM)
	}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	epHost := strings.TrimPrefix(strings.TrimPrefix(endpointURL, "https://"), "http://")
	mc, err := minio.New(epHost, &minio.Options{
		Creds:        credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure:       strings.HasPrefix(endpointURL, "https://"),
		Region:       region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    tr,
	})
	if err != nil {
		return err
	}
	for _, b := range buckets {
		clean := sanitizeS3Bucket(b)
		if clean == "" {
			continue
		}
		if err := mc.EnableVersioning(ctx, clean); err != nil {
			return fmt.Errorf("bucket %q: %w", clean, err)
		}
	}
	return nil
}
