package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"google.golang.org/grpc"
	grpccreds "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
)

func runGitTestCmd(t *testing.T, dir string, env map[string]string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	merged := os.Environ()
	for k, v := range env {
		merged = append(merged, k+"="+v)
	}
	cmd.Env = merged
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return out.String(), err
}

func mintTestInstallationTokenWithPerms(t *testing.T, apiBaseURL, appJWT string, instID int64, perms map[string]string) string {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"permissions": perms,
	})
	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", apiBaseURL, instID), bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("building installation token req: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+appJWT)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("creating installation token: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("installation token status=%d body=%s", resp.StatusCode, string(b))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding token: %v", err)
	}
	return out.Token
}

func TestStage2GitHubSmartHTTPAndProtectedBranches(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	privPEM := generateTestRSAPrivatePEM(t)

	cfg := DefaultConfig()
	cfg.Name = "stage2-git"
	cfg.Capabilities.GitHub = true
	cfg.GitHub = GitHubConfig{
		AppID:      "4201",
		Slug:       "test-platform-app",
		PrivateKey: privPEM,
		Orgs: []GitHubOrgConfig{
			{Login: "acme-org", Type: "Organization", InstallationID: 9001},
		},
		Repositories: []GitHubRepoConfig{
			{
				Owner:          "acme-org",
				Repo:           "app-acme",
				InstallationID: 9001,
				Private:        true,
				DefaultBranch:  "main",
				ProtectedBranches: []GitHubBranchProtectionRule{
					{
						Pattern:         "shared",
						AllowForcePush:  false,
						AllowDeletion:   false,
						PushPermissions: "write",
					},
				},
			},
		},
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	appJWT := signTestGitHubAppJWT(t, privPEM, "4201")
	writerTok := mintTestInstallationTokenWithPerms(t, emu.GitHub.APIURL, appJWT, 9001, map[string]string{"contents": "write"})
	readerTok := mintTestInstallationTokenWithPerms(t, emu.GitHub.APIURL, appJWT, 9001, map[string]string{"contents": "read"})

	// Clone using Smart Git HTTP with session (read-only) token.
	u, err := url.Parse(emu.GitHub.WebURL)
	if err != nil {
		t.Fatalf("parsing WebURL: %v", err)
	}
	readRepoURL := fmt.Sprintf("%s://x-access-token:%s@%s/acme-org/app-acme.git", u.Scheme, readerTok, u.Host)
	writeRepoURL := fmt.Sprintf("%s://x-access-token:%s@%s/acme-org/app-acme.git", u.Scheme, writerTok, u.Host)

	workDir := filepath.Join(tmpDir, "work")
	if out, err := runGitTestCmd(t, tmpDir, nil, "clone", readRepoURL, workDir); err != nil {
		t.Fatalf("git clone with read token failed: %v\n%s", err, out)
	}
	_, _ = runGitTestCmd(t, workDir, nil, "config", "user.email", "test@example.com")
	_, _ = runGitTestCmd(t, workDir, nil, "config", "user.name", "Test User")

	// Session (contents: read) token must be denied pushing to any branch.
	if err := os.WriteFile(filepath.Join(workDir, "brief.md"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTestCmd(t, workDir, nil, "checkout", "-b", "shared"); err != nil {
		t.Fatalf("checkout shared: %v\n%s", err, out)
	}
	if out, err := runGitTestCmd(t, workDir, nil, "add", "brief.md"); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := runGitTestCmd(t, workDir, nil, "commit", "-m", "initial brief"); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if out, err := runGitTestCmd(t, workDir, nil, "push", readRepoURL, "shared"); err == nil {
		t.Fatalf("expected push with contents:read token to be rejected, output:\n%s", out)
	}

	// Writer token can push shared and app branches.
	if out, err := runGitTestCmd(t, workDir, nil, "push", writeRepoURL, "shared"); err != nil {
		t.Fatalf("expected writer push to shared to succeed: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(workDir, "brief.md"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = runGitTestCmd(t, workDir, nil, "commit", "-am", "second brief")
	if out, err := runGitTestCmd(t, workDir, nil, "push", writeRepoURL, "shared"); err != nil {
		t.Fatalf("expected fast-forward writer push to shared to succeed: %v\n%s", err, out)
	}

	// Non-fast-forward force-push to protected `shared` branch must fail even with writer token.
	if out, err := runGitTestCmd(t, workDir, nil, "commit", "--amend", "-m", "amended brief"); err != nil {
		t.Fatalf("git amend: %v\n%s", err, out)
	}
	if out, err := runGitTestCmd(t, workDir, nil, "push", "--force", writeRepoURL, "shared"); err == nil {
		t.Fatalf("expected force push on protected branch `shared` to be denied, got:\n%s", out)
	} else if !strings.Contains(out, "non-fast-forward force-push denied") {
		t.Fatalf("expected pre-receive force-push denial message, got:\n%s", out)
	}

	// Deletion of protected `shared` branch must fail.
	if out, err := runGitTestCmd(t, workDir, nil, "push", writeRepoURL, ":shared"); err == nil {
		t.Fatalf("expected delete on protected branch `shared` to be denied, got:\n%s", out)
	} else if !strings.Contains(out, "deletion denied") {
		t.Fatalf("expected pre-receive deletion denial message, got:\n%s", out)
	}

	// Verify REST branch protection API (PUT / GET / DELETE).
	putBody := []byte(`{"allow_force_pushes":false,"allow_deletions":false,"required_push_permissions":"write"}`)
	req, _ := http.NewRequest(http.MethodPut, emu.GitHub.APIURL+"/repos/acme-org/app-acme/branches/main/protection", bytes.NewReader(putBody))
	req.Header.Set("Authorization", "Bearer "+writerTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT branch protection: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT branch protection status=%d, want 200", resp.StatusCode)
	}

	reqGet, _ := http.NewRequest(http.MethodGet, emu.GitHub.APIURL+"/repos/acme-org/app-acme/branches/main/protection", nil)
	reqGet.Header.Set("Authorization", "Bearer "+readerTok)
	respGet, err := http.DefaultClient.Do(reqGet)
	if err != nil {
		t.Fatalf("GET branch protection: %v", err)
	}
	_ = respGet.Body.Close()
	if respGet.StatusCode != http.StatusOK {
		t.Fatalf("GET branch protection status=%d, want 200", respGet.StatusCode)
	}
}

func parseINISectionDefault(t *testing.T, path string) (accessKey, secretKey string) {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on %s, got %o", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "aws_access_key_id":
			accessKey = v
		case "aws_secret_access_key":
			secretKey = v
		}
	}
	if accessKey == "" || secretKey == "" {
		t.Fatalf("missing AWS credentials in %s:\n%s", path, string(raw))
	}
	return accessKey, secretKey
}

func TestStage3S3VersityGWPresignedTransfers(t *testing.T) {
	if _, ok := ResolveCachedVersityGW(S3Config{}); !ok {
		t.Skip("versitygw v1.11.0 not cached (run `kakt emu fetch s3`)")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	cfg := DefaultConfig()
	cfg.Name = "stage3-s3"
	cfg.Capabilities.S3 = true
	cfg.S3 = S3Config{
		Buckets: []string{"workspaces"},
		Region:  "us-east-1",
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	if emu.S3 == nil {
		t.Fatalf("expected S3Supervisor to start when capabilities.s3=true")
	}
	bindings := EnvMap(emu.Descriptor)
	if bindings["KAKT_S3_CREDENTIALS_FILE"] == "" || bindings["AWS_SHARED_CREDENTIALS_FILE"] == "" {
		t.Fatalf("expected S3 credential file bindings, got %+v", bindings)
	}

	ak, sk := parseINISectionDefault(t, emu.Descriptor.Endpoints.S3CredentialsFile)
	caPEM, err := os.ReadFile(emu.Descriptor.CACertPath)
	if err != nil {
		t.Fatalf("reading CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	tlsTr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}

	u, _ := url.Parse(emu.Descriptor.Endpoints.S3)
	mc, err := minio.New(u.Host, &minio.Options{
		Creds:     credentials.NewStaticV4(ak, sk, ""),
		Secure:    true,
		Region:    emu.Descriptor.Endpoints.S3Region,
		Transport: tlsTr,
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}

	presignedPut, err := mc.PresignedPutObject(ctx, "workspaces", "sessions/s-1/ckpt.tar", 5*time.Minute)
	if err != nil {
		t.Fatalf("PresignedPutObject: %v", err)
	}

	// Unauthenticated HTTP client with zero S3 credentials uses the presigned URL directly.
	plainHTTP := &http.Client{Transport: tlsTr}
	payload := []byte("checkpoint-payload-roundtrip-ok")
	putReq, _ := http.NewRequestWithContext(ctx, http.MethodPut, presignedPut.String(), bytes.NewReader(payload))
	putResp, err := plainHTTP.Do(putReq)
	if err != nil {
		t.Fatalf("presigned PUT failed: %v", err)
	}
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusOK && putResp.StatusCode != http.StatusNoContent {
		t.Fatalf("presigned PUT status=%d", putResp.StatusCode)
	}

	presignedGet, err := mc.PresignedGetObject(ctx, "workspaces", "sessions/s-1/ckpt.tar", 5*time.Minute, nil)
	if err != nil {
		t.Fatalf("PresignedGetObject: %v", err)
	}
	getResp, err := plainHTTP.Get(presignedGet.String())
	if err != nil {
		t.Fatalf("presigned GET failed: %v", err)
	}
	defer getResp.Body.Close()
	got, _ := io.ReadAll(getResp.Body)
	if getResp.StatusCode != http.StatusOK || !bytes.Equal(got, payload) {
		t.Fatalf("presigned GET status=%d body=%q want %q", getResp.StatusCode, string(got), string(payload))
	}
}

func pushTestOCIPack(t *testing.T, regURL, repo string, files map[string]string) string {
	t.Helper()
	var tarBuf bytes.Buffer
	gw := gzip.NewWriter(&tarBuf)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	layerBytes := tarBuf.Bytes()
	layerSum := sha256.Sum256(layerBytes)
	layerDigest := "sha256:" + hex.EncodeToString(layerSum[:])

	putBlob := func(digest string, data []byte) {
		req, _ := http.NewRequest(http.MethodPost, regURL+"/v2/"+repo+"/blobs/uploads/", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("start upload: %v", err)
		}
		loc := resp.Header.Get("Location")
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusAccepted || loc == "" {
			t.Fatalf("unexpected upload start status=%d loc=%q", resp.StatusCode, loc)
		}
		putURL := regURL + loc
		sep := "?"
		if strings.Contains(putURL, "?") {
			sep = "&"
		}
		req2, _ := http.NewRequest(http.MethodPut, putURL+sep+"digest="+url.QueryEscape(digest), bytes.NewReader(data))
		resp2, err := http.DefaultClient.Do(req2)
		if err != nil {
			t.Fatalf("upload blob: %v", err)
		}
		_ = resp2.Body.Close()
		if resp2.StatusCode != http.StatusCreated {
			t.Fatalf("upload blob status=%d", resp2.StatusCode)
		}
	}
	putBlob(layerDigest, layerBytes)

	cfgBytes := []byte(`{}`)
	cfgSum := sha256.Sum256(cfgBytes)
	cfgDigest := "sha256:" + hex.EncodeToString(cfgSum[:])
	putBlob(cfgDigest, cfgBytes)

	manifest := map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"config": map[string]any{
			"mediaType": "application/vnd.oci.empty.v1+json",
			"digest":    cfgDigest,
			"size":      len(cfgBytes),
		},
		"layers": []any{
			map[string]any{
				"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip",
				"digest":    layerDigest,
				"size":      len(layerBytes),
			},
		},
	}
	mBytes, _ := json.Marshal(manifest)
	mSum := sha256.Sum256(mBytes)
	mDigest := "sha256:" + hex.EncodeToString(mSum[:])

	mReq, _ := http.NewRequest(http.MethodPut, regURL+"/v2/"+repo+"/manifests/v1", bytes.NewReader(mBytes))
	mReq.Header.Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
	mResp, err := http.DefaultClient.Do(mReq)
	if err != nil {
		t.Fatalf("put manifest: %v", err)
	}
	_ = mResp.Body.Close()
	if mResp.StatusCode != http.StatusCreated {
		t.Fatalf("put manifest status=%d", mResp.StatusCode)
	}

	u, _ := url.Parse(regURL)
	return fmt.Sprintf("%s/%s@%s", u.Host, repo, mDigest)
}

const actorHarnessTestSource = `package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error)   { return v.([]byte), nil }
func (rawCodec) Unmarshal(d []byte, v any) error { *v.(*[]byte) = append([]byte(nil), d...); return nil }
func (rawCodec) Name() string                    { return "raw" }

func fetchBootstrap(ctrlURL string) ([]byte, error) {
	u := strings.TrimPrefix(strings.TrimPrefix(ctrlURL, "http://"), "https://")
	cc, err := grpc.NewClient(
		u,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawCodec{})),
	)
	if err != nil {
		return nil, err
	}
	defer cc.Close()
	ctx, cancel := context.WithTimeout(metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer placeholder")), 10*time.Second)
	defer cancel()
	var resp []byte
	err = cc.Invoke(ctx, "/kagent.runtime.v1.BootstrapService/GetBootstrapConfig", []byte{}, &resp)
	return resp, err
}

func main() {
	rawDesc := os.Getenv("KAGENT_BOOTSTRAP_JSON")
	ctrlURL := os.Getenv("KAGENT_CONTROL_PLANE_URL")
	var desc map[string]any
	if rawDesc != "" {
		_ = json.Unmarshal([]byte(rawDesc), &desc)
		if v, ok := desc["control_plane_url"].(string); ok && ctrlURL == "" {
			ctrlURL = v
		}
	}
	if ctrlURL == "" {
		fmt.Fprintf(os.Stderr, "bootstrap url unset; KAGENT_BOOTSTRAP_JSON=%q\n", rawDesc)
		os.Exit(1)
	}
	bundleFile := "/data/kagent/bootstrap/bundle.pb"
	if cached, err := os.ReadFile(bundleFile); err != nil || len(cached) == 0 {
		resp, err := fetchBootstrap(ctrlURL)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bootstrap failed (%s): %v\n", ctrlURL, err)
			os.Exit(1)
		}
		_ = os.MkdirAll("/data/kagent/bootstrap", 0o755)
		if err := os.WriteFile(bundleFile, resp, 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "writing bundle.pb: %v\n", err)
			os.Exit(1)
		}
		_ = os.WriteFile("/data/bootstrap-size.txt", []byte(fmt.Sprintf("%d", len(resp))), 0o644)
	}

	// Ensure /data and /workspace symlink + /var/run/secrets/tokens exist cleanly under Actor shim.
	idBytes, err := os.ReadFile("/run/kagent/identity/name")
	if err != nil {
		fmt.Fprintf(os.Stderr, "reading identity name: %v\n", err)
		os.Exit(1)
	}
	if _, err := os.Stat("/var/run/secrets/tokens"); err != nil {
		fmt.Fprintf(os.Stderr, "missing /var/run/secrets/tokens: %v\n", err)
		os.Exit(1)
	}

	// Verify /workspace -> /data/workspace contract and persistence across suspend/resume.
	wsFile := "/workspace/turn-counter.txt"
	_ = os.MkdirAll("/workspace", 0o755)
	prev, _ := os.ReadFile(wsFile)
	nextVal := "turn-1"
	if strings.TrimSpace(string(prev)) != "" {
		nextVal = strings.TrimSpace(string(prev)) + "+resumed"
	}
	if err := os.WriteFile(wsFile, []byte(nextVal), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "writing /workspace/turn-counter.txt: %v\n", err)
		os.Exit(1)
	}
	// Verify /data/workspace and /workspace alias the same file.
	dataAlias, err := os.ReadFile("/data/workspace/turn-counter.txt")
	if err != nil || string(dataAlias) != nextVal {
		fmt.Fprintf(os.Stderr, "/data/workspace mismatch: got %q err %v\n", string(dataAlias), err)
		os.Exit(1)
	}

	// Verify read-only OCI pack mounted at /run/kagent/artifacts/...
	var packPrompt string
	_ = filepath.Walk("/run/kagent/artifacts", func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(p, "PROMPT.md") {
			b, _ := os.ReadFile(p)
			packPrompt = string(b)
		}
		return nil
	})

	// Test outbound call via HTTP_PROXY obeying EgressPolicy (header injection) & blocking unallowed targets.
	// Unlike Go's default ProxyFromEnvironment (which skips localhost/127.0.0.1), explicitly use HTTP_PROXY
	// so pod egress policy applies identically to curl/httpx/node workloads.
	proxyClient := http.DefaultClient
	if pRaw := strings.TrimSpace(os.Getenv("HTTP_PROXY")); pRaw != "" {
		if pu, pErr := url.Parse(pRaw); pErr == nil {
			proxyClient = &http.Client{
				Transport: &http.Transport{Proxy: http.ProxyURL(pu)},
				Timeout:   10 * time.Second,
			}
		}
	}
	upstreamURL := os.Getenv("TEST_UPSTREAM_URL")
	secretURL := os.Getenv("TEST_SECRET_URL")
	deniedURL := os.Getenv("TEST_DENIED_URL")
	var echoBody string
	var secretBody string
	var deniedStatus int
	if upstreamURL != "" {
		req, _ := http.NewRequest(http.MethodGet, upstreamURL+"/echo", nil)
		req.Header.Set("x-actor-identity", "placeholder")
		resp, err := proxyClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "upstream call failed: %v\n", err)
			os.Exit(1)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		echoBody = string(b)
	}
	if secretURL != "" {
		req, _ := http.NewRequest(http.MethodGet, secretURL+"/echo", nil)
		req.Header.Set("x-api-key", "placeholder")
		resp, err := proxyClient.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "secret upstream call failed: %v\n", err)
			os.Exit(1)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		secretBody = string(b)
	}
	if deniedURL != "" {
		resp, err := proxyClient.Get(deniedURL)
		if err == nil {
			deniedStatus = resp.StatusCode
			_ = resp.Body.Close()
		}
	}

	stateSummary, _ := json.Marshal(map[string]any{
		"identity":     strings.TrimSpace(string(idBytes)),
		"turnCounter":  nextVal,
		"packPrompt":   packPrompt,
		"echo":         json.RawMessage(nonEmptyJSON(echoBody)),
		"secretEcho":   json.RawMessage(nonEmptyJSON(secretBody)),
		"deniedStatus": deniedStatus,
		"pid":          os.Getpid(),
	})
	_ = os.WriteFile("/data/summary.json", stateSummary, 0o644)

	// Bind fixed container ports :80 (gRPC) and :8081 (/readyz) — Actor shim isolates both per Actor.
	grpcLn, err := net.Listen("tcp", ":80")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen :80 failed: %v\n", err)
		os.Exit(1)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}))
	go func() { _ = gs.Serve(grpcLn) }()

	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	if err := http.ListenAndServe(":8081", mux); err != nil {
		fmt.Fprintf(os.Stderr, "listen :8081 failed: %v\n", err)
		os.Exit(1)
	}
}

func nonEmptyJSON(s string) string {
	if strings.TrimSpace(s) == "" {
		return "{}"
	}
	return s
}
`

func compileTestGoActorBinary(t *testing.T) string {
	t.Helper()
	srcDir := t.TempDir()
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(actorHarnessTestSource), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(srcDir, "test-actor")
	wd, _ := os.Getwd()
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	cmd := exec.Command("go", "build", "-o", binPath, mainPath)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling test actor binary: %v\n%s", err, string(out))
	}
	return binPath
}

func encodeResourceRef(ns, name string) []byte {
	var b []byte
	b = protowire.AppendTag(b, 1, protowire.BytesType)
	b = protowire.AppendString(b, ns)
	b = protowire.AppendTag(b, 2, protowire.BytesType)
	b = protowire.AppendString(b, name)
	return b
}

func decodeCreateSessionResponseID(data []byte) string {
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return ""
		}
		data = data[n:]
		if num == 1 && typ == protowire.BytesType {
			sessBytes, m := protowire.ConsumeBytes(data)
			if m < 0 {
				return ""
			}
			for len(sessBytes) > 0 {
				sn, st, k := protowire.ConsumeTag(sessBytes)
				if k < 0 {
					return ""
				}
				sessBytes = sessBytes[k:]
				if sn == 1 && st == protowire.BytesType {
					id, _ := protowire.ConsumeString(sessBytes)
					return id
				}
				l := protowire.ConsumeFieldValue(sn, st, sessBytes)
				if l < 0 {
					return ""
				}
				sessBytes = sessBytes[l:]
			}
		}
		l := protowire.ConsumeFieldValue(num, typ, data)
		if l < 0 {
			return ""
		}
		data = data[l:]
	}
	return ""
}

func TestStage1KagentConcurrentActorsAndSuspendResume(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	actorBin := compileTestGoActorBinary(t)

	// Upstream HTTP server (allowed by EgressPolicy) + Denied HTTP server (blocked by EgressPolicy).
	var upstreamMu sync.Mutex
	seenJWTs := map[string]string{}
	var kagentAPIRef string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		jwtVal := strings.TrimPrefix(r.Header.Get("x-actor-identity"), "Bearer ")
		apiKey := r.Header.Get("x-api-key")
		upstreamMu.Lock()
		if jwtVal != "" {
			seenJWTs[r.RemoteAddr] = jwtVal
		}
		ctrlAddr := strings.TrimPrefix(kagentAPIRef, "http://")
		upstreamMu.Unlock()

		var resolvedSession string
		if jwtVal != "" && ctrlAddr != "" {
			cc, err := grpc.NewClient(ctrlAddr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})))
			if err == nil {
				defer cc.Close()
				rcCtx, rcCancel := context.WithTimeout(metadata.NewOutgoingContext(r.Context(), metadata.Pairs("authorization", "Bearer "+jwtVal)), 5*time.Second)
				defer rcCancel()
				var resp []byte
				if err := cc.Invoke(rcCtx, "/kagent.api.v1.AgentIdentityService/ResolveAgentIdentity", []byte{}, &resp); err == nil {
					resolvedSession = string(resp)
				}
			}
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"actorJwtPresent":  jwtVal != "" && jwtVal != "placeholder",
			"apiKeyInjected":   apiKey == "Bearer super-secret-upstream-key",
			"resolvedIdentity": len(resolvedSession) > 0,
		})
	}))
	defer upstreamSrv.Close()

	secretSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiKey := r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"apiKeyInjected": apiKey == "Bearer super-secret-upstream-key",
		})
	}))
	defer secretSrv.Close()

	deniedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer deniedSrv.Close()

	upParsed, _ := url.Parse(upstreamSrv.URL)
	upstreamOriginForPolicy := fmt.Sprintf("http://localhost:%s", upParsed.Port())
	secParsed, _ := url.Parse(secretSrv.URL)
	secretOriginForPolicy := fmt.Sprintf("http://localhost:%s", secParsed.Port())

	digestImg := "registry.local/test/byo-harness@sha256:" + strings.Repeat("b", 64)
	cfg := DefaultConfig()
	cfg.Name = "stage1-kagent"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.S3 = S3Config{Buckets: []string{"workspaces"}}
	// The pool the Harness's substrate.workerPoolRef names.
	cfg.Kagent.WorkerPoolName = "default"
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {
			Command: []string{actorBin},
			Env: map[string]string{
				"TEST_UPSTREAM_URL": upstreamOriginForPolicy,
				"TEST_SECRET_URL":   secretOriginForPolicy,
				"TEST_DENIED_URL":   deniedSrv.URL,
			},
		},
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	kagentAPIRef = emu.Descriptor.Endpoints.KagentAPI
	bindings := EnvMap(emu.Descriptor)
	for _, key := range []string{"KAKT_KAGENT_API_URL", "KAGENT_API_URL", "KAKT_KAGENT_CALLER_TOKEN_FILE", "KAKT_KAGENT_ACTOR_ISSUER", "KAKT_OCI_REGISTRY"} {
		if bindings[key] == "" {
			t.Fatalf("missing expected export %s in EnvMap: %+v", key, bindings)
		}
	}

	// Push an OCI pack artifact into OCIRegistry.
	packRef := pushTestOCIPack(t, emu.OCIRegistry.URL(), "packs/demo", map[string]string{
		"pack/PROMPT.md": "# Test Pack Prompt",
	})

	ns := emu.Descriptor.Namespace
	// Create Secret referenced by EgressPolicy.
	if _, err := emu.Clientset.CoreV1().Secrets(ns).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "upstream-secret", Namespace: ns},
		StringData: map[string]string{"apiKey": "super-secret-upstream-key"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating upstream secret: %v", err)
	}

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("creating %s: %v", gvk.Kind, err)
		}
	}

	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "EgressPolicy"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "EgressPolicy",
		"metadata":   map[string]any{"name": "upstream-access", "namespace": ns},
		"spec": map[string]any{
			"destinations": []any{
				map[string]any{
					"origin": upstreamOriginForPolicy,
					"authentication": map[string]any{
						"header":   "x-actor-identity",
						"prefix":   "Bearer ",
						"actorJwt": map[string]any{"audiences": []any{"kagent-agent-info"}, "expirationSeconds": int64(300)},
					},
				},
				map[string]any{
					"origin": secretOriginForPolicy,
					"authentication": map[string]any{
						"header":       "x-api-key",
						"prefix":       "Bearer ",
						"secretKeyRef": map[string]any{"name": "upstream-secret", "key": "apiKey"},
					},
				},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "byo-v2", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"workload": map[string]any{
				"image":   digestImg,
				"command": []any{"test-actor"},
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://workspaces/snapshots"},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "demo-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Stage 1 demo agent",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{"oci": packRef},
				},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "demo-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef":       map[string]any{"name": "byo-v2"},
			"template":         map[string]any{"ref": map[string]any{"name": "demo-tpl"}},
			"egressPolicyRefs": []any{map[string]any{"name": "upstream-access"}},
		},
	})

	// Wait for kagent-controller to compile AgentTemplate Revision + golden Actor warmup.
	deadline := time.Now().Add(45 * time.Second)
	for {
		agent := &unstructured.Unstructured{}
		agent.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"})
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "demo-agent"}, agent); err == nil {
			conds, _, _ := unstructured.NestedSlice(agent.Object, "status", "conditions")
			ready := false
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if cm["type"] == "Ready" && cm["status"] == "True" {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
		if time.Now().After(deadline) {
			var statusYAML any
			_ = emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "demo-agent"}, agent)
			statusYAML = agent.Object["status"]
			var ctrlLogs string
			if p := emu.Kagent.procs["kagent-controller"]; p != nil && p.log != nil {
				ctrlLogs = tailLines(p.log.String(), 60)
			}
			var tplStatuses []string
			emu.Kagent.bridge.mu.Lock()
			for k, tr := range emu.Kagent.bridge.templates {
				tplStatuses = append(tplStatuses, fmt.Sprintf("%s => %v", k, tr.Proto.GetStatus()))
			}
			emu.Kagent.bridge.mu.Unlock()
			t.Fatalf("timed out waiting for Agent Ready=True\nagent.status=%+v\ntemplates=%v\nkagent-controller logs:\n%s", statusYAML, tplStatuses, ctrlLogs)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}

	// Create TWO concurrent Sessions via real kagent-controller SessionService gRPC!
	ctrlAddr := strings.TrimPrefix(emu.Descriptor.Endpoints.KagentAPI, "http://")
	kcc, err := grpc.NewClient(ctrlAddr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})))
	if err != nil {
		t.Fatalf("dialing kagent controller: %v", err)
	}
	defer kcc.Close()

	createSession := func(reqID string) string {
		var reqBytes []byte
		reqBytes = protowire.AppendTag(reqBytes, 5, protowire.BytesType)
		reqBytes = protowire.AppendBytes(reqBytes, encodeResourceRef(ns, "demo-agent"))
		reqBytes = protowire.AppendTag(reqBytes, 3, protowire.BytesType)
		reqBytes = protowire.AppendString(reqBytes, reqID)

		var respBytes []byte
		if err := kcc.Invoke(ctx, "/kagent.api.v1.SessionService/CreateSession", reqBytes, &respBytes); err != nil {
			t.Fatalf("CreateSession(%s): %v", reqID, err)
		}
		sid := decodeCreateSessionResponseID(respBytes)
		if sid == "" {
			t.Fatalf("empty session id for %s", reqID)
		}
		return sid
	}

	s1 := createSession("session-concurrent-1")
	s2 := createSession("session-concurrent-2")
	if s1 == s2 {
		t.Fatalf("expected distinct session IDs")
	}

	// Verify TWO Actors exist in AteAPI and BOTH booted concurrently!
	ateActors, err := emu.Kagent.bridge.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil {
		t.Fatalf("ListActors: %v", err)
	}
	if len(ateActors.GetActors()) < 2 {
		t.Fatalf("expected at least 2 concurrent actors, got %d", len(ateActors.GetActors()))
	}

	// CreateActor starts SUSPENDED until first turn or explicit ResumeActor; wake BOTH concurrently!
	var wg sync.WaitGroup
	resumeErrs := make(chan error, len(ateActors.GetActors()))
	for _, act := range ateActors.GetActors() {
		aName := act.GetMetadata().GetName()
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if _, err := emu.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
				Actor: &ateapipb.ObjectRef{Atespace: ns, Name: name},
			}); err != nil {
				resumeErrs <- fmt.Errorf("ResumeActor(%s): %w", name, err)
			}
		}(aName)
	}
	wg.Wait()
	close(resumeErrs)
	for rErr := range resumeErrs {
		if rErr != nil {
			t.Fatal(rErr)
		}
	}

	// Read each Actor's /data/summary.json to verify simultaneous execution, BootstrapService,
	// OCI pack mount, EgressPolicy allow+ActorJwt+ResolveAgentIdentity+SecretKeyRef, and deny!
	seenPIDs := map[int]bool{}
	for _, act := range ateActors.GetActors() {
		aName := act.GetMetadata().GetName()
		rec := emu.Kagent.bridge.actors[keyNSName(ns, aName)]
		sumPath := filepath.Join(rec.RootfsDir, "data", "summary.json")
		raw, err := os.ReadFile(sumPath)
		if err != nil {
			t.Fatalf("missing summary.json for actor %s: %v", aName, err)
		}
		var sum struct {
			Identity     string `json:"identity"`
			TurnCounter  string `json:"turnCounter"`
			PackPrompt   string `json:"packPrompt"`
			DeniedStatus int    `json:"deniedStatus"`
			PID          int    `json:"pid"`
			Echo         struct {
				ActorJwtPresent  bool `json:"actorJwtPresent"`
				ResolvedIdentity bool `json:"resolvedIdentity"`
			} `json:"echo"`
			SecretEcho struct {
				APIKeyInjected bool `json:"apiKeyInjected"`
			} `json:"secretEcho"`
		}
		if err := json.Unmarshal(raw, &sum); err != nil {
			t.Fatalf("decoding actor summary %s: %v", aName, err)
		}
		if sum.Identity != aName {
			t.Fatalf("actor %s saw identity=%q", aName, sum.Identity)
		}
		if sum.PID <= 0 || seenPIDs[sum.PID] {
			t.Fatalf("expected distinct live PID for actor %s, got %d", aName, sum.PID)
		}
		seenPIDs[sum.PID] = true
		if sum.PackPrompt != "# Test Pack Prompt" {
			t.Fatalf("actor %s missing OCI pack prompt, got %q", aName, sum.PackPrompt)
		}
		if !sum.Echo.ActorJwtPresent || !sum.Echo.ResolvedIdentity || !sum.SecretEcho.APIKeyInjected {
			t.Fatalf("actor %s failed ActorJwt/ResolveAgentIdentity/SecretKeyRef check: %+v", aName, sum)
		}
		if sum.DeniedStatus != http.StatusForbidden {
			t.Fatalf("actor %s expected 403 for unallowlisted URL, got %d", aName, sum.DeniedStatus)
		}
	}

	// Suspend first Actor while second remains running, then ResumeActor and verify /data persists!
	firstActor := ateActors.GetActors()[0].GetMetadata().GetName()
	if _, err := emu.Kagent.bridge.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: firstActor},
	}); err != nil {
		t.Fatalf("SuspendActor(%s): %v", firstActor, err)
	}
	if _, err := emu.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: firstActor},
	}); err != nil {
		t.Fatalf("ResumeActor(%s): %v", firstActor, err)
	}
	rec1 := emu.Kagent.bridge.actors[keyNSName(ns, firstActor)]
	resumedSumRaw, err := os.ReadFile(filepath.Join(rec1.RootfsDir, "data", "summary.json"))
	if err != nil {
		t.Fatalf("reading resumed summary.json: %v", err)
	}
	if !strings.Contains(string(resumedSumRaw), "+resumed+resumed") {
		t.Fatalf("expected suspended /data/workspace/turn-counter.txt to survive into resumed turn, got:\n%s", string(resumedSumRaw))
	}
}

