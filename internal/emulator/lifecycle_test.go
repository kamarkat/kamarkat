package emulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

func mustDecodeJSONResp(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decoding response JSON: %v", err)
	}
	return out
}

func TestRestartSingleAppPreservesOtherAppsAndState(t *testing.T) {
	tmp := t.TempDir()
	hasPG := false
	if _, err := ResolveCachedPostgresDir(Config{}); err == nil {
		hasPG = true
	}

	versionFile := filepath.Join(tmp, "api_version.txt")
	if err := os.WriteFile(versionFile, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	apiPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()
VER_FILE = os.environ["VERSION_FILE"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        ver = open(VER_FILE).read().strip()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"app": "api", "version": ver, "pid": PID}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	workerPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"app": "worker", "pid": PID}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(tmp, "api.py"), []byte(apiPy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "worker.py"), []byte(workerPy), 0o644); err != nil {
		t.Fatal(err)
	}

	dbBlock := ""
	if hasPG {
		dbBlock = "databases:\n  - key: main\n"
	}
	yamlCfg := fmt.Sprintf(`name: restart-app-test
namespace: restart-ns
tenantId: tenant-r
appId: demo
mode: source

capabilities:
  github: true

%sapps:
  - name: worker
    identity: worker-sa
    artifact:
      release: "ghcr.io/example/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/worker.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8081
    readiness:
      http:
        port: http
        path: /healthz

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
      VERSION_FILE: %q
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
  - path: /worker/
    target:
      app: worker
      port: http
    auth: none

github:
  orgs:
    - login: org-one
      installationId: 501
`, dbBlock, versionFile)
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

	if hasPG {
		if err := execPostgresSQL(ctx, emu.Descriptor.Endpoints.Databases["main"], `CREATE TABLE items (id int primary key, val text); INSERT INTO items VALUES (1, 'keep-me');`); err != nil {
			t.Fatalf("seed postgres: %v", err)
		}
	}

	// Mutate GitHub stand-in + gateway S3 before restart.
	emu.Gateway.S3.Put("keep/key", []byte("s3-survives"))
	gw := emu.Descriptor.Endpoints.Gateway
	resp, err := http.Get(gw + "/api/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/info before restart: err=%v resp=%v", err, resp)
	}
	apiBefore := mustDecodeJSONResp(t, resp)
	resp, err = http.Get(gw + "/worker/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /worker/info before restart: err=%v resp=%v", err, resp)
	}
	workerBefore := mustDecodeJSONResp(t, resp)
	if apiBefore["version"] != "v1" {
		t.Fatalf("expected api v1, got %v", apiBefore)
	}

	// Update api code on disk & restart ONLY api.
	if err := os.WriteFile(versionFile, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	rResp, err := http.Post(emu.Descriptor.Endpoints.Control+"/__emu/apps/api/restart", "application/json", nil)
	if err != nil {
		t.Fatalf("POST restart failed: %v", err)
	}
	restartOut := mustDecodeJSONResp(t, rResp)
	if rResp.StatusCode != http.StatusOK || restartOut["restarted"] != true {
		t.Fatalf("unexpected restart status=%d body=%v", rResp.StatusCode, restartOut)
	}

	// Unknown app must return 404.
	r404, err := http.Post(emu.Descriptor.Endpoints.Control+"/__emu/apps/does-not-exist/restart", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = r404.Body.Close()
	if r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown app restart, got %d", r404.StatusCode)
	}

	// api serves v2 with a NEW pid; worker kept the EXACT SAME pid.
	resp, err = http.Get(gw + "/api/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/info after restart: err=%v resp=%v", err, resp)
	}
	apiAfter := mustDecodeJSONResp(t, resp)
	if apiAfter["version"] != "v2" {
		t.Fatalf("expected api v2 after restart, got %v", apiAfter)
	}
	if apiAfter["pid"] == apiBefore["pid"] {
		t.Fatalf("expected new pid for restarted api, still %v", apiAfter["pid"])
	}

	resp, err = http.Get(gw + "/worker/info")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /worker/info after restart: err=%v resp=%v", err, resp)
	}
	workerAfter := mustDecodeJSONResp(t, resp)
	if workerAfter["pid"] != workerBefore["pid"] {
		t.Fatalf("expected worker pid %v unchanged, got %v", workerBefore["pid"], workerAfter["pid"])
	}
	if got, ok := emu.Gateway.S3.Get("keep/key"); !ok || string(got) != "s3-survives" {
		t.Fatalf("expected S3 data to survive app restart, got %q (%v)", string(got), ok)
	}
	if hasPG {
		var cnt int
		if err := execPostgresSQL(ctx, emu.Descriptor.Endpoints.Databases["main"], `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM items WHERE id=1 AND val='keep-me') THEN RAISE EXCEPTION 'missing row'; END IF; END $$;`); err != nil {
			t.Fatalf("postgres data lost after app restart: %v (cnt=%d)", err, cnt)
		}
	}
}

