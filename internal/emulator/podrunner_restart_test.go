package emulator

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRestartAppAfterFailedStart(t *testing.T) {
	tmp := t.TempDir()
	failFlag := filepath.Join(tmp, "fail.flag")

	apiPy := `import os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

if os.path.exists(os.environ["FAIL_FLAG"]):
    print("BOOM_FAIL_START", flush=True)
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

	yamlCfg := fmt.Sprintf(`name: restart-failed-test
namespace: restart-failed-ns
tenantId: tenant-rf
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
`, failFlag)

	cfgPath := filepath.Join(tmp, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	emu, err := Start(ctx, cfg, filepath.Join(tmp, "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// 1. Break the app command and restart -> must fail, naming the app and its log.
	if err := os.WriteFile(failFlag, []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := emu.RestartApp(ctx, "api"); err == nil {
		t.Fatalf("expected RestartApp to fail when app exits 1")
	} else if !strings.Contains(err.Error(), "api") || !strings.Contains(err.Error(), "BOOM_FAIL_START") {
		t.Fatalf("expected RestartApp failure to name app and log, got: %v", err)
	}

	// Ensure Pod reached PodFailed (Terminated container state) before fixing and restarting.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pod corev1.Pod
		if gErr := emu.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: "app-api"}, &pod); gErr == nil {
			if pod.Status.Phase == corev1.PodFailed {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 2. Fix the app command and restart again -> must succeed with Restarted=true and running app.
	if err := os.Remove(failFlag); err != nil {
		t.Fatal(err)
	}
	res, err := emu.RestartApp(ctx, "api")
	if err != nil {
		t.Fatalf("RestartApp after failed start failed: %v", err)
	}
	if !res.Restarted || res.PID <= 0 {
		t.Fatalf("unexpected RestartAppResult: %+v", res)
	}

	healthURL := fmt.Sprintf("http://127.0.0.1:%d/healthz", res.Ports["http"])
	resp, err := http.Get(healthURL)
	if err != nil {
		t.Fatalf("GET %s: %v", healthURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on %s, got %d", healthURL, resp.StatusCode)
	}
}