func TestStage1LiveBYOConcurrentActors(t *testing.T) {
	cmdJSON := strings.TrimSpace(os.Getenv("KAKT_TEST_LIVE_BYO_CMD"))
	if cmdJSON == "" {
		t.Skip("KAKT_TEST_LIVE_BYO_CMD not set; skipping external unmodified BYO runtime concurrency test")
	}
	var cmdSlice []string
	if err := json.Unmarshal([]byte(cmdJSON), &cmdSlice); err != nil || len(cmdSlice) == 0 {
		t.Fatalf("invalid KAKT_TEST_LIVE_BYO_CMD: %v", err)
	}
	envJSON := strings.TrimSpace(os.Getenv("KAKT_TEST_LIVE_BYO_ENV"))
	var harnessEnv []any
	extraTargetEnv := map[string]string{}
	if envJSON != "" {
		var m map[string]string
		if err := json.Unmarshal([]byte(envJSON), &m); err != nil {
			t.Fatalf("invalid KAKT_TEST_LIVE_BYO_ENV: %v", err)
		}
		for k, v := range m {
			if k == "PYTHONPATH" {
				extraTargetEnv[k] = v
				continue
			}
			harnessEnv = append(harnessEnv, map[string]any{"name": k, "value": v})
		}
	}
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Fatalf("kagent artifacts not cached: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	digestImg := "registry.local/test/live-byo@sha256:" + strings.Repeat("c", 64)
	cfg := DefaultConfig()
	cfg.Name = "stage1-live-byo"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.S3 = S3Config{Buckets: []string{"workspaces"}}
	// The pool the Harness's substrate.workerPoolRef names.
	cfg.Kagent.WorkerPoolName = "default"
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {
			Command: cmdSlice,
			Workdir: strings.TrimSpace(os.Getenv("KAKT_TEST_LIVE_BYO_WORKDIR")),
			Env:     extraTargetEnv,
		},
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	packRef := pushTestOCIPack(t, emu.OCIRegistry.URL(), "packs/live", map[string]string{
		"agents/coord.md":          "# Coordinator\n",
		"definition.resolved.json": `{"name":"live-pack","nodes":[]}`,
		".pack-version":            "sha256:testlive",
	})
	ns := emu.Descriptor.Namespace

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("creating %s: %v", gvk.Kind, err)
		}
	}

	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "live-byo", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"env": harnessEnv,
			"workload": map[string]any{
				"image":   digestImg,
				"command": cmdSlice,
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://workspaces/snapshots"},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "live-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Unmodified BYO concurrency check",
			"plugins": []any{
				map[string]any{
					"skills": []any{"live"},
					"source": map[string]any{"oci": packRef},
				},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "live-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "live-byo"},
			"template":   map[string]any{"ref": map[string]any{"name": "live-tpl"}},
		},
	})

	deadline := time.Now().Add(60 * time.Second)
	for {
		agent := &unstructured.Unstructured{}
		agent.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"})
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "live-agent"}, agent); err == nil {
			conds, _, _ := unstructured.NestedSlice(agent.Object, "status", "conditions")
			ready := false
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if cm["type"] == "Ready" && cm["status"] == "True" {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
		if time.Now().After(deadline) {
			_ = emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "live-agent"}, agent)
			var ctrlLogs string
			if p := emu.Kagent.procs["kagent-controller"]; p != nil && p.log != nil {
				ctrlLogs = tailLines(p.log.String(), 60)
			}
			var tplStatuses []string
			emu.Kagent.bridge.mu.Lock()
			for k, tr := range emu.Kagent.bridge.templates {
				tplStatuses = append(tplStatuses, fmt.Sprintf("%s => %v", k, tr.Proto.GetStatus()))
			}
			emu.Kagent.bridge.mu.Unlock()
			t.Fatalf("timed out waiting for live-agent Ready=True\nagent.status=%+v\ntemplates=%v\nkagent-controller logs:\n%s", agent.Object["status"], tplStatuses, ctrlLogs)
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(300 * time.Millisecond):
		}
	}

	ctrlAddr := strings.TrimPrefix(emu.Descriptor.Endpoints.KagentAPI, "http://")
	kcc, err := grpc.NewClient(ctrlAddr, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})))
	if err != nil {
		t.Fatalf("dialing controller: %v", err)
	}
	defer kcc.Close()

	for _, reqID := range []string{"live-session-1", "live-session-2"} {
		var reqBytes []byte
		reqBytes = protowire.AppendTag(reqBytes, 5, protowire.BytesType)
		reqBytes = protowire.AppendBytes(reqBytes, encodeResourceRef(ns, "live-agent"))
		reqBytes = protowire.AppendTag(reqBytes, 3, protowire.BytesType)
		reqBytes = protowire.AppendString(reqBytes, reqID)
		var respBytes []byte
		if err := kcc.Invoke(ctx, "/kagent.api.v1.SessionService/CreateSession", reqBytes, &respBytes); err != nil {
			t.Fatalf("CreateSession(%s): %v", reqID, err)
		}
	}

	ateActors, err := emu.Kagent.bridge.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil {
		t.Fatalf("ListActors: %v", err)
	}
	if len(ateActors.GetActors()) < 2 {
		t.Fatalf("expected 2 concurrent live BYO actors, got %d", len(ateActors.GetActors()))
	}

	// Boot BOTH unmodified BYO runtime Actors concurrently side by side.
	var wg sync.WaitGroup
	resumeErrs := make(chan error, len(ateActors.GetActors()))
	for _, a := range ateActors.GetActors() {
		aName := a.GetMetadata().GetName()
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			if _, err := emu.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
				Actor: &ateapipb.ObjectRef{Atespace: ns, Name: name},
			}); err != nil {
				resumeErrs <- fmt.Errorf("ResumeActor(%s): %w", name, err)
			}
		}(aName)
	}
	wg.Wait()
	close(resumeErrs)
	for rErr := range resumeErrs {
		if rErr != nil {
			t.Fatal(rErr)
		}
	}

	// Verify BOTH are live simultaneously, materialized /config/config.json, /data/kagent/bootstrap/bundle.pb, and /data/workspace!
	firstActor := ateActors.GetActors()[0].GetMetadata().GetName()
	for _, a := range ateActors.GetActors() {
		name := a.GetMetadata().GetName()
		rec := emu.Kagent.bridge.actors[keyNSName(ns, name)]
		if rec.Proc == nil || !rec.Proc.running() {
			t.Fatalf("expected live BYO actor %s to be running concurrently", name)
		}
		for _, mustExist := range []string{
			filepath.Join(rec.RootfsDir, "config", "config.json"),
			filepath.Join(rec.RootfsDir, "config", "agent-card.json"),
			filepath.Join(rec.RootfsDir, "data", "kagent", "bootstrap", "bundle.pb"),
		} {
			if _, err := os.Stat(mustExist); err != nil {
				t.Fatalf("actor %s missing materialized %s: %v", name, mustExist, err)
			}
		}
		if err := os.WriteFile(filepath.Join(rec.RootfsDir, "data", "turn-marker.txt"), []byte("persisted-"+name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Suspend + resume first Actor and confirm /data/turn-marker.txt survives!
	if _, err := emu.Kagent.bridge.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: firstActor},
	}); err != nil {
		t.Fatalf("SuspendActor: %v", err)
	}
	if _, err := emu.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: firstActor},
	}); err != nil {
		t.Fatalf("ResumeActor: %v", err)
	}
	rec1 := emu.Kagent.bridge.actors[keyNSName(ns, firstActor)]
	b, err := os.ReadFile(filepath.Join(rec1.RootfsDir, "data", "turn-marker.txt"))
	if err != nil || string(b) != "persisted-"+firstActor {
		t.Fatalf("expected /data/turn-marker.txt to survive suspend/resume, got %q err=%v", string(b), err)
	}
}