func TestRecycleSingleSandboxPreservesWorkspaceAndOtherSandboxes(t *testing.T) {
	tmp := t.TempDir()
	packFile := filepath.Join(tmp, "pack-tool.txt")
	if err := os.WriteFile(packFile, []byte("tool-v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	sandboxPy := `import json, os, urllib.parse
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()
# Capture pack content at sandbox startup (simulating pack fetch on boot).
PACK_TOOL = open(os.environ["PACK_FILE"]).read().strip()
WS_DIR = os.environ["WORKSPACE_DIR"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        if self.path.startswith("/info"):
            ws_file = os.path.join(WS_DIR, "notes.txt")
            notes = open(ws_file).read() if os.path.exists(ws_file) else ""
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({"pid": PID, "packTool": PACK_TOOL, "notes": notes, "wsDir": WS_DIR}).encode())
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n).decode()
        with open(os.path.join(WS_DIR, "notes.txt"), "w") as f:
            f.write(body)
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"saved")

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(tmp, "sandbox.py"), []byte(sandboxPy), 0o644); err != nil {
		t.Fatal(err)
	}

	sandboxImg := "ghcr.io/example/sandbox@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	cfg := DefaultConfig()
	cfg.Name = "recycle-sb-test"
	cfg.Namespace = "sb-ns"
	cfg.TenantID = "tenant-sb"
	cfg.AppID = "demo"
	cfg.RepoDir = tmp
	cfg.ImageMap = map[string]ImageTarget{
		sandboxImg: {
			Command: []string{"python3", "${repo}/sandbox.py"},
			Workdir: "${repo}",
			Env:     map[string]string{"PACK_FILE": packFile},
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	emu, err := Start(ctx, cfg, filepath.Join(tmp, "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	createSandboxEJ := func(name, wsID string) {
		t.Helper()
		ej := &computev1alpha1.EphemeralJob{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: cfg.Namespace,
				Labels:    map[string]string{"compute.nutgraf.in/ephemeraljob-name": name},
			},
			Spec: computev1alpha1.EphemeralJobSpec{
				Mode:               computev1alpha1.ModeService,
				Image:              sandboxImg,
				PlacementClass:     "home",
				IdentityToken:      &computev1alpha1.IdentityToken{Audience: "sandbox-app"},
				IdleTimeoutSeconds: 300,
				Ports:              []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}},
				Service: &computev1alpha1.ServiceSpec{
					Type:  corev1.ServiceTypeNodePort,
					Ports: []corev1.ServicePort{{Name: "http", Port: 8000, TargetPort: intstr.FromInt(8000)}},
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8000)},
					},
				},
				WorkspacePersistence: &computev1alpha1.WorkspacePersistenceSpec{
					WorkspaceID: wsID,
					AppID:       cfg.AppID,
				},
			},
		}
		if err := emu.Client.Create(ctx, ej); err != nil {
			t.Fatalf("creating EphemeralJob %s: %v", name, err)
		}
	}

	waitSandboxHTTP := func(ejName string) string {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			var pods corev1.PodList
			if err := emu.Client.List(ctx, &pods, client.InNamespace(cfg.Namespace)); err == nil {
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Labels["compute.nutgraf.in/ephemeraljob-name"] == ejName && p.DeletionTimestamp.IsZero() && p.Status.Phase == corev1.PodRunning {
						if port := emu.PodRunner.AllocatedPort(cfg.Namespace, p.Name); port > 0 {
							url := fmt.Sprintf("http://127.0.0.1:%d", port)
							resp, rErr := http.Get(url + "/healthz")
							if rErr == nil {
								_ = resp.Body.Close()
								if resp.StatusCode == http.StatusOK {
									return url
								}
							}
						}
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		var ejState computev1alpha1.EphemeralJob
		_ = emu.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: ejName}, &ejState)
		var allPods corev1.PodList
		_ = emu.Client.List(ctx, &allPods, client.InNamespace(cfg.Namespace))
		var podSummaries []string
		for _, p := range allPods.Items {
			podSummaries = append(podSummaries, fmt.Sprintf("%s(phase=%s,port=%d,logs=%q)", p.Name, p.Status.Phase, emu.PodRunner.AllocatedPort(cfg.Namespace, p.Name), emu.PodRunner.Logs(cfg.Namespace, p.Name)))
		}
		t.Fatalf("timed out waiting for sandbox %s ready; ejPhase=%s ejMsg=%q pods=%v events=%+v", ejName, ejState.Status.Phase, ejState.Status.Message, podSummaries, emu.Events.List(""))
		return ""
	}

	createSandboxEJ("sandbox-s1", "ws-s1")
	createSandboxEJ("sandbox-s2", "ws-s2")
	u1 := waitSandboxHTTP("sandbox-s1")
	u2 := waitSandboxHTTP("sandbox-s2")

	// Write durable file into sandbox-s1 workspace.
	resp, err := http.Post(u1+"/write", "text/plain", strings.NewReader("hello-from-s1-v1"))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("POST write workspace failed: err=%v resp=%v", err, resp)
	}
	_ = resp.Body.Close()

	s1Before := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(u1 + "/info"); return r }())
	s2Before := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(u2 + "/info"); return r }())
	if s1Before["packTool"] != "tool-v1" || s1Before["notes"] != "hello-from-s1-v1" {
		t.Fatalf("unexpected s1 before recycle: %v", s1Before)
	}

	// Update pack tool, then recycle ONLY sandbox-s1 (passing session suffix "s1" too!).
	if err := os.WriteFile(packFile, []byte("tool-v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	recResp, err := http.Post(emu.Descriptor.Endpoints.Control+"/__emu/sandboxes/s1/recycle", "application/json", nil)
	if err != nil {
		t.Fatalf("POST recycle failed: %v", err)
	}
	recBody := mustDecodeJSONResp(t, recResp)
	if recResp.StatusCode != http.StatusOK || recBody["recycled"] != true || recBody["sandbox"] != "sandbox-s1" {
		t.Fatalf("unexpected recycle response status=%d body=%v", recResp.StatusCode, recBody)
	}

	// Verify sandbox-s1 EphemeralJob and Pod are gone while sandbox-s2 is untouched.
	var goneEJ computev1alpha1.EphemeralJob
	if gErr := emu.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: "sandbox-s1"}, &goneEJ); !apierrors.IsNotFound(gErr) {
		t.Fatalf("expected sandbox-s1 EphemeralJob deleted, got err=%v", gErr)
	}
	s2After := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(u2 + "/info"); return r }())
	if s2After["pid"] != s2Before["pid"] {
		t.Fatalf("expected sandbox-s2 pid %v untouched, got %v", s2Before["pid"], s2After["pid"])
	}

	// Simulate next message waking sandbox-s1: fetches updated tool-v2 AND keeps same workspace!
	createSandboxEJ("sandbox-s1", "ws-s1")
	u1New := waitSandboxHTTP("sandbox-s1")
	s1After := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(u1New + "/info"); return r }())
	if s1After["packTool"] != "tool-v2" {
		t.Fatalf("expected recycled sandbox-s1 to load tool-v2, got %v", s1After["packTool"])
	}
	if s1After["notes"] != "hello-from-s1-v1" {
		t.Fatalf("expected recycled sandbox-s1 to preserve workspace notes.txt, got %q", s1After["notes"])
	}
	if s1After["pid"] == s1Before["pid"] {
		t.Fatalf("expected new pid for recycled sandbox-s1")
	}

	// Also verify podOnly=true replaces the Pod in-place while preserving workspace.
	if err := os.WriteFile(packFile, []byte("tool-v3"), 0o644); err != nil {
		t.Fatal(err)
	}
	podOnlyResp, err := http.Post(emu.Descriptor.Endpoints.Control+"/__emu/sandboxes/sandbox-s1/recycle?podOnly=true", "application/json", nil)
	if err != nil {
		t.Fatalf("POST recycle?podOnly=true failed: %v", err)
	}
	podOnlyBody := mustDecodeJSONResp(t, podOnlyResp)
	if podOnlyResp.StatusCode != http.StatusOK || podOnlyBody["podOnly"] != true {
		t.Fatalf("unexpected podOnly recycle response status=%d body=%v", podOnlyResp.StatusCode, podOnlyBody)
	}
	deadline := time.Now().Add(20 * time.Second)
	var u1PodReplaced string
	for time.Now().Before(deadline) {
		cand := waitSandboxHTTP("sandbox-s1")
		info := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(cand + "/info"); return r }())
		if info["pid"] != s1After["pid"] {
			u1PodReplaced = cand
			if info["packTool"] != "tool-v3" || info["notes"] != "hello-from-s1-v1" {
				t.Fatalf("unexpected podOnly replacement info: %v", info)
			}
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if u1PodReplaced == "" {
		t.Fatalf("timed out waiting for podOnly replacement of sandbox-s1")
	}
}

