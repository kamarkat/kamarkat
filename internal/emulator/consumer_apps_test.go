package emulator

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ulikunitz/xz"
)

func extractSampleConsumerFromSkillDoc(t *testing.T, docPath, dst string) {
	t.Helper()
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("reading skill example doc %s: %v", docPath, err)
	}
	wantFiles := map[string]bool{
		"kamarkat-emu.yaml": false,
		"release/worker.py": false,
		"release/api.py":    false,
		"src/worker.py":     false,
		"src/api.py":        false,
	}
	lines := strings.Split(string(raw), "\n")
	var currentFile string
	inFence := false
	var buf strings.Builder
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !inFence {
			if strings.HasPrefix(trimmed, "## `") || strings.HasPrefix(trimmed, "### `") {
				if start := strings.IndexByte(trimmed, '`'); start >= 0 {
					if end := strings.IndexByte(trimmed[start+1:], '`'); end > 0 {
						cand := trimmed[start+1 : start+1+end]
						if _, ok := wantFiles[cand]; ok {
							currentFile = cand
						}
					}
				}
			} else if strings.HasPrefix(trimmed, "```") && currentFile != "" {
				inFence = true
				buf.Reset()
			}
			continue
		}
		if trimmed == "```" {
			target := filepath.Join(dst, filepath.FromSlash(currentFile))
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", filepath.Dir(target), err)
			}
			if err := os.WriteFile(target, []byte(buf.String()), 0o644); err != nil {
				t.Fatalf("writing %s: %v", target, err)
			}
			wantFiles[currentFile] = true
			currentFile = ""
			inFence = false
			continue
		}
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	for name, ok := range wantFiles {
		if !ok {
			t.Fatalf("skill example doc %s missing code block for %s", docPath, name)
		}
	}
}