func TestKagentFollowupsShimLogsAndGateway(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	actorBin := compileTestGoActorBinary(t)

	// Prepare a local git repository outside Actor rootfs to verify `git clone <repo> /data/...`.
	seedRepo := filepath.Join(tmpDir, "seed-repo")
	if err := os.MkdirAll(seedRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "kakt-test"},
		{"config", "user.email", "test@kamarkat.local"},
	} {
		if out, gErr := runGitTestCmd(t, seedRepo, nil, args...); gErr != nil {
			t.Fatalf("git %v: %v (%s)", args, gErr, out)
		}
	}
	if err := os.WriteFile(filepath.Join(seedRepo, "hello.txt"), []byte("hello-clone\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, gErr := runGitTestCmd(t, seedRepo, nil, "add", "hello.txt"); gErr != nil {
		t.Fatalf("git add: %v (%s)", gErr, out)
	}
	if out, gErr := runGitTestCmd(t, seedRepo, nil, "commit", "-q", "-m", "initial"); gErr != nil {
		t.Fatalf("git commit: %v (%s)", gErr, out)
	}

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"actorJwtPresent":true,"resolvedIdentity":true}`))
	}))
	defer upstreamSrv.Close()
	upParsed, _ := url.Parse(upstreamSrv.URL)
	upstreamOrigin := fmt.Sprintf("http://localhost:%s", upParsed.Port())

	mainImg := "registry.local/test/followups-main@sha256:" + strings.Repeat("c", 64)
	shellImg := "registry.local/test/followups-shell@sha256:" + strings.Repeat("d", 64)
	crashGoldenImg := "registry.local/test/followups-crash@sha256:" + strings.Repeat("e", 64)

	shellActorScript := `set -eu