func TestApplyChangedConfigRestartsOnlyAffectedAppsAndUpdatesCallers(t *testing.T) {
	tmp := t.TempDir()
	apiPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()
GREETING = os.environ.get("API_GREETING", "")

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"app": "api", "pid": PID, "greeting": GREETING}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	workerPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"app": "worker", "pid": PID}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(tmp, "api.py"), []byte(apiPy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "worker.py"), []byte(workerPy), 0o644); err != nil {
		t.Fatal(err)
	}

	privPEM := generateTestRSAPrivatePEM(t)
	cfg := DefaultConfig()
	cfg.Name = "apply-test"
	cfg.Namespace = "apply-ns"
	cfg.TenantID = "tenant-apply"
	cfg.AppID = "demo"
	cfg.Mode = "source"
	cfg.RepoDir = tmp
	cfg.Capabilities.GitHub = true
	cfg.GitHub.AppID = "1"
	cfg.GitHub.PrivateKey = privPEM
	cfg.GitHub.Orgs = []GitHubOrgConfig{{Login: "acme-v1", InstallationID: 1001}}
	cfg.Secrets = map[string]map[string]string{
		"app-env": {"GREETING": "hello-v1"},
	}
	cfg.Apps = []AppSpec{
		{
			Name: "api",
			Artifact: AppArtifactSpec{
				Release: "ghcr.io/example/api@sha256:4444444444444444444444444444444444444444444444444444444444444444",
				Source: &AppSourceSpec{
					Command: []string{"python3", "${repo}/api.py"},
					Workdir: "${repo}",
					Env:     map[string]string{"API_GREETING": "${secret.app-env.GREETING}"},
				},
			},
			Ports:     []AppPortSpec{{Name: "http", ContainerPort: 8000, Env: "PORT"}},
			Readiness: &AppReadinessSpec{HTTP: &HTTPReadinessSpec{Port: "http", Path: "/healthz"}},
		},
		{
			Name: "worker",
			Artifact: AppArtifactSpec{
				Release: "ghcr.io/example/worker@sha256:5555555555555555555555555555555555555555555555555555555555555555",
				Source: &AppSourceSpec{
					Command: []string{"python3", "${repo}/worker.py"},
					Workdir: "${repo}",
				},
			},
			Ports:     []AppPortSpec{{Name: "http", ContainerPort: 8001, Env: "PORT"}},
			Readiness: &AppReadinessSpec{HTTP: &HTTPReadinessSpec{Port: "http", Path: "/healthz"}},
		},
	}
	cfg.Routes = []RouteSpec{
		{Path: "/api/", Target: RouteTargetSpec{App: "api", Port: "http"}, StripPrefix: "/api", Auth: "none"},
		{Path: "/worker/", Target: RouteTargetSpec{App: "worker", Port: "http"}, StripPrefix: "/worker", Auth: "none"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	emu, err := Start(ctx, cfg, filepath.Join(tmp, "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	emu.Gateway.S3.Put("apply/keep", []byte("must-survive"))

	gw := emu.Descriptor.Endpoints.Gateway
	ctrl := emu.Descriptor.Endpoints.Control
	apiBefore := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(gw + "/api/info"); return r }())
	workerBefore := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(gw + "/worker/info"); return r }())
	if apiBefore["greeting"] != "hello-v1" {
		t.Fatalf("expected greeting hello-v1, got %v", apiBefore)
	}

	// Verify undeclared caller cannot mint token before apply.
	tokBefore, _ := http.Post(ctrl+"/__emu/auth/token", "application/json", strings.NewReader(`{"caller":"billing-svc","target":"api"}`))
	if tokBefore.StatusCode < 400 {
		t.Fatalf("expected undeclared caller failure before apply, got %d", tokBefore.StatusCode)
	}
	_ = tokBefore.Body.Close()

	// Modify Secrets (only touches api), Callers, GitHub Orgs, and add a new cron app + route.
	updatedCfg := cfg
	updatedCfg.Secrets = map[string]map[string]string{
		"app-env": {"GREETING": "hello-v2"},
	}
	updatedCfg.GitHub.Orgs = []GitHubOrgConfig{{Login: "acme-v1", InstallationID: 1001}, {Login: "acme-v2", InstallationID: 1002}}
	updatedCfg.Callers = []CallerSpec{{Name: "billing-svc", BackendDependencies: []string{"api"}}}
	updatedCfg.Apps = append(append([]AppSpec{}, cfg.Apps...), AppSpec{
		Name: "cron",
		Artifact: AppArtifactSpec{
			Release: "ghcr.io/example/cron@sha256:6666666666666666666666666666666666666666666666666666666666666666",
			Source: &AppSourceSpec{
				Command: []string{"python3", "${repo}/worker.py"},
				Workdir: "${repo}",
			},
		},
		Ports:     []AppPortSpec{{Name: "http", ContainerPort: 8002, Env: "PORT"}},
		Readiness: &AppReadinessSpec{HTTP: &HTTPReadinessSpec{Port: "http", Path: "/healthz"}},
	})
	updatedCfg.Routes = append(append([]RouteSpec{}, cfg.Routes...), RouteSpec{
		Path: "/cron/", Target: RouteTargetSpec{App: "cron", Port: "http"}, StripPrefix: "/cron", Auth: "none",
	})

	payloadBytes, _ := json.Marshal(updatedCfg)
	applyResp, err := http.Post(ctrl+"/__emu/apply", "application/json", bytes.NewReader(payloadBytes))
	if err != nil {
		t.Fatalf("POST /__emu/apply: %v", err)
	}
	applyBody := mustDecodeJSONResp(t, applyResp)
	if applyResp.StatusCode != http.StatusOK || applyBody["applied"] != true {
		t.Fatalf("unexpected apply response status=%d body=%v", applyResp.StatusCode, applyBody)
	}

	apiAfter := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(gw + "/api/info"); return r }())
	workerAfter := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(gw + "/worker/info"); return r }())
	cronAfter := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(gw + "/cron/info"); return r }())
	if apiAfter["greeting"] != "hello-v2" || apiAfter["pid"] == apiBefore["pid"] {
		t.Fatalf("expected api restarted with greeting=hello-v2 and new pid, got before=%v after=%v", apiBefore, apiAfter)
	}
	if workerAfter["pid"] != workerBefore["pid"] {
		t.Fatalf("expected unchanged worker pid %v, got %v", workerBefore["pid"], workerAfter["pid"])
	}
	if cronAfter["app"] != "worker" {
		t.Fatalf("expected newly added cron app responding, got %v", cronAfter)
	}

	// Declared caller now mints tokens cleanly.
	tokAfter, err := http.Post(ctrl+"/__emu/auth/token", "application/json", strings.NewReader(`{"caller":"billing-svc","target":"api"}`))
	if err != nil || tokAfter.StatusCode != http.StatusOK {
		t.Fatalf("expected billing-svc caller token after apply, err=%v status=%v", err, tokAfter)
	}
	_ = tokAfter.Body.Close()

	// New GitHub org acme-v2 is present.
	ghReq, _ := http.NewRequest(http.MethodGet, emu.Descriptor.Endpoints.GitHubAPI+"/app/installations/1002", nil)
	ghReq.Header.Set("Authorization", "Bearer "+signTestGitHubAppJWT(t, privPEM, "1"))
	ghInst, err := http.DefaultClient.Do(ghReq)
	if err != nil || ghInst.StatusCode != http.StatusOK {
		t.Fatalf("expected GitHub org acme-v2 installation after apply, err=%v resp=%v", err, ghInst)
	}
	_ = ghInst.Body.Close()

	// Immutable change returns 409 Conflict and preserves S3 + running worker.
	badCfg := updatedCfg
	badCfg.Capabilities.Billing = !badCfg.Capabilities.Billing
	badBytes, _ := json.Marshal(badCfg)
	badResp, err := http.Post(ctrl+"/__emu/apply", "application/json", bytes.NewReader(badBytes))
	if err != nil || badResp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 Conflict for immutable capability toggle, err=%v resp=%v", err, badResp)
	}
	_ = badResp.Body.Close()
	if got, ok := emu.Gateway.S3.Get("apply/keep"); !ok || string(got) != "must-survive" {
		t.Fatalf("expected S3 data intact after rejected apply, got %q (%v)", string(got), ok)
	}
}

func TestStopResumeAndSnapshotRestorePreserveAllState(t *testing.T) {
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")

	apiPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"pid": os.getpid()}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	sandboxPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

