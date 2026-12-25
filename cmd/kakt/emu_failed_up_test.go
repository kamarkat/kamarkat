package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEmuFailedUpAndOrphanServe(t *testing.T) {
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "kakt")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build kakt: %v\n%s", err, string(out))
	}

	homeDir := filepath.Join(tmp, "home")
	cacheDir := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnv := append(os.Environ(),
		"HOME="+homeDir,
		"XDG_CACHE_HOME="+cacheDir,
		"XDG_CONFIG_HOME="+filepath.Join(tmp, "config"),
	)

	failFlag := filepath.Join(tmp, "fail.flag")
	if err := os.WriteFile(failFlag, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}

	apiPy := `import os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

if os.path.exists(os.environ["FAIL_FLAG"]):
    print("FAIL_DURING_START", flush=True)
    sys.exit(1)

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(tmp, "api.py"), []byte(apiPy), 0o644); err != nil {
		t.Fatal(err)
	}

	instName := fmt.Sprintf("failup-%d", time.Now().UnixNano())
	yamlCfg := fmt.Sprintf(`name: %s
namespace: failup-ns
tenantId: tenant-fu
appId: demo
mode: source

apps:
  - name: api
    identity: api-sa
    artifact:
      release: "ghcr.io/example/api@sha256:2222222222222222222222222222222222222222222222222222222222222222"
      source:
        command: ["python3", "${repo}/api.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8080
    env:
      FAIL_FLAG: %q
    readiness:
      http:
        port: http
        path: /healthz

routes:
  - path: /api/
    target:
      app: api
      port: http
    auth: none
`, instName, failFlag)

	cfgPath := filepath.Join(tmp, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}

	runKakt := func(args ...string) (string, error) {
		c := exec.Command(bin, args...)
		c.Env = baseEnv
		out, err := c.CombinedOutput()
		return string(out), err
	}

	// 1. Failed `up`: app exits during start -> `up` fails naming the app, nothing remains running.
	out, err := runKakt("emu", "up", "--name", instName, "--config", cfgPath, "--mode", "source")
	if err == nil {
		t.Fatalf("expected failed up, got success:\n%s", out)
	}
	if !strings.Contains(out, "api") || !strings.Contains(out, "FAIL_DURING_START") {
		t.Fatalf("expected up error to name app and log, got:\n%s", out)
	}
	stOut, stErr := runKakt("emu", "status")
	if stErr != nil {
		t.Fatalf("emu status after failed up: %v\n%s", stErr, stOut)
	}
	if strings.Contains(stOut, instName) {
		t.Fatalf("expected no running instance after failed up, status:\n%s", stOut)
	}

	// 2. Fix app and run `up` again -> succeeds on the same state directory.
	if err := os.Remove(failFlag); err != nil {
		t.Fatal(err)
	}
	upOut, upErr := runKakt("emu", "up", "--name", instName, "--config", cfgPath, "--mode", "source")
	if upErr != nil {
		t.Fatalf("second up failed: %v\n%s", upErr, upOut)
	}
	t.Cleanup(func() { _, _ = runKakt("emu", "down", "--name", instName, "--purge") })

	downOut, downErr := runKakt("emu", "down", "--name", instName)
	if downErr != nil {
		t.Fatalf("emu down: %v\n%s", downErr, downOut)
	}

	// 3. Orphan `serve` (started directly without descriptor): `status` lists it and `down` stops it.
	stateDir := filepath.Join(tmp, "orphan-state")
	orphanCmd := exec.Command(bin, "emu", "serve", "--name", instName, "--state-dir", stateDir, "--config", cfgPath, "--mode", "source")
	orphanCmd.Env = baseEnv
	if err := orphanCmd.Start(); err != nil {
		t.Fatalf("start orphan serve: %v", err)
	}
	t.Cleanup(func() {
		if orphanCmd.Process != nil {
			_ = orphanCmd.Process.Kill()
			_ = orphanCmd.Wait()
		}
	})

	// Wait until `status` sees the instance (alive=false or true).
	seen := false
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		s, sErr := runKakt("emu", "status")
		if sErr == nil && strings.Contains(s, instName) {
			seen = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !seen {
		t.Fatalf("expected `kakt emu status` to list running serve for %q", instName)
	}

	dOut, dErr := runKakt("emu", "down", "--name", instName)
	if dErr != nil {
		t.Fatalf("down on orphan serve failed: %v\n%s", dErr, dOut)
	}
	if !strings.Contains(dOut, "stopped "+instName) {
		t.Fatalf("expected `stopped %s`, got:\n%s", instName, dOut)
	}

	sAfter, _ := runKakt("emu", "status")
	if strings.Contains(sAfter, instName) {
		t.Fatalf("expected %q gone from status after down, got:\n%s", instName, sAfter)
	}
}