echo "ACTOR_STDOUT_MARKER_OK"
echo "ACTOR_STDERR_MARKER_OK" >&2

# Repro 1 + 2 + 3 + 4 via python3 (even if python3 is a pyenv shebang shim)
python3 - <<'PY'
import os, sqlite3, subprocess
with open("/data/a.txt", "w") as f:
    f.write("ok")
c = sqlite3.connect("/data/s.db")
c.execute("create table if not exists t(x)")
c.execute("insert into t values('v1')")
c.commit()
c.close()
subprocess.run(["/usr/bin/python3", "-c", "import sqlite3; c=sqlite3.connect(\"/data/s_sys.db\"); c.execute(\"create table if not exists t(x)\"); c.commit()"], check=True)
subprocess.run(["/usr/bin/git", "init", "-q", "/data/r_sys"], check=True)
if os.path.exists("/opt/homebrew/bin/git"):
    subprocess.run(["/opt/homebrew/bin/git", "clone", "-q", os.environ["TEST_SEED_REPO"], "/data/c_brew"], check=True)
subprocess.run(["/usr/bin/git", "clone", "-q", os.environ["TEST_SEED_REPO"], "/data/c_sys"], env={"PATH": "/usr/bin:/bin"}, check=True)
PY

# Repro 2c: /usr/bin/sqlite3 directly under /bin/sh
/usr/bin/sqlite3 /data/s_cli.db "create table if not exists t(x); insert into t values(9);"
touch /data/shell_actor_done