WS_DIR = os.environ["WORKSPACE_DIR"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        p = os.path.join(WS_DIR, "ws-note.txt")
        note = open(p).read() if os.path.exists(p) else ""
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"note": note}).encode())
    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n).decode()
        with open(os.path.join(WS_DIR, "ws-note.txt"), "w") as f:
            f.write(body)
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
	if err := os.WriteFile(filepath.Join(tmp, "sandbox.py"), []byte(sandboxPy), 0o644); err != nil {
		t.Fatal(err)
	}

	privPEM := generateTestRSAPrivatePEM(t)
	sandboxImg := "ghcr.io/example/sb@sha256:7777777777777777777777777777777777777777777777777777777777777777"
	cfg := DefaultConfig()
	cfg.Name = "resume-snap-test"
	cfg.Namespace = "snap-ns"
	cfg.TenantID = "tenant-snap"
	cfg.AppID = "demo"
	cfg.Mode = "source"
	cfg.RepoDir = tmp
	cfg.Capabilities.OpenFGA = true
	cfg.Capabilities.Credits = true
	cfg.Capabilities.Billing = true
	cfg.Capabilities.GitHub = true
	cfg.GitHub.AppID = "1"
	cfg.GitHub.PrivateKey = privPEM
	cfg.GitHub.Orgs = []GitHubOrgConfig{{Login: "acme-org", InstallationID: 1001}}
	cfg.ImageMap = map[string]ImageTarget{
		sandboxImg: {
			Command: []string{"python3", "${repo}/sandbox.py"},
			Workdir: "${repo}",
		},
	}
	cfg.Apps = []AppSpec{{
		Name: "api",
		Artifact: AppArtifactSpec{
			Release: "ghcr.io/example/api@sha256:8888888888888888888888888888888888888888888888888888888888888888",
			Source: &AppSourceSpec{
				Command: []string{"python3", "${repo}/api.py"},
				Workdir: "${repo}",
			},
		},
		Ports:     []AppPortSpec{{Name: "http", ContainerPort: 8000, Env: "PORT"}},
		Readiness: &AppReadinessSpec{HTTP: &HTTPReadinessSpec{Port: "http", Path: "/healthz"}},
	}}
	cfg.Routes = []RouteSpec{
		{Path: "/api/", Target: RouteTargetSpec{App: "api", Port: "http"}, StripPrefix: "/api", Auth: "none"},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	_, pgErr := ResolveCachedPostgresDir(cfg)
	hasPG := pgErr == nil
	if hasPG {
		cfg.Databases = []DatabaseDecl{{Key: "main"}}
	}

	ghDo := func(method, rawURL, tok string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, rawURL, rd)
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, rawURL, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// === Phase A: Start, populate every store, Stop (retain stateDir), and Resume ===
	emu1, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start emu1: %v", err)
	}
	cleanupEmu := emu1
	defer func() {
		if cleanupEmu != nil {
			_ = cleanupEmu.Stop()
		}
	}()

	if hasPG {
		if err := execPostgresSQL(ctx, emu1.Descriptor.Endpoints.Databases["main"], `CREATE TABLE IF NOT EXISTS snap_items (id INT PRIMARY KEY, val TEXT); INSERT INTO snap_items VALUES (1, 'before-stop');`); err != nil {
			t.Fatalf("seeding PG failed: %v", err)
		}
	}

	// Populate Gateway S3, Credits, Billing
	emu1.Gateway.S3.Put("state/s3", []byte("survives-stop"))
	if _, _, cErr := emu1.Gateway.Credits.PostTx("tx-1", CreditTxRequest{
		Reference: "tx-1",
		Postings: []struct {
			Source      string `json:"source"`
			Destination string `json:"destination"`
			Amount      int64  `json:"amount"`
			Asset       string `json:"asset"`
		}{{Source: "world", Destination: "acct:t1", Amount: 500, Asset: "CREDIT"}},
	}); cErr != nil {
		t.Fatalf("Credits PostTx failed: %v", cErr)
	}
	emu1.Gateway.Billing.PutPlan(map[string]any{"plan": map[string]any{"code": "pro-plan", "name": "Pro"}})

	// Populate OpenFGA
	fgaBase := emu1.Descriptor.Endpoints.OpenFGA
	fgaTok := emu1.Descriptor.OpenFGAToken
	code, storeResp := fgaDoJSON(t, http.MethodPost, fgaBase+"/stores", fgaTok, map[string]any{"name": "resume-authz"})
	if code >= 300 {
		t.Fatalf("CreateStore failed (%d): %+v", code, storeResp)
	}
	storeID := fmt.Sprint(storeResp["id"])
	modelBody := map[string]any{
		"schema_version": "1.1",
		"type_definitions": []any{
			map[string]any{"type": "user"},
			map[string]any{
				"type":      "doc",
				"relations": map[string]any{"viewer": map[string]any{"this": map[string]any{}}},
				"metadata":  map[string]any{"relations": map[string]any{"viewer": map[string]any{"directly_related_user_types": []any{map[string]any{"type": "user"}}}}},
			},
		},
	}
	code, modelResp := fgaDoJSON(t, http.MethodPost, fgaBase+"/stores/"+storeID+"/authorization-models", fgaTok, modelBody)
	if code >= 300 {
		t.Fatalf("WriteModel failed (%d): %+v", code, modelResp)
	}
	modelID := fmt.Sprint(modelResp["authorization_model_id"])
	code, _ = fgaDoJSON(t, http.MethodPost, fgaBase+"/stores/"+storeID+"/write", fgaTok, map[string]any{
		"authorization_model_id": modelID,
		"writes":                 map[string]any{"tuple_keys": []any{map[string]any{"user": "user:alice", "relation": "viewer", "object": "doc:readme"}}},
	})
	if code >= 300 {
		t.Fatalf("OpenFGA write failed (%d)", code)
	}

	// Populate GitHub stand-in (repo + release + uploaded asset)
	ghAPI := emu1.Descriptor.Endpoints.GitHubAPI
	appJWT := signTestGitHubAppJWT(t, privPEM, "1")
	st, tokResp := ghDo(http.MethodPost, ghAPI+"/app/installations/1001/access_tokens", appJWT, nil)
	if st >= 300 {
		t.Fatalf("github installation token failed (%d): %+v", st, tokResp)
	}
	instTok := fmt.Sprint(tokResp["token"])
	st, repoResp := ghDo(http.MethodPost, ghAPI+"/orgs/acme-org/repos", instTok, map[string]any{"name": "biz-app", "auto_init": true})
	if st >= 300 {
		t.Fatalf("create github repo failed (%d): %+v", st, repoResp)
	}
	st, relResp := ghDo(http.MethodPost, ghAPI+"/repos/acme-org/biz-app/releases", instTok, map[string]any{"tag_name": "v1.0.0", "name": "v1.0.0"})
	if st >= 300 {
		t.Fatalf("create release failed (%d): %+v", st, relResp)
	}
	relID := int64(relResp["id"].(float64))
	upReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/repos/acme-org/biz-app/releases/%d/assets?name=bundle.tar", ghAPI, relID), strings.NewReader("release-bytes-v1"))
	upReq.Header.Set("Authorization", "Bearer "+instTok)
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil || upResp.StatusCode >= 300 {
		t.Fatalf("upload release asset failed: err=%v resp=%v", err, upResp)
	}
	_ = upResp.Body.Close()

	// Create sandbox writing workspace file in stateDir/workspaces/...
	sbEJ := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-r1", Namespace: cfg.Namespace, Labels: map[string]string{"compute.nutgraf.in/ephemeraljob-name": "sandbox-r1"}},
		Spec: computev1alpha1.EphemeralJobSpec{
			Mode:               computev1alpha1.ModeService,
			Image:              sandboxImg,
			PlacementClass:     "home",
			IdleTimeoutSeconds: 300,
			Ports:              []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}},
			Service:            &computev1alpha1.ServiceSpec{Type: corev1.ServiceTypeNodePort, Ports: []corev1.ServicePort{{Name: "http", Port: 8000, TargetPort: intstr.FromInt(8000)}}},
			ReadinessProbe:     &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8000)}}},
			WorkspacePersistence: &computev1alpha1.WorkspacePersistenceSpec{
				WorkspaceID: "ws-r1",
				AppID:       cfg.AppID,
			},
		},
	}
	if err := emu1.Client.Create(ctx, sbEJ); err != nil {
		t.Fatalf("create sandbox failed: %v", err)
	}
	waitSB := func(e *Emulator) string {
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			var pods corev1.PodList
			if e.Client.List(ctx, &pods, client.InNamespace(cfg.Namespace)) == nil {
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Labels["compute.nutgraf.in/ephemeraljob-name"] == "sandbox-r1" && p.DeletionTimestamp.IsZero() && p.Status.Phase == corev1.PodRunning {
						if port := e.PodRunner.AllocatedPort(cfg.Namespace, p.Name); port > 0 {
							return fmt.Sprintf("http://127.0.0.1:%d", port)
						}
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		t.Fatalf("sandbox-r1 did not become ready")
		return ""
	}
	sbURL1 := waitSB(emu1)
	if resp, err := http.Post(sbURL1+"/write", "text/plain", strings.NewReader("durable-ws")); err != nil || resp.StatusCode != 200 {
		t.Fatalf("write workspace note failed: err=%v resp=%v", err, resp)
	}

	// Stop emu1 cleanly (retaining stateDir) and boot a brand new emu2 against the same stateDir!
	cleanupEmu = nil
	if err := emu1.Stop(); err != nil {
		t.Fatalf("Stop emu1: %v", err)
	}

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Resume Start emu2: %v", err)
	}
	cleanupEmu = emu2

	if hasPG {
		if err := execPostgresSQL(ctx, emu2.Descriptor.Endpoints.Databases["main"], `DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM snap_items WHERE id=1 AND val='before-stop') THEN RAISE EXCEPTION 'missing PG row after resume'; END IF; END $$;`); err != nil {
			t.Fatalf("postgres resume check failed: %v", err)
		}
	}
	if got, ok := emu2.Gateway.S3.Get("state/s3"); !ok || string(got) != "survives-stop" {
		t.Fatalf("S3 lost across stop/resume: %q (%v)", string(got), ok)
	}
	if bal := emu2.Gateway.Credits.Balance("acct:t1"); bal["CREDIT"].(map[string]int64)["balance"] != 500 {
		t.Fatalf("Credits balance lost across stop/resume: %+v", bal)
	}
	if _, ok := emu2.Gateway.Billing.GetPlan("pro-plan"); !ok {
		t.Fatalf("Billing plan lost across stop/resume")
	}
	code, chk2 := fgaDoJSON(t, http.MethodPost, emu2.Descriptor.Endpoints.OpenFGA+"/stores/"+storeID+"/check", fgaTok, map[string]any{
		"authorization_model_id": modelID,
		"tuple_key":              map[string]any{"user": "user:alice", "relation": "viewer", "object": "doc:readme"},
	})
	if code != 200 || chk2["allowed"] != true {
		t.Fatalf("OpenFGA tuple lost across stop/resume (%d): %+v", code, chk2)
	}
	st, ghRepo2 := ghDo(http.MethodGet, emu2.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/biz-app", instTok, nil)
	if st != 200 || ghRepo2["full_name"] != "acme-org/biz-app" {
		t.Fatalf("GitHub repo lost across stop/resume (%d): %+v", st, ghRepo2)
	}
	st, relGet := ghDo(http.MethodGet, emu2.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/biz-app/releases/tags/v1.0.0", instTok, nil)
	if st != 200 || len(relGet["assets"].([]any)) != 1 {
		t.Fatalf("GitHub release/asset lost across stop/resume (%d): %+v", st, relGet)
	}

	wsFilePath := filepath.Join(stateDir, "workspaces", cfg.Namespace, cfg.AppID, "ws-r1", "ws-note.txt")
	if b, rErr := os.ReadFile(wsFilePath); rErr != nil || string(b) != "durable-ws" {
		t.Fatalf("workspace file lost across stop/resume (%s): err=%v content=%q", wsFilePath, rErr, string(b))
	}

	// === Phase B: Full Disk Snapshot -> Mutate All Stores -> Restore ===
	ctrl2 := emu2.Descriptor.Endpoints.Control
	snapResp, err := http.Post(ctrl2+"/__emu/snapshot?name=ckpt1", "application/json", nil)
	if err != nil || snapResp.StatusCode != 200 {
		t.Fatalf("POST snapshot ckpt1 failed: err=%v resp=%v", err, snapResp)
	}
	_ = mustDecodeJSONResp(t, snapResp)
	listResp := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(ctrl2 + "/__emu/snapshot"); return r }())
	snapsList, _ := listResp["snapshots"].([]any)
	if len(snapsList) != 1 {
		t.Fatalf("expected 1 listed snapshot, got %+v", listResp)
	}

	// Mutate Postgres, GitHub, S3, OpenFGA, and workspace AFTER ckpt1.
	if hasPG {
		if err := execPostgresSQL(ctx, emu2.Descriptor.Endpoints.Databases["main"], `INSERT INTO snap_items VALUES (2, 'after-snap'); UPDATE snap_items SET val='mutated' WHERE id=1;`); err != nil {
			t.Fatalf("post-snapshot PG mutation failed: %v", err)
		}
	}
	st, _ = ghDo(http.MethodPost, emu2.Descriptor.Endpoints.GitHubAPI+"/orgs/acme-org/repos", instTok, map[string]any{"name": "ephemeral-after-snap", "auto_init": true})
	if st >= 300 {
		t.Fatalf("create post-snap repo failed: %d", st)
	}
	emu2.Gateway.S3.Put("state/s3", []byte("mutated"))
	emu2.Gateway.S3.Put("state/after", []byte("should-vanish"))
	if err := os.WriteFile(wsFilePath, []byte("mutated-ws"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Unknown snapshot returns 404 without mutating running state.
	r404, err := http.Post(ctrl2+"/__emu/restore?name=does-not-exist", "application/json", nil)
	if err != nil || r404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown snapshot, err=%v resp=%v", err, r404)
	}
	_ = r404.Body.Close()

	// Restore ckpt1!
	restResp, err := http.Post(ctrl2+"/__emu/restore?name=ckpt1", "application/json", nil)
	if err != nil || restResp.StatusCode != 200 {
		t.Fatalf("POST restore ckpt1 failed: err=%v resp=%v", err, restResp)
	}
	_ = mustDecodeJSONResp(t, restResp)

	if hasPG {
		if err := execPostgresSQL(ctx, emu2.Descriptor.Endpoints.Databases["main"], `DO $$ BEGIN
			IF NOT EXISTS (SELECT 1 FROM snap_items WHERE id=1 AND val='before-stop') THEN RAISE EXCEPTION 'row 1 not restored'; END IF;
			IF EXISTS (SELECT 1 FROM snap_items WHERE id=2) THEN RAISE EXCEPTION 'row 2 leaked past restore'; END IF;
		END $$;`); err != nil {
			t.Fatalf("postgres snapshot restore check failed: %v", err)
		}
	}
	if got, ok := emu2.Gateway.S3.Get("state/s3"); !ok || string(got) != "survives-stop" {
		t.Fatalf("expected S3 state/s3 reverted to survives-stop, got %q (%v)", string(got), ok)
	}
	if _, ok := emu2.Gateway.S3.Get("state/after"); ok {
		t.Fatalf("expected post-snapshot S3 key removed on restore")
	}
	st, _ = ghDo(http.MethodGet, emu2.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/biz-app", instTok, nil)
	if st != 200 {
		t.Fatalf("expected biz-app repo after restore, got %d", st)
	}
	st, _ = ghDo(http.MethodGet, emu2.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/ephemeral-after-snap", instTok, nil)
	if st != http.StatusNotFound {
		t.Fatalf("expected post-snap repo gone after restore, got %d", st)
	}
	if b, rErr := os.ReadFile(wsFilePath); rErr != nil || string(b) != "durable-ws" {
		t.Fatalf("expected workspace reverted to durable-ws, err=%v content=%q", rErr, string(b))
	}
	apiRes, err := http.Get(emu2.Descriptor.Endpoints.Gateway + "/api/info")
	if err != nil || apiRes.StatusCode != 200 {
		t.Fatalf("expected declared api app healthy after snapshot restore, err=%v resp=%v", err, apiRes)
	}
	_ = apiRes.Body.Close()
}

func decodeJWTPayload(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) < 2 {
		t.Fatalf("invalid JWT token format (%d parts)", len(parts))
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decoding JWT payload: %v", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		t.Fatalf("parsing JWT claims: %v", err)
	}
	return claims
}

func TestSandboxIdentityTokenRenewsWithSameClaimsAndReportsFailures(t *testing.T) {
	tmp := t.TempDir()
	sbPy := `import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer

TOK_FILE = os.environ["KAKT_IDENTITY_TOKEN_FILE"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        tok = open(TOK_FILE).read().strip()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"token": tok}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(filepath.Join(tmp, "sb.py"), []byte(sbPy), 0o644); err != nil {
		t.Fatal(err)
	}
	sbImg := "ghcr.io/example/sb-tok@sha256:9999999999999999999999999999999999999999999999999999999999999999"
	cfg := DefaultConfig()
	cfg.Name = "tok-renew-test"
	cfg.Namespace = "tok-ns"
	cfg.TenantID = "tenant-tok"
	cfg.AppID = "demo"
	cfg.RepoDir = tmp
	cfg.ImageMap = map[string]ImageTarget{
		sbImg: {
			Command: []string{"python3", "${repo}/sb.py"},
			Workdir: "${repo}",
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	emu, err := Start(ctx, cfg, filepath.Join(tmp, "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()
	emu.PodRunner.tokenRenewInterval = 1100 * time.Millisecond

	ej := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "sandbox-tok",
			Namespace: cfg.Namespace,
			Labels:    map[string]string{"compute.nutgraf.in/ephemeraljob-name": "sandbox-tok"},
		},
		Spec: computev1alpha1.EphemeralJobSpec{
			Mode:               computev1alpha1.ModeService,
			Image:              sbImg,
			PlacementClass:     "home",
			IdentityToken:      &computev1alpha1.IdentityToken{Audience: "consumer-sdk"},
			IdleTimeoutSeconds: 300,
			Ports:              []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}},
			Service: &computev1alpha1.ServiceSpec{
				Type:  corev1.ServiceTypeNodePort,
				Ports: []corev1.ServicePort{{Name: "http", Port: 8000, TargetPort: intstr.FromInt(8000)}},
			},
			ReadinessProbe: &corev1.Probe{
				ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/healthz", Port: intstr.FromInt(8000)}},
			},
		},
	}
	if err := emu.Client.Create(ctx, ej); err != nil {
		t.Fatalf("Create EphemeralJob: %v", err)
	}

	var sbURL, podName string
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		var pods corev1.PodList
		if emu.Client.List(ctx, &pods, client.InNamespace(cfg.Namespace)) == nil {
			for i := range pods.Items {
				p := &pods.Items[i]
				if p.Labels["compute.nutgraf.in/ephemeraljob-name"] == "sandbox-tok" && p.Status.Phase == corev1.PodRunning {
					if port := emu.PodRunner.AllocatedPort(cfg.Namespace, p.Name); port > 0 {
						sbURL = fmt.Sprintf("http://127.0.0.1:%d", port)
						podName = p.Name
						break
					}
				}
			}
		}
		if sbURL != "" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if sbURL == "" {
		t.Fatalf("sandbox-tok did not become ready")
	}

	readTok := func() string {
		r, gErr := http.Get(sbURL + "/token")
		if gErr != nil || r.StatusCode != http.StatusOK {
			t.Fatalf("GET /token: err=%v resp=%v", gErr, r)
		}
		b := mustDecodeJSONResp(t, r)
		return fmt.Sprint(b["token"])
	}

	tok1 := readTok()
	claims1 := decodeJWTPayload(t, tok1)
	if int64(claims1["exp"].(float64)-claims1["iat"].(float64)) != 600 {
		t.Fatalf("expected cluster default 600s token lifetime honored, got iat=%v exp=%v", claims1["iat"], claims1["exp"])
	}

	// Wait for proactive renewal in KAKT_IDENTITY_TOKEN_FILE.
	var tok2 string
	renewDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(renewDeadline) {
		cand := readTok()
		if cand != tok1 && cand != "" {
			tok2 = cand
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if tok2 == "" {
		t.Fatalf("identity token file was not renewed within timeout")
	}

	claims2 := decodeJWTPayload(t, tok2)
	if claims2["sub"] != claims1["sub"] || claims2["iss"] != claims1["iss"] {
		t.Fatalf("renewed token claims drifted: before=%+v after=%+v", claims1, claims2)
	}
	aud1, _ := json.Marshal(claims1["aud"])
	aud2, _ := json.Marshal(claims2["aud"])
	if string(aud1) != string(aud2) {
		t.Fatalf("renewed token audience changed: %s vs %s", aud1, aud2)
	}
	k1, _ := json.Marshal(claims1["kubernetes.io"])
	k2, _ := json.Marshal(claims2["kubernetes.io"])
	if string(k1) != string(k2) {
		t.Fatalf("renewed token pod binding changed: %s vs %s", k1, k2)
	}
	if claims2["exp"].(float64) <= claims1["exp"].(float64) {
		t.Fatalf("expected renewed token exp (%v) > initial exp (%v)", claims2["exp"], claims1["exp"])
	}

	// Verify real kube-apiserver TokenReview accepts the renewed token with same audience & pod binding.
	trRes, err := emu.Clientset.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token:     tok2,
			Audiences: []string{"consumer-sdk"},
		},
	}, metav1.CreateOptions{})
	if err != nil || !trRes.Status.Authenticated {
		t.Fatalf("TokenReview rejected renewed token: err=%v status=%+v", err, trRes.Status)
	}

	// Delete the sandbox ServiceAccount so the next renewal fails visibly and preserves tok2 on disk.
	var runningPod corev1.Pod
	if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: podName}, &runningPod); err != nil {
		t.Fatal(err)
	}
	saName := runningPod.Spec.ServiceAccountName
	if err := emu.Clientset.CoreV1().ServiceAccounts(cfg.Namespace).Delete(ctx, saName, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("deleting ServiceAccount %s: %v", saName, err)
	}
	failDeadline := time.Now().Add(8 * time.Second)
	var failEvs []EventRecord
	for time.Now().Before(failDeadline) {
		for _, ev := range emu.Events.List("identity_token_renewal_failed") {
			if strings.Contains(ev.Message, "sandbox-tok") || ev.Target == "sandbox-tok" {
				failEvs = append(failEvs, ev)
			}
		}
		if len(failEvs) > 0 {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if len(failEvs) == 0 {
		t.Fatalf("expected identity_token_renewal_failed event naming sandbox-tok; got all events=%+v", emu.Events.List(""))
	}
	if tokAfterErr := readTok(); tokAfterErr != tok2 {
		t.Fatalf("expected existing valid token preserved on failed renewal, got %q != %q", tokAfterErr, tok2)
	}
}

func TestRenewPodIdentityTokenReactsToPastWallClockDeadline(t *testing.T) {
	tmp := t.TempDir()
	tokenFile := filepath.Join(tmp, "identity", "token")
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte("initial-expired-token"), 0o600); err != nil {
		t.Fatal(err)
	}

	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, &authenticationv1.TokenRequest{
			Status: authenticationv1.TokenRequestStatus{
				Token:               "fresh-wallclock-token",
				ExpirationTimestamp: metav1.NewTime(time.Now().Add(600 * time.Second)),
			},
		}, nil
	})

	events := NewEventLog(32)
	r := &PodRunner{
		Clientset:          cs,
		Events:             events,
		tokenWakeCheckStep: 25 * time.Millisecond,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	procDone := make(chan struct{})
	defer close(procDone)

	// Simulate an already-expired 600s token (e.g. macOS woke from sleep past half-life/exp):
	// renewPodIdentityToken must NOT sleep 300s; it must renew on the very first wall-clock check.
	expiredAt := time.Now().Add(-2 * time.Minute)
	go r.renewPodIdentityToken(ctx, procDone, tokenFile, "default", "ej-pod-1", "sandbox-1", "default", "uid-1", "kakt-gateway", 600, expiredAt)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(tokenFile)
		if err == nil && string(raw) == "fresh-wallclock-token" {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	raw, _ := os.ReadFile(tokenFile)
	t.Fatalf("expected immediate wall-clock renewal after sleep/expiry, got %q", string(raw))
}

func TestProductDevFixesP1P2P3P7(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	fakeCache := t.TempDir()
	t.Setenv("KAKT_EMU_STATE_DIR", fakeCache)

	tmp := t.TempDir()
	apiDist := filepath.Join(tmp, "apps", "api", "dist", "bundle.py")
	apiSrc := filepath.Join(tmp, "apps", "api", "src", "server.py")
	workerDist := filepath.Join(tmp, "apps", "worker", "dist", "bundle.py")
	workerSrc := filepath.Join(tmp, "apps", "worker", "src", "server.py")
	for _, p := range []string{apiDist, apiSrc, workerDist, workerSrc} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	makeServerPy := func(appName, modeLabel string) string {
		return fmt.Sprintf(`import json, os, sys, time
from http.server import BaseHTTPRequestHandler, HTTPServer

PID = os.getpid()
print("BOOT:%s:%s:pid=" + str(PID), flush=True)

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        if self.path.endswith("/emit-log"):
            print("LOG_TICK:%s:" + self.path, flush=True)
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"logged")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"app": %q, "mode": %q, "pid": PID}).encode())
    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`, appName, modeLabel, appName, appName, modeLabel)
	}

	if err := os.WriteFile(apiDist, []byte(makeServerPy("api", "release-artifact")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(apiSrc, []byte(makeServerPy("api", "source-tree")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerSrc, []byte(makeServerPy("worker", "source-tree")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workerDist, []byte(makeServerPy("worker", "release-artifact")), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make apiSrc deliberately NEWER than apiDist (stale), while workerDist is NEWER than workerSrc (fresh).
	older := time.Now().Add(-2 * time.Hour)
	newer := time.Now().Add(-5 * time.Minute)
	if err := os.Chtimes(apiDist, older, older); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(apiSrc, newer, newer); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(workerSrc, older, older); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(workerDist, newer, newer); err != nil {
		t.Fatal(err)
	}

	yamlCfg := fmt.Sprintf(`name: p-dev-fixes
