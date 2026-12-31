package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestTarball(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, body := range files {
		data := []byte(body)
		hdr := &tar.Header{
			Name: "package/" + name,
			Mode: 0o755,
			Size: int64(len(data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func startMockUpstreamNPM(t *testing.T) *httptest.Server {
	t.Helper()
	tgz := buildTestTarball(t, map[string]string{
		"package.json": `{"name":"@mock/upstream-only","version":"1.0.0","main":"index.js"}`,
		"index.js":     `module.exports = { source: "upstream-mock" };`,
	})
	s1 := sha1.Sum(tgz)
	s512 := sha512.Sum512(tgz)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(s512[:])
	shasum := hex.EncodeToString(s1[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/@mock/upstream-only", "/@mock%2fupstream-only", "/@mock%2Fupstream-only":
			doc := map[string]any{
				"name":      "@mock/upstream-only",
				"dist-tags": map[string]string{"latest": "1.0.0"},
				"versions": map[string]any{
					"1.0.0": map[string]any{
						"name":    "@mock/upstream-only",
						"version": "1.0.0",
						"main":    "index.js",
						"dist": map[string]any{
							"tarball":   srv.URL + "/@mock/upstream-only/-/upstream-only-1.0.0.tgz",
							"shasum":    shasum,
							"integrity": integrity,
						},
					},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(doc)
		case "/@mock/upstream-only/-/upstream-only-1.0.0.tgz":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(tgz)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func runNPMCmd(t *testing.T, dir string, extraEnv []string, bin string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), extraEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %v failed: %v\n%s", bin, args, err, string(out))
	}
	return string(out)
}

func TestNPMRegistryPublishInstallFallbackAndPersistence(t *testing.T) {
	if _, err := exec.LookPath("npm"); err != nil {
		t.Skip("npm CLI not installed")
	}
	upstream := startMockUpstreamNPM(t)
	stateDir := t.TempDir()

	reg, err := newNPMRegistryWithUpstream(stateDir, upstream.URL, upstream.Client())
	if err != nil {
		t.Fatalf("newNPMRegistryWithUpstream: %v", err)
	}
	srv := httptest.NewServer(reg.Handler())
	t.Cleanup(srv.Close)
	reg.SetEndpoint(srv.URL)

	// Verify /-/ping
	pingResp, err := http.Get(srv.URL + "/-/ping")
	if err != nil {
		t.Fatalf("GET /-/ping: %v", err)
	}
	_ = pingResp.Body.Close()
	if pingResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /-/ping, got %d", pingResp.StatusCode)
	}

	// Publish a local-only package via `npm publish`
	pkgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(pkgDir, "package.json"), []byte(`{
  "name": "@local/test-tool",
  "version": "1.2.3",
  "main": "index.js",
  "bin": { "test-tool": "./bin.js" }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "index.js"), []byte(`module.exports = { ok: true, version: "1.2.3" };`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "bin.js"), []byte("#!/usr/bin/env node\nconsole.log('LOCAL_TOOL_OK');\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hostPort := strings.TrimPrefix(srv.URL, "http://")
	userConfig := filepath.Join(t.TempDir(), ".npmrc")
	if err := os.WriteFile(userConfig, []byte(fmt.Sprintf("registry=%s\n//%s/:_authToken=emu-token\n", srv.URL, hostPort)), 0o644); err != nil {
		t.Fatal(err)
	}

	cacheDir := filepath.Join(t.TempDir(), "npm-cache")
	npmEnv := []string{
		"npm_config_registry=" + srv.URL,
		"NPM_CONFIG_REGISTRY=" + srv.URL,
		// pnpm 11 reads its settings from pnpm_config_* only, as the emulator tells it.
		"pnpm_config_registry=" + srv.URL,
		"npm_config_userconfig=" + userConfig,
		"npm_config_cache=" + cacheDir,
	}

	runNPMCmd(t, pkgDir, npmEnv, "npm", "publish", "--registry", srv.URL)

	// Install local package + upstream fallback package via `npm install`
	consumerDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(consumerDir, "package.json"), []byte(`{"name":"consumer","version":"0.0.1","private":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	runNPMCmd(t, consumerDir, npmEnv, "npm", "install", "@local/test-tool@1.2.3", "@mock/upstream-only@1.0.0")

	out := runNPMCmd(t, consumerDir, npmEnv, "node", "-e", "console.log(require('@local/test-tool').version + ':' + require('@mock/upstream-only').source)")
	if !strings.Contains(out, "1.2.3:upstream-mock") {
		t.Fatalf("unexpected node require output: %q", out)
	}

	// Test `pnpm install` if pnpm is available
	if _, err := exec.LookPath("pnpm"); err == nil {
		pnpmDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(pnpmDir, "package.json"), []byte(`{"name":"pnpm-consumer","version":"0.0.1","private":true,"packageManager":"pnpm@11.1.3"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		pnpmEnv := append(npmEnv, "PNPM_HOME="+filepath.Join(t.TempDir(), "pnpm-home"))
		runNPMCmd(t, pnpmDir, pnpmEnv, "pnpm", "add", "@local/test-tool@1.2.3", "@mock/upstream-only@1.0.0")
	}

	// Test `npx -p <pkg>@<version>` through the GitHub stand-in npx shim
	if _, err := exec.LookPath("npx"); err == nil {
		shimDir := t.TempDir()
		shimPath := filepath.Join(shimDir, "npx")
		if err := os.WriteFile(shimPath, []byte(npxShimScript), 0o755); err != nil {
			t.Fatal(err)
		}
		overridesPath := filepath.Join(t.TempDir(), "overrides.json")
		if err := os.WriteFile(overridesPath, []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		shimEnv := append(npmEnv,
			"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
			"KAKT_NPM_REGISTRY="+srv.URL,
			"KAKT_GITHUB_PACKAGE_OVERRIDES="+overridesPath,
		)
		npxOut := runNPMCmd(t, t.TempDir(), shimEnv, shimPath, "-y", "-p", "@local/test-tool@1.2.3", "test-tool")
		if !strings.Contains(npxOut, "LOCAL_TOOL_OK") {
			t.Fatalf("unexpected npx shim output: %q", npxOut)
		}
	}

	// Simulate restart (`down` + `up` on same stateDir without --fresh)
	srv.Close()
	reg2, err := newNPMRegistryWithUpstream(stateDir, upstream.URL, upstream.Client())
	if err != nil {
		t.Fatalf("restart newNPMRegistryWithUpstream: %v", err)
	}
	srv2 := httptest.NewServer(reg2.Handler())
	t.Cleanup(srv2.Close)
	reg2.SetEndpoint(srv2.URL)

	resp, err := http.Get(srv2.URL + "/@local/test-tool")
	if err != nil {
		t.Fatalf("GET after restart: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for persisted package after restart, got %d", resp.StatusCode)
	}

	// Fresh stateDir must not contain the published package
	regFresh, err := newNPMRegistryWithUpstream(t.TempDir(), upstream.URL, upstream.Client())
	if err != nil {
		t.Fatalf("fresh newNPMRegistryWithUpstream: %v", err)
	}
	srvFresh := httptest.NewServer(regFresh.Handler())
	t.Cleanup(srvFresh.Close)
	regFresh.SetEndpoint(srvFresh.URL)

	respFresh, err := http.Get(srvFresh.URL + "/@local/test-tool")
	if err != nil {
		t.Fatalf("GET on fresh stateDir: %v", err)
	}
	_ = respFresh.Body.Close()
	if respFresh.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on fresh stateDir, got %d", respFresh.StatusCode)
	}
}