# Serve :80 (TCP/gRPC placeholder) + /readyz on :8081 so WakeupProbe passes cleanly while log endpoints are inspected.
exec python3 -c '
import http.server, socket
g = socket.socket()
g.bind(("127.0.0.1", 80))
g.listen(5)
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers(); self.wfile.write(b"ok")
    def log_message(self, *a): pass
http.server.HTTPServer(("127.0.0.1", 8081), H).serve_forever()
'
`

	cfg := DefaultConfig()
	cfg.Name = "kagent-followups"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.S3 = S3Config{Buckets: []string{"workspaces"}}
	// The pool the Harness's substrate.workerPoolRef names.
	cfg.Kagent.WorkerPoolName = "default"
	cfg.ImageMap = map[string]ImageTarget{
		mainImg: {
			Command: []string{actorBin},
			Env: map[string]string{
				"TEST_UPSTREAM_URL": upstreamOrigin,
			},
		},
		shellImg: {
			Command: []string{"/bin/sh", "-c", shellActorScript},
			Env: map[string]string{
				"TEST_SEED_REPO": seedRepo,
			},
			// The script runs the host's python3: a contained Actor reads only what its image declares.
			Mounts: []HostMountSpec{{Path: hostPythonRoot(t), ReadOnly: true}, {Path: seedRepo, ReadOnly: true}},
		},
		crashGoldenImg: {
			Command: []string{"/bin/sh", "-c", "echo GOLDEN_CRASH_STDOUT_MARKER; echo GOLDEN_CRASH_STDERR_MARKER >&2; exit 42"},
		},
	}

	stateDir := filepath.Join(tmpDir, "emu-state")
	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// 1. Verify KAKT_KAGENT_GATEWAY_URL points to Controller HTTP A2A gateway (NOT gRPC RouterURL).
	bindings := EnvMap(emu.Descriptor)
	if bindings["KAKT_KAGENT_GATEWAY_URL"] == "" || bindings["KAKT_KAGENT_GATEWAY_URL"] != emu.Descriptor.Endpoints.KagentAPI {
		t.Fatalf("expected KAKT_KAGENT_GATEWAY_URL (%q) == KagentAPI (%q)", bindings["KAKT_KAGENT_GATEWAY_URL"], emu.Descriptor.Endpoints.KagentAPI)
	}
	if bindings["KAGENT_GATEWAY_URL"] != bindings["KAKT_KAGENT_GATEWAY_URL"] {
		t.Fatalf("expected KAGENT_GATEWAY_URL (%q) == KAKT_KAGENT_GATEWAY_URL (%q)", bindings["KAGENT_GATEWAY_URL"], bindings["KAKT_KAGENT_GATEWAY_URL"])
	}
	if bindings["KAKT_KAGENT_ATEAPI_URL"] == "" || bindings["KAKT_KAGENT_ATEAPI_URL"] != emu.Descriptor.Endpoints.KagentAteapi || !strings.HasPrefix(bindings["KAKT_KAGENT_ATEAPI_URL"], "https://") {
		t.Fatalf("expected KAKT_KAGENT_ATEAPI_URL (%q) == https endpoint (%q)", bindings["KAKT_KAGENT_ATEAPI_URL"], emu.Descriptor.Endpoints.KagentAteapi)
	}
	if bindings["KAKT_KAGENT_ROUTER_URL"] == "" || bindings["KAKT_KAGENT_ROUTER_URL"] != emu.Descriptor.Endpoints.KagentRouter || !strings.HasPrefix(bindings["KAKT_KAGENT_ROUTER_URL"], "https://") {
		t.Fatalf("expected KAKT_KAGENT_ROUTER_URL (%q) == https endpoint (%q)", bindings["KAKT_KAGENT_ROUTER_URL"], emu.Descriptor.Endpoints.KagentRouter)
	}
	if bindings["KAGENT_ATEAPI_URL"] != bindings["KAKT_KAGENT_ATEAPI_URL"] {
		t.Fatalf("expected KAGENT_ATEAPI_URL (%q) == KAKT_KAGENT_ATEAPI_URL (%q)", bindings["KAGENT_ATEAPI_URL"], bindings["KAKT_KAGENT_ATEAPI_URL"])
	}

	ns := emu.Descriptor.Namespace
	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("creating %s: %v", gvk.Kind, err)
		}
	}

	packRef := pushTestOCIPack(t, emu.OCIRegistry.URL(), "packs/followups", map[string]string{
		"pack/PROMPT.md": "# Followups Test Pack",
	})

	// Create Agent/AgentTemplate using mainImg to verify A2A Gateway URL end-to-end.
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "gw-harness", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"workload": map[string]any{
				"image":   mainImg,
				"command": []any{"test-actor"},
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://workspaces/snapshots"},
			},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "gw-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Gateway A2A test agent",
			"plugins":     []any{map[string]any{"skills": []any{"demo"}, "source": map[string]any{"oci": packRef}}},
		},
	})
	createCR(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "gw-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "gw-harness"},
			"template":   map[string]any{"ref": map[string]any{"name": "gw-tpl"}},
		},
	})

	// Wait for gw-agent Ready=True.
	deadline := time.Now().Add(45 * time.Second)
	for {
		agent := &unstructured.Unstructured{}
		agent.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"})
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "gw-agent"}, agent); err == nil {
			conds, _, _ := unstructured.NestedSlice(agent.Object, "status", "conditions")
			ready := false
			for _, c := range conds {
				cm, _ := c.(map[string]any)
				if cm["type"] == "Ready" && cm["status"] == "True" {
					ready = true
					break
				}
			}
			if ready {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for gw-agent Ready=True")
		}
		time.Sleep(250 * time.Millisecond)
	}

	// Verify A2A agent card & JSON-RPC POST against KAKT_KAGENT_GATEWAY_URL (NOT gRPC 415).
	gwURL := strings.TrimRight(bindings["KAKT_KAGENT_GATEWAY_URL"], "/")
	cardURL := fmt.Sprintf("%s/agents/%s/gw-agent/.well-known/agent-card.json", gwURL, ns)
	cardResp, err := http.Get(cardURL)
	if err != nil {
		t.Fatalf("GET %s failed: %v", cardURL, err)
	}
	cardBody, _ := io.ReadAll(cardResp.Body)
	_ = cardResp.Body.Close()
	if cardResp.StatusCode != http.StatusOK || !strings.Contains(string(cardBody), `"name"`) {
		t.Fatalf("expected 200 JSON agent-card from %s, got %d: %s", cardURL, cardResp.StatusCode, string(cardBody))
	}

	callerTokBytes, err := os.ReadFile(bindings["KAKT_KAGENT_CALLER_TOKEN_FILE"])
	if err != nil {
		t.Fatalf("reading caller token: %v", err)
	}
	callerTok := strings.TrimSpace(string(callerTokBytes))
	a2aPostURL := fmt.Sprintf("%s/agents/%s/gw-agent", gwURL, ns)
	a2aReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, a2aPostURL, strings.NewReader(`{"jsonrpc":"2.0","id":"1","method":"message/send","params":{"message":{"messageId":"m1","role":"user","parts":[{"kind":"text","text":"ping"}]}}}`))
	a2aReq.Header.Set("Content-Type", "application/json")
	a2aReq.Header.Set("Authorization", "Bearer "+callerTok)
	a2aResp, err := http.DefaultClient.Do(a2aReq)
	if err != nil {
		t.Fatalf("POST %s failed: %v", a2aPostURL, err)
	}
	a2aBody, _ := io.ReadAll(a2aResp.Body)
	_ = a2aResp.Body.Close()
	if a2aResp.StatusCode == http.StatusUnsupportedMediaType || strings.Contains(string(a2aBody), "invalid gRPC request content-type") {
		t.Fatalf("KAKT_KAGENT_GATEWAY_URL still hitting raw gRPC router (%d): %s", a2aResp.StatusCode, string(a2aBody))
	}

	// 2. Test SIP tools, SQLite3 (pyenv + system python + /usr/bin/sqlite3), git clone under Actor shim + live Actor HTTP logs.
	shellTpl := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{Atespace: ns, Name: "shell-repro-tpl"},
		Containers: []*ateapipb.Container{
			{Name: "runtime", Image: shellImg},
		},
	}
	if _, err := emu.Kagent.bridge.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{ActorTemplate: shellTpl}); err != nil {
		t.Fatalf("CreateActorTemplate(shell-repro-tpl): %v", err)
	}
	shellActorName := "shell-repro-actor"
	if _, err := emu.Kagent.bridge.CreateActor(ctx, &ateapipb.CreateActorRequest{
		Actor: &ateapipb.Actor{
			Metadata:      &ateapipb.ResourceMetadata{Atespace: ns, Name: shellActorName},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ns, Name: "shell-repro-tpl"},
		},
	}); err != nil {
		t.Fatalf("CreateActor(%s): %v", shellActorName, err)
	}
	if _, err := emu.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: shellActorName},
	}); err != nil {
		t.Fatalf("ResumeActor(%s) failed: %v\nlogs:\n%s", shellActorName, err, emu.Kagent.ActorLogs(ns, shellActorName))
	}

	shellRec := emu.Kagent.bridge.actors[keyNSName(ns, shellActorName)]
	for _, mustFile := range []string{
		"a.txt",
		"s.db",
		"s_sys.db",
		"s_cli.db",
		"r_sys/.git/HEAD",
		"c_sys/hello.txt",
		"shell_actor_done",
	} {
		p := filepath.Join(shellRec.RootfsDir, "data", mustFile)
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected actor rootfs file %s (%s): %v\nactor logs:\n%s", mustFile, p, err, emu.Kagent.ActorLogs(ns, shellActorName))
		}
	}
	if _, err := os.Stat("/opt/homebrew/bin/git"); err == nil {
		p := filepath.Join(shellRec.RootfsDir, "data", "c_brew", "hello.txt")
		if _, sErr := os.Stat(p); sErr != nil {
			t.Fatalf("expected /data/c_brew/hello.txt from /opt/homebrew/bin/git clone: %v\nactor logs:\n%s", sErr, emu.Kagent.ActorLogs(ns, shellActorName))
		}
	}
	if _, err := os.Stat("/data/a.txt"); err == nil {
		t.Fatalf("actor write leaked to host /data/a.txt!")
	}

	// Verify Actor stdout/stderr readable via HTTP endpoints and on disk.
	ctrlURL := strings.TrimRight(emu.Descriptor.Endpoints.Control, "/")
	for _, logEndpoint := range []string{
		fmt.Sprintf("%s/__emu/logs/%s/%s", ctrlURL, ns, shellActorName),
		fmt.Sprintf("%s/__emu/logs/actors/%s/%s", ctrlURL, ns, shellActorName),
		fmt.Sprintf("%s/__emu/actors/%s/%s/logs", ctrlURL, ns, shellActorName),
	} {
		lResp, lErr := http.Get(logEndpoint)
		if lErr != nil {
			t.Fatalf("GET %s failed: %v", logEndpoint, lErr)
		}
		lBody, _ := io.ReadAll(lResp.Body)
		_ = lResp.Body.Close()
		if lResp.StatusCode != http.StatusOK || !strings.Contains(string(lBody), "ACTOR_STDOUT_MARKER_OK") || !strings.Contains(string(lBody), "ACTOR_STDERR_MARKER_OK") {
			t.Fatalf("GET %s expected actor stdout+stderr markers, got %d: %s", logEndpoint, lResp.StatusCode, string(lBody))
		}
	}
	// Verify exported ateapi Control endpoint over TLS (ListActors + MintActorJwt).
	ateTLS, err := grpccreds.NewClientTLSFromFile(emu.Descriptor.CACertPath, "")
	if err != nil {
		t.Fatalf("loading CA cert for ateapi TLS client: %v", err)
	}
	ateTarget := strings.TrimPrefix(bindings["KAKT_KAGENT_ATEAPI_URL"], "https://")
	ateConn, err := grpc.NewClient(ateTarget, grpc.WithTransportCredentials(ateTLS))
	if err != nil {
		t.Fatalf("dialing exported ateapi %q: %v", ateTarget, err)
	}
	defer func() { _ = ateConn.Close() }()
	ateClient := ateapipb.NewControlClient(ateConn)
	listedActors, err := ateClient.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil {
		t.Fatalf("ateapi ListActors over exported endpoint failed: %v", err)
	}
	foundShellActor := false
	for _, a := range listedActors.GetActors() {
		if a.GetMetadata().GetName() == shellActorName {
			foundShellActor = true
			break
		}
	}
	if !foundShellActor {
		t.Fatalf("expected %s in ateapi ListActors response, got %d actors", shellActorName, len(listedActors.GetActors()))
	}
	minted, err := ateClient.MintActorJwt(ctx, &ateapipb.MintActorJwtRequest{
		Actor:     &ateapipb.ObjectRef{Atespace: ns, Name: shellActorName},
		Audiences: []string{"waypoint-sdk", "kagent-agent-info"},
	})
	if err != nil || minted.GetActorJwt() == "" {
		t.Fatalf("ateapi MintActorJwt over exported endpoint failed: jwt=%q err=%v", minted.GetActorJwt(), err)
	}

	// Delete Actor and confirm persistent log remains on disk and via HTTP.
	if _, err := emu.Kagent.bridge.DeleteActor(ctx, &ateapipb.DeleteActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: shellActorName},
	}); err != nil {
		t.Fatalf("DeleteActor(%s): %v", shellActorName, err)
	}
	diskLogPath := ActorLogFilePath(stateDir, ns, shellActorName)
	diskBytes, err := os.ReadFile(diskLogPath)
	if err != nil || !strings.Contains(string(diskBytes), "ACTOR_STDOUT_MARKER_OK") {
		t.Fatalf("expected persistent actor log on disk at %s after DeleteActor: err=%v", diskLogPath, err)
	}

	// 3. Crashed golden warmup keeps readable stdout/stderr on disk and HTTP even after temp golden actor cleanup.
	crashTpl := &ateapipb.ActorTemplate{
		Metadata: &ateapipb.ResourceMetadata{Atespace: ns, Name: "crash-golden-tpl"},
		Containers: []*ateapipb.Container{
			{Name: "runtime", Image: crashGoldenImg},
		},
	}
	if _, err := emu.Kagent.bridge.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{ActorTemplate: crashTpl}); err != nil {
		t.Fatalf("CreateActorTemplate(crash-golden-tpl): %v", err)
	}

	var goldenErrMsg string
	crashDeadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(crashDeadline) {
		got, gErr := emu.Kagent.bridge.GetActorTemplate(ctx, &ateapipb.GetActorTemplateRequest{
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ns, Name: "crash-golden-tpl"},
		})
		if gErr == nil && got.GetStatus().GetGoldenSnapshotStatus().GetErrorMessage() != "" {
			goldenErrMsg = got.GetStatus().GetGoldenSnapshotStatus().GetErrorMessage()
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if goldenErrMsg == "" {
		t.Fatalf("timed out waiting for crashed golden warmup error status")
	}
	goldenName := "crash-golden-tpl-golden"
	goldenDiskPath := ActorLogFilePath(stateDir, ns, goldenName)
	goldenDiskBytes, err := os.ReadFile(goldenDiskPath)
	if err != nil || !strings.Contains(string(goldenDiskBytes), "GOLDEN_CRASH_STDOUT_MARKER") || !strings.Contains(string(goldenDiskBytes), "GOLDEN_CRASH_STDERR_MARKER") {
		t.Fatalf("expected crashed golden warmup logs persisted at %s, got err=%v content=%q", goldenDiskPath, err, string(goldenDiskBytes))
	}
	for _, gEndpoint := range []string{
		fmt.Sprintf("%s/__emu/logs/%s/%s", ctrlURL, ns, goldenName),
		fmt.Sprintf("%s/__emu/logs/actors/%s/%s", ctrlURL, ns, goldenName),
	} {
		gResp, gErr := http.Get(gEndpoint)
		if gErr != nil {
			t.Fatalf("GET %s failed: %v", gEndpoint, gErr)
		}
		gBody, _ := io.ReadAll(gResp.Body)
		_ = gResp.Body.Close()
		if gResp.StatusCode != http.StatusOK || !strings.Contains(string(gBody), "GOLDEN_CRASH_STDOUT_MARKER") || !strings.Contains(string(gBody), "GOLDEN_CRASH_STDERR_MARKER") {
			t.Fatalf("GET %s expected crashed golden logs, got %d: %s", gEndpoint, gResp.StatusCode, string(gBody))
		}
	}

	actorsResp, err := http.Get(ctrlURL + "/__emu/actors")
	if err != nil {
		t.Fatalf("GET /__emu/actors failed: %v", err)
	}
	actorsBody, _ := io.ReadAll(actorsResp.Body)
	_ = actorsResp.Body.Close()
	if actorsResp.StatusCode != http.StatusOK || !strings.Contains(string(actorsBody), goldenName) || !strings.Contains(string(actorsBody), shellActorName) {
		t.Fatalf("GET /__emu/actors expected persisted actor summaries, got %d: %s", actorsResp.StatusCode, string(actorsBody))
	}
}

// hostPythonRoot is the directory a test image declares for the host's python3: a pyenv shim needs its whole pyenv
// root (shims, libexec and versions), any other python3 its installation root.
func hostPythonRoot(t *testing.T) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skipf("python3 is not on PATH: %v", err)
	}
	if i := strings.Index(py, "/.pyenv/"); i >= 0 {
		return py[:i+len("/.pyenv")]
	}
	real, err := filepath.EvalSymlinks(py)
	if err != nil {
		t.Fatalf("resolving %s: %v", py, err)
	}
	return filepath.Dir(filepath.Dir(real))
}