namespace: pdev-ns
tenantId: tenant-p
appId: demo
mode: release

capabilities:
  github: false

apps:
  - name: worker
    identity: worker-sa
    artifact:
      release: "ghcr.io/example/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/apps/worker/src/server.py"]
        workdir: "${repo}/apps/worker"
    ports:
      - name: http
        containerPort: 8081
    readiness:
      http:
        port: http
        path: /healthz

  - name: api
    identity: api-sa
    artifact:
      release: "ghcr.io/example/api@sha256:2222222222222222222222222222222222222222222222222222222222222222"
      source:
        command: ["python3", "${repo}/apps/api/src/server.py"]
        workdir: "${repo}/apps/api"
    ports:
      - name: http
        containerPort: 8080
    readiness:
      http:
        port: http
        path: /healthz

imageMap:
  "ghcr.io/example/worker@sha256:1111111111111111111111111111111111111111111111111111111111111111":
    command: ["python3", "${repo}/apps/worker/dist/bundle.py"]
    workdir: "${repo}/apps/worker"
  "ghcr.io/example/api@sha256:2222222222222222222222222222222222222222222222222222222222222222":
    command: ["python3", "${repo}/apps/api/dist/bundle.py"]
    workdir: "${repo}/apps/api"

routes:
  - path: /api/
    target:
      app: api
      port: http
    auth: none
  - path: /worker/
    target:
      app: worker
      port: http
    auth: none