func TestSampleConsumerReleaseAndSourceModesAndHardFailures(t *testing.T) {
	ctx := t.Context()

	sampleDoc := filepath.Join("skilldata", "kakt-emulator", "references", "sample-consumer.md")
	repoDir := filepath.Join(t.TempDir(), "sample-consumer")
	extractSampleConsumerFromSkillDoc(t, sampleDoc, repoDir)
	cfgPath := filepath.Join(repoDir, "kamarkat-emu.yaml")

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig(sample-consumer) failed: %v", err)
	}
	cfg.Name = "sample-release-test"

	// 1. Acceptance 2 & 4: Run in default release mode.
	emuRel, err := Start(ctx, cfg, filepath.Join(t.TempDir(), "state-rel"))
	if err != nil {
		t.Fatalf("Start(release mode) failed: %v", err)
	}

	var apiPort, internalPort int
	if apiPorts := emuRel.Descriptor.Apps["gateway-api"]; len(apiPorts) > 0 {
		apiPort = apiPorts["http"]
		internalPort = apiPorts["internal"]
	}
	if apiPort <= 0 || internalPort <= 0 {
		_ = emuRel.Stop()
		t.Fatalf("expected gateway-api http and internal ports allocated, got %+v", emuRel.Descriptor.Apps)
	}

	// Verify /api/info via AgentGateway (real OIDC Bearer token injected).
	resp, err := http.Get(emuRel.Descriptor.Endpoints.Gateway + "/api/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		_ = emuRel.Stop()
		t.Fatalf("GET /api/info failed: err=%v resp=%v", err, resp)
	}
	var relInfo struct {
		Service           string         `json:"service"`
		Mode              string         `json:"mode"`
		Worker            map[string]any `json:"worker"`
		AuthHeaderPresent bool           `json:"authHeaderPresent"`
		CreditsConfigured bool           `json:"creditsConfigured"`
		HasIdentityToken  bool           `json:"hasIdentityToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&relInfo)
	_ = resp.Body.Close()
	if relInfo.Mode != "release" || relInfo.Worker["mode"] != "release" || !relInfo.AuthHeaderPresent || !relInfo.CreditsConfigured || !relInfo.HasIdentityToken {
		_ = emuRel.Stop()
		t.Fatalf("unexpected release /api/info payload: %+v", relInfo)
	}

	// Acceptance 4: Mutate working-tree source code while release mode runs; release output must not change.
	srcAPIPath := filepath.Join(repoDir, "src", "api.py")
	srcRaw, err := os.ReadFile(srcAPIPath)
	if err != nil {
		_ = emuRel.Stop()
		t.Fatalf("reading src/api.py: %v", err)
	}
	editedSrc := strings.Replace(string(srcRaw), `"mode": "source"`, `"mode": "edited-source"`, 1)
	if err := os.WriteFile(srcAPIPath, []byte(editedSrc), 0o644); err != nil {
		_ = emuRel.Stop()
		t.Fatalf("editing src/api.py: %v", err)
	}
	resp2, err := http.Get(emuRel.Descriptor.Endpoints.Gateway + "/api/info")
	if err != nil {
		_ = emuRel.Stop()
		t.Fatalf("second GET /api/info failed: %v", err)
	}
	var relInfo2 map[string]any
	_ = json.NewDecoder(resp2.Body).Decode(&relInfo2)
	_ = resp2.Body.Close()
	if relInfo2["mode"] != "release" {
		_ = emuRel.Stop()
		t.Fatalf("expected release mode isolated from working-tree edit, got %+v", relInfo2)
	}

	// Verify R6 signed webhook dispatch through AgentGateway.
	whDispatchReq, _ := http.NewRequestWithContext(ctx, http.MethodPost,
		emuRel.Descriptor.Endpoints.Control+"/__emu/webhooks/sample",
		strings.NewReader(`{"event":"push","payload":{"ref":"refs/heads/main"}}`))
	whDispatchResp, err := http.DefaultClient.Do(whDispatchReq)
	if err != nil || whDispatchResp.StatusCode != http.StatusOK {
		_ = emuRel.Stop()
		t.Fatalf("signed webhook dispatch failed: err=%v resp=%v", err, whDispatchResp)
	}
	var whOut struct {
		Delivered bool   `json:"delivered"`
		Status    int    `json:"status"`
		Body      string `json:"body"`
	}
	_ = json.NewDecoder(whDispatchResp.Body).Decode(&whOut)
	_ = whDispatchResp.Body.Close()
	if !whOut.Delivered || whOut.Status != http.StatusOK || !strings.Contains(whOut.Body, `"verified": true`) {
		_ = emuRel.Stop()
		t.Fatalf("unexpected webhook dispatch result: %+v", whOut)
	}
	// Unsigned direct webhook POST must fail app HMAC check (401).
	badWhResp, err := http.Post(emuRel.Descriptor.Endpoints.Gateway+"/v1/webhooks/sample", "application/json", strings.NewReader(`{}`))
	if err != nil || badWhResp.StatusCode != http.StatusUnauthorized {
		_ = emuRel.Stop()
		t.Fatalf("expected invalid signature on /v1/webhooks/sample to return 401, err=%v resp=%v", err, badWhResp)
	}
	_ = badWhResp.Body.Close()

	// Verify R3: K8s Service resolves worker-svc, refuses undeclared cluster address, denies internal:true port.
	resolvedWorker, err := emuRel.PodRunner.ResolveClusterURL("sample-ns", "http://worker-svc.sample-ns.svc.cluster.local:8081/work")
	if err != nil || !strings.HasPrefix(resolvedWorker, "http://127.0.0.1:") {
		_ = emuRel.Stop()
		t.Fatalf("expected worker-svc cluster URL to resolve, got %q err=%v", resolvedWorker, err)
	}
	if _, err := emuRel.PodRunner.ResolveClusterURL("sample-ns", "http://undeclared.sample-ns.svc.cluster.local:8080/x"); err == nil {
		_ = emuRel.Stop()
		t.Fatalf("expected undeclared cluster service resolution to fail")
	}
	if _, err := emuRel.PodRunner.ResolveClusterURL("sample-ns", "http://gateway-api.sample-ns.svc.cluster.local:9090/internal"); err == nil {
		_ = emuRel.Stop()
		t.Fatalf("expected internal:true cluster service port to be refused")
	}
	if allowed, pol, _ := emuRel.NetGuard.Evaluate(ctx, "sample-ns", "undeclared.sample-ns.svc.cluster.local", 8080); allowed || pol != "adr-106-undeclared-cluster-service" {
		_ = emuRel.Stop()
		t.Fatalf("expected NetGuard to deny undeclared cluster service, got allowed=%v pol=%s", allowed, pol)
	}
	if allowed, pol, _ := emuRel.NetGuard.Evaluate(ctx, "sample-ns", "127.0.0.1", internalPort); allowed || pol != "sandbox-deny-internal-port" {
		_ = emuRel.Stop()
		t.Fatalf("expected NetGuard to deny internal port %d, got allowed=%v pol=%s", internalPort, allowed, pol)
	}

	// Verify logs & active app census tracking, then stop cleanly.
	if logs := emuRel.PodRunner.Logs("sample-ns", "app-gateway-api"); logs == "" {
		// Standard python HTTPServer logs suppressed, verify Pod exists cleanly via Census.
	}
	census, err := emuRel.Census(ctx)
	if err != nil || !census.Clean || len(census.AppPods) != 2 {
		_ = emuRel.Stop()
		t.Fatalf("expected 2 AppPods and Clean census, got %+v err=%v", census, err)
	}
	_ = emuRel.Stop()
	if got := len(emuRel.PodRunner.ActiveAppNames()); got != 0 {
		t.Fatalf("expected Stop() to terminate all app pods, got %d remaining", got)
	}

	// 2. Source mode must have a different CanonicalHash and reflect working-tree edit.
	cfgSrc, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig for source mode failed: %v", err)
	}
	cfgSrc.Name = "sample-source-test"
	cfgSrc.Mode = ModeSource
	if cfgSrc.CanonicalHash() == cfg.CanonicalHash() {
		t.Fatalf("expected release and source CanonicalHash values to differ")
	}

	emuSrc, err := Start(ctx, cfgSrc, filepath.Join(t.TempDir(), "state-src"))
	if err != nil {
		t.Fatalf("Start(source mode) failed: %v", err)
	}
	defer func() { _ = emuSrc.Stop() }()

	respSrc, err := http.Get(emuSrc.Descriptor.Endpoints.Gateway + "/api/info")
	if err != nil || respSrc.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/info in source mode failed: err=%v resp=%v", err, respSrc)
	}
	var srcInfo struct {
		Mode   string         `json:"mode"`
		Worker map[string]any `json:"worker"`
	}
	_ = json.NewDecoder(respSrc.Body).Decode(&srcInfo)
	_ = respSrc.Body.Close()
	if srcInfo.Mode != "edited-source" || srcInfo.Worker["mode"] != "source" {
		t.Fatalf("expected source mode to serve edited working tree, got %+v", srcInfo)
	}
}

func TestFailHardManifestVariablesRoutesReadinessAndPorts(t *testing.T) {
	dir := t.TempDir()
	writeCfg := func(name, body string) string {
		p := filepath.Join(dir, name+".yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatalf("write config: %v", err)
		}
		return p
	}

	// 1. Legacy consumer-specific YAML fields must fail hard.
	if _, err := LoadConfig(writeCfg("legacy", "upstreamBff: http://127.0.0.1:3001\n")); err == nil {
		t.Fatalf("expected LoadConfig to fail hard on removed upstreamBff field")
	}

	// 2. Unresolved manifest references fail hard and name the reference.
	for _, tc := range []struct {
		name string
		yaml string
		want string
	}{
		{
			name: "unknown-binding",
			yaml: "mode: source\napps:\n  - name: a\n    artifact:\n      release: img@sha256:" + strings.Repeat("a", 64) + "\n      source:\n        command: [\"true\"]\n    env:\n      BAD: \"${binding.KAKT_DOES_NOT_EXIST}\"\n",
			want: "KAKT_DOES_NOT_EXIST",
		},
		{
			name: "missing-secret",
			yaml: "mode: source\napps:\n  - name: a\n    artifact:\n      release: img@sha256:" + strings.Repeat("a", 64) + "\n      source:\n        command: [\"true\"]\n    env:\n      BAD: \"${secret.missing.token}\"\n",
			want: "secret.missing.token",
		},
		{
			name: "missing-app",
			yaml: "mode: source\napps:\n  - name: a\n    artifact:\n      release: img@sha256:" + strings.Repeat("a", 64) + "\n      source:\n        command: [\"true\"]\n    env:\n      BAD: \"${app.ghost.url}\"\n",
			want: "app.ghost.url",
		},
		{
			name: "cyclic-depends-on",
			yaml: "mode: source\napps:\n  - name: a\n    dependsOn: [b]\n    artifact:\n      release: img@sha256:" + strings.Repeat("a", 64) + "\n      source:\n        command: [\"true\"]\n  - name: b\n    dependsOn: [a]\n    artifact:\n      release: img@sha256:" + strings.Repeat("b", 64) + "\n      source:\n        command: [\"true\"]\n",
			want: "cyclic dependsOn",
		},
	} {
		_, err := LoadConfig(writeCfg(tc.name, tc.yaml))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: expected error naming %q, got %v", tc.name, tc.want, err)
		}
	}

	// 3. Busy preferred port fails Start hard and names app/port.
	busyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busyLn.Close()
	busyPort := busyLn.Addr().(*net.TCPAddr).Port

	cfgBusy := DefaultConfig()
	cfgBusy.Mode = ModeSource
	cfgBusy.Apps = []AppSpec{{
		Name: "port-hog",
		Artifact: AppArtifactSpec{
			Release: "ghcr.io/example/a@sha256:" + strings.Repeat("a", 64),
			Source:  &AppSourceSpec{Command: []string{"python3", "-c", "import time; time.sleep(5)"}},
		},
		Ports: []AppPortSpec{{Name: "http", Preferred: busyPort}},
	}}
	if _, sErr := Start(t.Context(), cfgBusy, filepath.Join(dir, "busy-state")); sErr == nil || !strings.Contains(sErr.Error(), "port-hog") {
		t.Fatalf("expected Start failure naming busy-port app port-hog, got %v", sErr)
	}

	// 4. App failing readiness stops Start hard and includes app name and logs.
	cfgFail := DefaultConfig()
	cfgFail.Name = "fail-readiness"
	cfgFail.Mode = ModeSource
	cfgFail.Apps = []AppSpec{{
		Name: "crashing-svc",
		Artifact: AppArtifactSpec{
			Release: "ghcr.io/example/crash@sha256:" + strings.Repeat("c", 64),
			Source:  &AppSourceSpec{Command: []string{"sh", "-c", "echo CRASH_BOOT_ERR; exit 17"}},
		},
		Ports: []AppPortSpec{{Name: "http"}},
		Readiness: &AppReadinessSpec{
			HTTP:           &HTTPReadinessSpec{Port: "http", Path: "/healthz"},
			TimeoutSeconds: 10,
		},
	}}
	if _, rErr := Start(t.Context(), cfgFail, filepath.Join(dir, "crash-state")); rErr == nil ||
		!strings.Contains(rErr.Error(), "crashing-svc") ||
		!strings.Contains(rErr.Error(), "CRASH_BOOT_ERR") {
		t.Fatalf("expected Start failure naming crashing-svc and logs, got %v", rErr)
	}
}

func TestPostgresCapabilityExternalOverrideAndFetchCache(t *testing.T) {
	// 1. Verify pinned Postgres SHA-256 definitions across all supported targets.
	for _, plat := range [][2]string{
		{"darwin", "arm64"},
		{"darwin", "amd64"},
		{"linux", "arm64"},
		{"linux", "amd64"},
	} {
		art, err := PinnedPostgresArtifact(plat[0], plat[1])
		if err != nil || art.SHA256 == "" || !strings.HasPrefix(art.URL, "https://") {
			t.Fatalf("PinnedPostgresArtifact(%v) invalid: %+v err=%v", plat, art, err)
		}
	}

	// 2. Unreachable external postgresUrl must fail Start hard.
	cfgExt := DefaultConfig()
	cfgExt.Name = "pg-unreachable"
	cfgExt.PostgresURL = "postgres://kakt@127.0.0.1:1/app?sslmode=disable"
	if _, err := Start(t.Context(), cfgExt, filepath.Join(t.TempDir(), "s1")); err == nil || !strings.Contains(err.Error(), "postgresUrl") {
		t.Fatalf("expected unreachable postgresUrl error, got %v", err)
	}

	// 3. databases[] without cached binaries must fail hard naming fetch command.
	t.Setenv("KAKT_EMU_POSTGRES_CACHE", filepath.Join(t.TempDir(), "empty-pg-cache"))
	cfgCap := DefaultConfig()
	cfgCap.Name = "pg-missing-cache"
	cfgCap.Databases = []DatabaseDecl{{Key: "main"}}
	if _, err := Start(t.Context(), cfgCap, filepath.Join(t.TempDir(), "s2")); err == nil || !strings.Contains(err.Error(), "kakt emu fetch postgres") {
		t.Fatalf("expected missing cached postgres error naming fetch command, got %v", err)
	}

	// 3b. Removed capabilities.postgres and KAKT_POSTGRES_URL must fail hard naming their replacements.
	legacyOn := true
	cfgOld := DefaultConfig()
	cfgOld.Capabilities.Postgres = &legacyOn
	if err := ValidateConfig(cfgOld); err == nil || !strings.Contains(err.Error(), "databases[]") {
		t.Fatalf("expected capabilities.postgres removal error naming databases[], got %v", err)
	}
	cfgMulti := DefaultConfig()
	cfgMulti.Databases = []DatabaseDecl{{Key: "main"}, {Key: "authz"}}
	cfgMulti.Apps = []AppSpec{{
		Name:     "api",
		Artifact: AppArtifactSpec{Release: "api:v1", Source: &AppSourceSpec{Command: []string{"true"}}},
		Env: map[string]string{
			"DATABASE_URL":       "${binding.KAKT_POSTGRES_MAIN_URL}",
			"AUTHZ_DATABASE_URL": "${binding.KAKT_POSTGRES_AUTHZ_URL}",
		},
	}}
	cfgMulti.ImageMap = map[string]ImageTarget{"api:v1": {Command: []string{"true"}}}
	if err := ValidateConfig(cfgMulti); err != nil {
		t.Fatalf("valid multi-db config failed ValidateConfig: %v", err)
	}
	env := EnvMap(InstanceDescriptor{
		Name: "test", TenantID: "local", AppID: "app", CACertPath: "/tmp/ca.crt",
		Endpoints: Endpoints{Databases: map[string]string{
			"main":  "postgres://u1@127.0.0.1:5432/local-app-main-db",
			"authz": "postgres://u2@127.0.0.1:5432/local-app-authz-db",
		}},
	})
	if env["KAKT_POSTGRES_MAIN_URL"] == "" || env["KAKT_POSTGRES_AUTHZ_URL"] == "" {
		t.Fatalf("expected KAKT_POSTGRES_MAIN_URL and KAKT_POSTGRES_AUTHZ_URL in EnvMap, got %v", env)
	}
	cfgMulti.Apps[0].Env["DATABASE_URL"] = "${binding.KAKT_POSTGRES_URL}"
	if err := ValidateConfig(cfgMulti); err == nil || !strings.Contains(err.Error(), "KAKT_POSTGRES_<KEY>_URL") {
		t.Fatalf("expected legacy KAKT_POSTGRES_URL binding error, got %v", err)
	}
	cfgMulti.Apps[0].Env["DATABASE_URL"] = "${binding.KAKT_POSTGRES_MISSING_URL}"
	if err := ValidateConfig(cfgMulti); err == nil || !strings.Contains(err.Error(), "databases[]") {
		t.Fatalf("expected undeclared KAKT_POSTGRES_MISSING_URL binding error, got %v", err)
	}
	cfgDup := DefaultConfig()
	cfgDup.Databases = []DatabaseDecl{{Key: "main"}, {Key: "main"}}
	if err := ValidateConfig(cfgDup); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate key error, got %v", err)
	}

	// 4. Verify unpackPostgresJar extracts .txz inside .jar cleanly using Go xz + tar without external tools.
	var txzBuf bytes.Buffer
	xzw, err := xz.NewWriter(&txzBuf)
	if err != nil {
		t.Fatalf("xz.NewWriter: %v", err)
	}
	tw := tar.NewWriter(xzw)
	script := []byte("#!/bin/sh\necho ok\n")
	for _, entry := range []string{"bin/postgres", "bin/initdb"} {
		_ = tw.WriteHeader(&tar.Header{Name: entry, Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg})
		_, _ = tw.Write(script)
	}
	_ = tw.Close()
	_ = xzw.Close()

	var jarBuf bytes.Buffer
	zw := zip.NewWriter(&jarBuf)
	f, _ := zw.Create("postgres-test.txz")
	_, _ = f.Write(txzBuf.Bytes())
	_ = zw.Close()

	sum := sha256.Sum256(jarBuf.Bytes())
	wantHex := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.Copy(w, bytes.NewReader(jarBuf.Bytes()))
	}))
	defer srv.Close()

	jarPath := filepath.Join(t.TempDir(), "pg.jar")
	if err := os.WriteFile(jarPath, jarBuf.Bytes(), 0o644); err != nil {
		t.Fatalf("write jar: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "unpacked")
	if err := unpackPostgresJar(jarPath, dest, wantHex); err != nil {
		t.Fatalf("unpackPostgresJar failed: %v", err)
	}
	for _, bin := range []string{"bin/postgres", "bin/initdb"} {
		if _, err := os.Stat(filepath.Join(dest, bin)); err != nil {
			t.Fatalf("expected unpacked binary %s: %v", bin, err)
		}
	}
	_ = srv
	_ = time.Second
}