`, )
	cfgPath := filepath.Join(tmp, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	stateDir := filepath.Join(t.TempDir(), "state")
	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() {
		if emu != nil {
			_ = emu.Stop()
		}
	}()

	// P7: in-process tests must never pollute ~/.cache/kakt-emu/instances.
	if instFiles, _ := filepath.Glob(filepath.Join(fakeCache, "instances", "*.json")); len(instFiles) != 0 {
		t.Fatalf("expected no leaked descriptors during test Start, found %v", instFiles)
	}

	// P1: live status shows effective mode + stale artifact warning for api, fresh for worker.
	statusResp, err := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/status")
	if err != nil {
		t.Fatal(err)
	}
	var liveDesc InstanceDescriptor
	if err := json.NewDecoder(statusResp.Body).Decode(&liveDesc); err != nil {
		t.Fatal(err)
	}
	_ = statusResp.Body.Close()

	if liveDesc.AppModes["api"] != ModeRelease || liveDesc.AppModes["worker"] != ModeRelease {
		t.Fatalf("expected both apps in release mode, got %+v", liveDesc.AppModes)
	}
	if !liveDesc.AppStatuses["api"].Stale || !strings.Contains(liveDesc.AppStatuses["api"].NewerSourceFile, "server.py") {
		t.Fatalf("expected api release artifact marked stale with server.py, got %+v", liveDesc.AppStatuses["api"])
	}
	if liveDesc.AppStatuses["worker"].Stale {
		t.Fatalf("expected worker release artifact fresh, got %+v", liveDesc.AppStatuses["worker"])
	}

	// Capture worker PID + gateway URL + S3 marker before live mode switch.
	workerInitial := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(emu.Descriptor.Endpoints.Gateway + "/worker/info"); return r }())
	workerPID1 := workerInitial["pid"]
	apiInitial := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(emu.Descriptor.Endpoints.Gateway + "/api/info"); return r }())
	if apiInitial["mode"] != "release-artifact" {
		t.Fatalf("expected api initially running release-artifact, got %+v", apiInitial)
	}
	emu.Gateway.S3.Put("keep/key", []byte("alive"))

	// P3: check persistent log file + HTTP follow streaming.
	apiLogPath := liveDesc.AppStatuses["api"].LogFile
	if apiLogPath == "" {
		t.Fatalf("expected LogFile populated for api app")
	}
	rawLogResp, err := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/apps/api/logs?tail=50")
	if err != nil {
		t.Fatal(err)
	}
	rawLogBytes, _ := io.ReadAll(rawLogResp.Body)
	_ = rawLogResp.Body.Close()
	if !strings.Contains(string(rawLogBytes), "BOOT:api:release-artifact") {
		t.Fatalf("expected initial api boot log via /__emu/apps/api/logs, got %q", string(rawLogBytes))
	}

	// Test ?follow=true streaming receives newly emitted log lines.
	followCtx, followCancel := context.WithTimeout(ctx, 5*time.Second)
	followReq, _ := http.NewRequestWithContext(followCtx, http.MethodGet, emu.Descriptor.Endpoints.Control+"/__emu/apps/api/logs?tail=5&follow=true", nil)
	followResp, err := http.DefaultClient.Do(followReq)
	if err != nil {
		followCancel()
		t.Fatalf("logs follow request failed: %v", err)
	}
	_, _ = http.Get(emu.Descriptor.Endpoints.Gateway + "/api/emit-log")
	lineFound := make(chan string, 1)
	go func() {
		buf := make([]byte, 4096)
		var acc strings.Builder
		for {
			n, rErr := followResp.Body.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				if strings.Contains(acc.String(), "LOG_TICK:api:/api/emit-log") {
					lineFound <- acc.String()
					return
				}
			}
			if rErr != nil {
				lineFound <- acc.String()
				return
			}
		}
	}()
	select {
	case got := <-lineFound:
		if !strings.Contains(got, "LOG_TICK:api:/api/emit-log") {
			t.Fatalf("follow stream missed emitted line: %q", got)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for followed log line")
	}
	followCancel()
	_ = followResp.Body.Close()

	// P2: switch ONLY api -> source while worker + gateway + S3 keep running untouched.
	modeReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/apps/api/mode", strings.NewReader(`{"mode":"source"}`))
	modeResp, err := http.DefaultClient.Do(modeReq)
	if err != nil || modeResp.StatusCode != 200 {
		t.Fatalf("POST /__emu/apps/api/mode failed: err=%v resp=%v", err, modeResp)
	}
	_ = modeResp.Body.Close()

	apiAfterMode := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(emu.Descriptor.Endpoints.Gateway + "/api/info"); return r }())
	if apiAfterMode["mode"] != "source-tree" {
		t.Fatalf("expected api running source-tree after live mode switch, got %+v", apiAfterMode)
	}
	workerAfterMode := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(emu.Descriptor.Endpoints.Gateway + "/worker/info"); return r }())
	if workerAfterMode["pid"] != workerPID1 {
		t.Fatalf("worker restarted unexpectedly when only api switched mode: %v -> %v", workerPID1, workerAfterMode["pid"])
	}
	if v, ok := emu.Gateway.S3.Get("keep/key"); !ok || string(v) != "alive" {
		t.Fatalf("expected S3 state preserved across live app mode switch")
	}

	// Verify log file retained previous release boot AND appended new source boot.
	persistedLog, err := os.ReadFile(apiLogPath)
	if err != nil || !strings.Contains(string(persistedLog), "BOOT:api:release-artifact") || !strings.Contains(string(persistedLog), "BOOT:api:source-tree") {
		t.Fatalf("expected multi-boot persistent log file at %s, got err=%v content=%q", apiLogPath, err, string(persistedLog))
	}

	// P2: switch whole instance -> source; api stays in source (unchanged), worker moves to source.
	instModeReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/mode", strings.NewReader(`{"mode":"source"}`))
	instModeResp, err := http.DefaultClient.Do(instModeReq)
	if err != nil || instModeResp.StatusCode != 200 {
		t.Fatalf("POST /__emu/mode failed: err=%v resp=%v", err, instModeResp)
	}
	instModeJSON := mustDecodeJSONResp(t, instModeResp)
	if instModeJSON["mode"] != ModeSource {
		t.Fatalf("expected mode=source, got %+v", instModeJSON)
	}
	workerAfterInst := mustDecodeJSONResp(t, func() *http.Response { r, _ := http.Get(emu.Descriptor.Endpoints.Gateway + "/worker/info"); return r }())
	if workerAfterInst["mode"] != "source-tree" {
		t.Fatalf("expected worker running source-tree after instance mode switch, got %+v", workerAfterInst)
	}

	// P7: capture all user-facing URLs/ports, stop, resume on same stateDir, and verify ports match.
	origGateway := emu.Descriptor.Endpoints.Gateway
	origControl := emu.Descriptor.Endpoints.Control
	origAPIPort := emu.Descriptor.Apps["api"]["http"]
	origWorkerPort := emu.Descriptor.Apps["worker"]["http"]

	if err := emu.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	emu = nil

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Resume Start failed: %v", err)
	}
	defer func() { _ = emu2.Stop() }()

	if emu2.Descriptor.Endpoints.Gateway != origGateway {
		t.Fatalf("expected stable Gateway URL across restart: got %s want %s", emu2.Descriptor.Endpoints.Gateway, origGateway)
	}
	if emu2.Descriptor.Endpoints.Control != origControl {
		t.Fatalf("expected stable Control URL across restart: got %s want %s", emu2.Descriptor.Endpoints.Control, origControl)
	}
	if emu2.Descriptor.Apps["api"]["http"] != origAPIPort || emu2.Descriptor.Apps["worker"]["http"] != origWorkerPort {
		t.Fatalf("expected stable app ports across restart: got %+v want api=%d worker=%d", emu2.Descriptor.Apps, origAPIPort, origWorkerPort)
	}
	if emu2.Descriptor.AppModes["api"] != ModeSource || emu2.Descriptor.AppModes["worker"] != ModeSource {
		t.Fatalf("expected resumed appModes preserved as source, got %+v", emu2.Descriptor.AppModes)
	}
	if instFiles, _ := filepath.Glob(filepath.Join(fakeCache, "instances", "*.json")); len(instFiles) != 0 {
		t.Fatalf("expected no leaked descriptors after Stop/Resume, found %v", instFiles)
	}
}

func TestGitHubDeclarativeReposAccessAndSyncP4P5(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Create a real local git repository with an initial commit C1.
	localRepo := t.TempDir()
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", localRepo}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v (%s)", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "--initial-branch=main")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.com")
	packFile := filepath.Join(localRepo, "packs", "sample", "README.md")
	if err := os.MkdirAll(filepath.Dir(packFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packFile, []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "c1")
	commit1 := runGit("rev-parse", "HEAD")

	privPEM := generateTestRSAPrivatePEM(t)

	tmp := t.TempDir()
	yamlCfg := fmt.Sprintf(`name: gh-p4-p5-test
namespace: ghp45-ns
tenantId: tenant-g
appId: demo
mode: source

capabilities:
  github: true

github:
  appId: "app-a"
  slug: "demo-app"
  webhookSecret: "test-gh-secret"
  privateKey: |
%s
  orgs:
    - login: acme-org
      installationId: 1002
  repositories:
    - owner: acme-org
      repo: packs
      installationId: 1002
      sourceRepo: %q
      ref: HEAD
      allowedApps: ["app-a"]
    - owner: acme-org
      repo: shared-repo
      installationId: 1002
`, indentPEM(privPEM, 4), localRepo)
	cfgPath := filepath.Join(tmp, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	emu, err := Start(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	ghDo := func(method, rawURL, tok string, body any) (int, map[string]any) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, rawURL, rd)
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, rErr := http.DefaultClient.Do(req)
		if rErr != nil {
			t.Fatalf("%s %s: %v", method, rawURL, rErr)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	mintToken := func(appID string) string {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.GitHubAPI+"/app/installations/1002/access_tokens", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+signTestGitHubAppJWT(t, privPEM, appID))
		resp, rErr := http.DefaultClient.Do(req)
		if rErr != nil || resp.StatusCode != 201 {
			t.Fatalf("mintToken(%s) failed: err=%v resp=%v", appID, rErr, resp)
		}
		return mustDecodeJSONResp(t, resp)["token"].(string)
	}

	// Register app-b as known in ACL on shared-repo so it can authenticate and be tested on packs.
	grantSharedReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/github/access/grant",
		strings.NewReader(`{"appId":"app-b","repo":"acme-org/shared-repo"}`))
	if r, gErr := http.DefaultClient.Do(grantSharedReq); gErr != nil || r.StatusCode != 200 {
		t.Fatalf("grant app-b shared-repo failed: %v %v", gErr, r)
	} else {
		_ = r.Body.Close()
	}

	tokA := mintToken("app-a")
	tokB := mintToken("app-b")

	// P4: app-a can read acme-org/packs, app-b is refused (403).
	stA, contentA := ghDo(http.MethodGet, emu.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/packs/contents/packs/sample/README.md", tokA, nil)
	if stA != 200 || contentA["name"] != "README.md" {
		t.Fatalf("expected app-a to read seeded packs repo, got %d %+v", stA, contentA)
	}
	stB, _ := ghDo(http.MethodGet, emu.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/packs/contents/packs/sample/README.md", tokB, nil)
	if stB != http.StatusForbidden {
		t.Fatalf("expected app-b denied 403 on acme-org/packs before grant, got %d", stB)
	}

	// Grant app-b access -> immediately succeeds with existing or newly minted token & emits webhook.
	grantReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/github/access/grant",
		strings.NewReader(`{"appId":"app-b","repo":"acme-org/packs"}`))
	if r, gErr := http.DefaultClient.Do(grantReq); gErr != nil || r.StatusCode != 200 {
		t.Fatalf("grant app-b packs failed: %v %v", gErr, r)
	} else {
		_ = r.Body.Close()
	}
	stB2, _ := ghDo(http.MethodGet, emu.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/packs/contents/packs/sample/README.md", tokB, nil)
	if stB2 != 200 {
		t.Fatalf("expected app-b allowed after grant, got %d", stB2)
	}

	// Revoke app-b access -> immediately returns 403 on cached tokB!
	revokeReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/github/access/revoke",
		strings.NewReader(`{"appId":"app-b","repo":"acme-org/packs"}`))
	if r, rErr := http.DefaultClient.Do(revokeReq); rErr != nil || r.StatusCode != 200 {
		t.Fatalf("revoke app-b packs failed: %v %v", rErr, r)
	} else {
		_ = r.Body.Close()
	}
	stB3, _ := ghDo(http.MethodGet, emu.Descriptor.Endpoints.GitHubAPI+"/repos/acme-org/packs/contents/packs/sample/README.md", tokB, nil)
	if stB3 != http.StatusForbidden {
		t.Fatalf("expected app-b denied 403 immediately after revoke, got %d", stB3)
	}
	if len(emu.Events.List("github_webhook")) == 0 {
		t.Fatalf("expected github_webhook events emitted for grant/revoke")
	}

	// P5: inspect github status -> initially inSync=true, then dirty, then committed + synced.
	checkStatus := func() map[string]any {
		resp, sErr := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/github/status")
		if sErr != nil {
			t.Fatal(sErr)
		}
		m := mustDecodeJSONResp(t, resp)
		repos := m["repositories"].([]any)
		for _, item := range repos {
			rm := item.(map[string]any)
			if rm["fullName"] == "acme-org/packs" {
				return rm
			}
		}
		t.Fatalf("acme-org/packs missing in github/status: %+v", m)
		return nil
	}
	if st0 := checkStatus(); st0["inSync"] != true || st0["emulatedCommit"] != commit1 {
		t.Fatalf("expected initial github status inSync at %s, got %+v", commit1, st0)
	}
	if err := os.WriteFile(packFile, []byte("v2-uncommitted\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if stDirty := checkStatus(); stDirty["dirty"] != true || stDirty["inSync"] != false {
		t.Fatalf("expected dirty working tree reported as dirty=true inSync=false, got %+v", stDirty)
	}
	runGit("add", ".")
	runGit("commit", "-m", "c2")
	commit2 := runGit("rev-parse", "HEAD")
	if stBehind := checkStatus(); stBehind["inSync"] != false || stBehind["localCommit"] != commit2 || stBehind["emulatedCommit"] != commit1 {
		t.Fatalf("expected emulated behind local C2, got %+v", stBehind)
	}

	syncReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/github/repos/acme-org/packs/sync",
		strings.NewReader(`{"ref":"HEAD"}`))
	syncResp, err := http.DefaultClient.Do(syncReq)
	if err != nil || syncResp.StatusCode != 200 {
		t.Fatalf("github sync failed: err=%v resp=%v", err, syncResp)
	}
	syncRes := mustDecodeJSONResp(t, syncResp)
	if syncRes["oldCommit"] != commit1 || syncRes["newCommit"] != commit2 {
		t.Fatalf("expected sync %s -> %s, got %+v", commit1, commit2, syncRes)
	}
	if stSynced := checkStatus(); stSynced["inSync"] != true || stSynced["emulatedCommit"] != commit2 {
		t.Fatalf("expected github status inSync=true at %s after sync, got %+v", commit2, stSynced)
	}
}

func indentPEM(pemStr string, spaces int) string {
	pad := strings.Repeat(" ", spaces)
	var out []string
	for _, line := range strings.Split(strings.TrimRight(pemStr, "\n"), "\n") {
		out = append(out, pad+line)
	}
	return strings.Join(out, "\n")
}
