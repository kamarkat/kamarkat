package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

func TestEmulatorEndToEndAgentSandboxMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	tokenDumpPath := filepath.Join(tmpDir, "captured-token.txt")
	digestImage := "ghcr.io/example/sandbox-worker@sha256:" + strings.Repeat("a", 64)

	cfg := DefaultConfig()
	cfg.Name = "test-sandbox"
	cfg.Capabilities.Credits = true
	cfg.ImageMap = map[string]ImageTarget{
		digestImage: {
			Command: []string{
				"sh", "-c",
				"cp \"$KAKT_IDENTITY_TOKEN_FILE\" " + tokenDumpPath + " && echo SANDBOX_OK",
			},
		},
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// Verify KAKT_* platform bindings and absence of consumer-named prefixes.
	bindings := EnvMap(emu.Descriptor)
	if bindings["KAKT_ENV"] != "emulated" || bindings["KAKT_GATEWAY_URL"] == "" || bindings["KAKT_ID_TOKEN_AUDIENCE"] == "" {
		t.Fatalf("expected KAKT_* bindings, got %+v", bindings)
	}
	// Besides KAKT_*, only the standard variables tools read: Kubernetes and TLS clients, and the package managers
	// pointed at the instance's registry (npm and Corepack read npm_config_*, pnpm 11 reads pnpm_config_* only).
	allowedNonKakt := map[string]bool{
		"KUBECONFIG": true, "NODE_EXTRA_CA_CERTS": true, "SSL_CERT_FILE": true, "CREDITS_URL": true,
		"npm_config_registry": true, "NPM_CONFIG_REGISTRY": true, "pnpm_config_registry": true,
	}
	for k := range bindings {
		if !strings.HasPrefix(k, "KAKT_") && !allowedNonKakt[k] {
			t.Fatalf("unexpected non-platform binding exported: %s", k)
		}
	}

	// 1. ValidatingAdmissionPolicy enforces @sha256: on EphemeralJob
	badJob := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-digest", Namespace: cfg.Namespace},
		Spec: computev1alpha1.EphemeralJobSpec{
			Image: "ghcr.io/example/sandbox-worker:latest",
			Mode:  computev1alpha1.ModeJob,
		},
	}
	if err := emu.Client.Create(ctx, badJob); err == nil {
		t.Fatalf("expected ValidatingAdmissionPolicy to reject unpinned :latest image")
	}

	// 2. PSA enforce=restricted rejects privileged Pod in tenant namespace
	priv := true
	badPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-priv-pod", Namespace: cfg.Namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:            "c",
				Image:           "busybox",
				SecurityContext: &corev1.SecurityContext{Privileged: &priv},
			}},
		},
	}
	if err := emu.Client.Create(ctx, badPod); err == nil {
		t.Fatalf("expected PodSecurity enforce=restricted to reject privileged pod")
	}

	// 3. Real EphemeralJob + PodRunner + projected TokenRequest -> TokenReview
	ej := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{Name: "ej-smoke", Namespace: cfg.Namespace},
		Spec: computev1alpha1.EphemeralJobSpec{
			Image:          digestImage,
			Mode:           computev1alpha1.ModeJob,
			PlacementClass: "home",
			IdentityToken:  &computev1alpha1.IdentityToken{Audience: "sandbox-app"},
		},
	}
	if err := emu.Client.Create(ctx, ej); err != nil {
		t.Fatalf("creating valid EphemeralJob failed: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var cur computev1alpha1.EphemeralJob
		if err := emu.Client.Get(ctx, client.ObjectKeyFromObject(ej), &cur); err == nil {
			if cur.Status.Phase == computev1alpha1.PhaseSucceeded {
				break
			}
			if cur.Status.Phase == computev1alpha1.PhaseFailed {
				t.Fatalf("EphemeralJob failed unexpectedly: %+v", cur.Status)
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	var finalEJ computev1alpha1.EphemeralJob
	if err := emu.Client.Get(ctx, client.ObjectKeyFromObject(ej), &finalEJ); err != nil {
		t.Fatalf("getting EphemeralJob: %v", err)
	}
	if finalEJ.Status.Phase != computev1alpha1.PhaseSucceeded {
		t.Fatalf("expected EphemeralJob Succeeded, got phase=%q msg=%q", finalEJ.Status.Phase, finalEJ.Status.Message)
	}

	rawTok, err := os.ReadFile(tokenDumpPath)
	if err != nil || len(rawTok) == 0 {
		t.Fatalf("expected sandbox process to write KAKT_IDENTITY_TOKEN_FILE: err=%v", err)
	}
	tr, err := emu.Clientset.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token:     string(rawTok),
			Audiences: []string{"sandbox-app"},
		},
	}, metav1.CreateOptions{})
	if err != nil || !tr.Status.Authenticated {
		t.Fatalf("expected real kube-apiserver TokenReview to authenticate sandbox token, err=%v status=%+v", err, tr.Status)
	}

	// 4. Userspace CiliumNetworkPolicy Guard (Custom #2)
	emu.NetGuard.DenyPort(19000)
	if allowed, pol, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "127.0.0.1", 19000); allowed || pol != "sandbox-deny-internal-port" {
		t.Fatalf("expected internal port denied by sandbox-deny-internal-port, got allowed=%v pol=%s", allowed, pol)
	}
	if allowed, pol, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "missing.default.svc.cluster.local", 8080); allowed || pol != "adr-106-undeclared-cluster-service" {
		t.Fatalf("expected undeclared cluster service denied, got allowed=%v pol=%s", allowed, pol)
	}
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "169.254.169.254", 80); allowed {
		t.Fatalf("expected metadata IP 169.254.169.254 denied")
	}
	cnp := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata":   map[string]any{"name": "allow-api", "namespace": cfg.Namespace},
		"spec": map[string]any{
			"egress": []any{
				map[string]any{"toFQDNs": []any{map[string]any{"matchName": "api.example.com"}}},
			},
		},
	}}
	cnp.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"})
	if err := emu.Client.Create(ctx, cnp); err != nil {
		t.Fatalf("creating CiliumNetworkPolicy: %v", err)
	}
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "api.example.com", 443); !allowed {
		t.Fatalf("expected api.example.com allowed by CiliumNetworkPolicy")
	}

	// 5. Real PreviewAccess Reconciler + ValidatingWebhook (409 PreviewTargetInUse)
	exp := metav1.NewTime(time.Now().Add(1 * time.Hour))
	pa1 := &computev1alpha1.PreviewAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: cfg.Namespace},
		Spec: computev1alpha1.PreviewAccessSpec{
			JobRef:       "ej-smoke",
			Port:         3000,
			OwnerSubject: "user-1",
			ExpiresAt:    &exp,
		},
	}
	if err := emu.Client.Create(ctx, pa1); err != nil {
		t.Fatalf("creating PreviewAccess p1: %v", err)
	}
	// Wait until the controller-runtime informer cache indexes p1 before testing duplicate rejection.
	for i := 0; i < 60; i++ {
		var probe computev1alpha1.PreviewAccess
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: "p1"}, &probe); err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	pa2 := &computev1alpha1.PreviewAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: cfg.Namespace},
		Spec: computev1alpha1.PreviewAccessSpec{
			JobRef:       "ej-smoke",
			Port:         3000,
			OwnerSubject: "user-1",
			ExpiresAt:    &exp,
		},
	}
	if err := emu.Client.Create(ctx, pa2); err == nil {
		t.Fatalf("expected PreviewAccess webhook to reject duplicate (jobRef, port) with PreviewTargetInUse")
	}

	// 6. OIDC RS256 + AgentGateway + Credits CEL Guard
	tok, err := emu.OIDC.MintToken(TokenRequest{Subject: "user-1", Azp: "sample-gateway", TenantID: "local"})
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	gwReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, emu.Descriptor.Endpoints.Gateway+"/", nil)
	gwReq.Header.Set("Authorization", "Bearer "+tok)
	gwResp, err := http.DefaultClient.Do(gwReq)
	if err != nil || gwResp.StatusCode != http.StatusOK {
		t.Fatalf("expected authenticated gateway call to succeed, err=%v resp=%v", err, gwResp)
	}
	_ = gwResp.Body.Close()

	// Unrouted /v1/webhooks/* and /api/* must fail closed (404).
	whResp, err := http.Post(emu.Descriptor.Endpoints.Gateway+"/v1/webhooks/undeclared", "application/json", strings.NewReader(`{}`))
	if err != nil || whResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected undeclared /v1/webhooks/ to fail closed with 404, err=%v resp=%v", err, whResp)
	}
	_ = whResp.Body.Close()

	intResp, err := http.Get(emu.Descriptor.Endpoints.Gateway + "/internal/secret")
	if err != nil || intResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected /internal/ to return 403 on gateway, err=%v resp=%v", err, intResp)
	}
	_ = intResp.Body.Close()

	// Credits CEL force=true block
	celResp, err := http.Post(emu.Descriptor.Endpoints.Credits+"/api/v2/ledgers/credits/transactions?force=true", "application/json", strings.NewReader(`{}`))
	if err != nil || celResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected CEL policy to block force=true overdraft with 403, err=%v resp=%v", err, celResp)
	}
	_ = celResp.Body.Close()

	// 7. Reset + Census leak check
	resetReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/reset", nil)
	resetResp, err := http.DefaultClient.Do(resetReq)
	if err != nil || resetResp.StatusCode != http.StatusOK {
		t.Fatalf("reset failed: %v", err)
	}
	_ = resetResp.Body.Close()

	censusResp, err := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/census")
	if err != nil {
		t.Fatalf("census request failed: %v", err)
	}
	defer censusResp.Body.Close()
	bodyBytes, _ := io.ReadAll(censusResp.Body)
	var census CensusReport
	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&census); err != nil {
		t.Fatalf("decoding census: %v", err)
	}
	if !census.Clean {
		t.Fatalf("expected clean census after reset, got %+v", census)
	}
}

func TestInstallSkillNamedBundle(t *testing.T) {
	tmpDir := t.TempDir()
	skillPath, err := InstallSkillNamed("kakt-emulator", tmpDir)
	if err != nil {
		t.Fatalf("InstallSkillNamed failed: %v", err)
	}
	wantSkill := filepath.Join(tmpDir, ".agents", "skills", "kakt-emulator", "SKILL.md")
	if skillPath != wantSkill {
		t.Fatalf("got skillPath=%q want %q", skillPath, wantSkill)
	}
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("reading SKILL.md: %v", err)
	}
	if !strings.Contains(string(raw), "name: kakt-emulator") {
		t.Fatalf("SKILL.md missing name: kakt-emulator frontmatter")
	}
	for _, ref := range []string{
		"ephemeral-and-worktree-isolation.md",
		"lifecycle-and-config.md",
		"connect.md",
		"compatibility-check.md",
		"troubleshooting.md",
	} {
		p := filepath.Join(tmpDir, ".agents", "skills", "kakt-emulator", "references", ref)
		if info, err := os.Stat(p); err != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty reference file %s, err=%v", p, err)
		}
	}
	if _, err := InstallSkillNamed("nonexistent", tmpDir); err == nil {
		t.Fatalf("expected unknown skill to fail")
	}
}

func TestPodProxyAllowsOwnLocalPortsAndBlocksOthers(t *testing.T) {
	echoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pod-sidecar-ok:" + r.URL.Path))
	}))
	defer echoSrv.Close()
	echoURL, _ := url.Parse(echoSrv.URL)
	_, portStr, _ := net.SplitHostPort(echoURL.Host)
	allocatedPort, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parsing echo server port: %v", err)
	}

	otherSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("other-host-service"))
	}))
	defer otherSrv.Close()
	otherURL, _ := url.Parse(otherSrv.URL)
	_, otherPortStr, _ := net.SplitHostPort(otherURL.Host)
	otherPort, _ := strconv.Atoi(otherPortStr)

	guard := &NetworkPolicyGuard{
		Events:      NewEventLog(64),
		DeniedPorts: map[int]bool{3100: true},
	}
	podProxy, err := guard.StartPodProxy("default", "pod-a", allocatedPort, 3100)
	if err != nil {
		t.Fatalf("StartPodProxy: %v", err)
	}
	defer func() { _ = podProxy.Close() }()

	proxyParsed, _ := url.Parse(podProxy.Addr)
	proxiedClient := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)},
		Timeout:   5 * time.Second,
	}

	// 1. Pod's own allocated loopback port works over HTTP through PodProxy (both 127.0.0.1 and localhost).
	for _, host := range []string{"127.0.0.1", "localhost"} {
		resp, err := proxiedClient.Get(fmt.Sprintf("http://%s:%d/healthz", host, allocatedPort))
		if err != nil {
			t.Fatalf("GET via PodProxy to %s:%d failed: %v", host, allocatedPort, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "pod-sidecar-ok:/healthz" {
			t.Fatalf("unexpected response for %s:%d: status=%d body=%q", host, allocatedPort, resp.StatusCode, string(body))
		}
	}

	// 2. CONNECT tunnel (used by WebSockets over HTTP_PROXY) works for the pod's own allocated loopback port.
	conn, err := net.DialTimeout("tcp", proxyParsed.Host, 2*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = fmt.Fprintf(conn, "CONNECT 127.0.0.1:%d HTTP/1.1\r\nHost: 127.0.0.1:%d\r\n\r\n", allocatedPort, allocatedPort)
	buf := make([]byte, 128)
	n, _ := conn.Read(buf)
	_ = conn.Close()
	if !strings.Contains(string(buf[:n]), "200 Connection Established") {
		t.Fatalf("expected 200 Connection Established for own local port, got %q", string(buf[:n]))
	}

	// 3. Unallocated 127.0.0.1 ports remain blocked by ADR-106.
	deniedResp, err := proxiedClient.Get(fmt.Sprintf("http://127.0.0.1:%d/secret", otherPort))
	if err != nil {
		t.Fatalf("expected 403 HTTP response for unallocated loopback port: %v", err)
	}
	_ = deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden || deniedResp.Header.Get("X-Kamarkat-Policy-Denied") != "adr-106-egress-deny-private" {
		t.Fatalf("expected 403 adr-106-egress-deny-private for unallocated port %d, got status=%d header=%q",
			otherPort, deniedResp.StatusCode, deniedResp.Header.Get("X-Kamarkat-Policy-Denied"))
	}

	// 4. Internal port marked in DeniedPorts stays denied even if passed in localPorts.
	sdkResp, err := proxiedClient.Get("http://127.0.0.1:3100/internal")
	if err != nil {
		t.Fatalf("expected 403 HTTP response for internal port 3100: %v", err)
	}
	_ = sdkResp.Body.Close()
	if sdkResp.StatusCode != http.StatusForbidden || sdkResp.Header.Get("X-Kamarkat-Policy-Denied") != "sandbox-deny-internal-port" {
		t.Fatalf("expected 403 sandbox-deny-internal-port, got status=%d header=%q",
			sdkResp.StatusCode, sdkResp.Header.Get("X-Kamarkat-Policy-Denied"))
	}
}

func TestPodRunnerConcurrentPodLocalSidecarPortsAndProxy(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg := DefaultConfig()
	cfg.ImageMap = map[string]ImageTarget{
		"ghcr.io/example/computer-sandbox@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb": {
			LocalPortEnvs: []string{"CUSTOM_SIDECAR_PORT"},
			Command: []string{
				"python3", "-c",
				"import json, os, sys, threading\n" +
					"from http.server import BaseHTTPRequestHandler, HTTPServer\n" +
					"env_snap = {k: os.environ.get(k) for k in ('PORT','COMPUTER_APP_PORT','APP_SERVER_PORT','CUSTOM_SIDECAR_PORT','HTTP_PROXY','HTTPS_PROXY','ALL_PROXY')}\n" +
					"class H(BaseHTTPRequestHandler):\n" +
					"    def do_GET(self):\n" +
					"        self.send_response(200)\n" +
					"        self.end_headers()\n" +
					"        body = 'computer-ok' if self.server.server_port == int(env_snap['COMPUTER_APP_PORT']) else json.dumps(env_snap)\n" +
					"        self.wfile.write(body.encode())\n" +
					"    def log_message(self, *a): pass\n" +
					"c_srv = HTTPServer(('127.0.0.1', int(env_snap['COMPUTER_APP_PORT'])), H)\n" +
					"m_srv = HTTPServer(('127.0.0.1', int(env_snap['PORT'])), H)\n" +
					"threading.Thread(target=c_srv.serve_forever, daemon=True).start()\n" +
					"m_srv.serve_forever()\n",
			},
		},
	}

	emu, err := Start(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	if _, err := emu.Clientset.CoreV1().ServiceAccounts(cfg.Namespace).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "sandbox-sa", Namespace: cfg.Namespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create sa: %v", err)
	}

	const img = "ghcr.io/example/computer-sandbox@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, podName := range []string{"pod-comp-1", "pod-comp-2"} {
		ej := &computev1alpha1.EphemeralJob{
			ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: cfg.Namespace},
			Spec: computev1alpha1.EphemeralJobSpec{
				Image:              img,
				Mode:               computev1alpha1.ModeService,
				PlacementClass:     "home",
				IdleTimeoutSeconds: 300,
				Ports:              []corev1.ContainerPort{{Name: "http", ContainerPort: 8000}},
				Command:            []string{"python3"},
				Env: map[string]string{
					"AGENT_SDK_COMPUTER": "1",
					"COMPUTER_APP_PORT":  "4100",
					"APP_SERVER_PORT":    "4100",
				},
			},
		}
		if err := emu.Client.Create(ctx, ej); err != nil {
			t.Fatalf("creating %s: %v", podName, err)
		}
	}

	waitEnv := func(ejName string) map[string]string {
		var out map[string]string
		deadline := time.Now().Add(25 * time.Second)
		for time.Now().Before(deadline) {
			var pods corev1.PodList
			if err := emu.Client.List(ctx, &pods, client.InNamespace(cfg.Namespace), client.MatchingLabels{"compute.nutgraf.in/ephemeraljob-name": ejName}); err == nil && len(pods.Items) > 0 {
				p := pods.Items[0]
				if p.Status.Phase == corev1.PodRunning {
					if port := emu.PodRunner.AllocatedPort(cfg.Namespace, p.Name); port > 0 {
						resp, gErr := http.Get(fmt.Sprintf("http://127.0.0.1:%d/env", port))
						if gErr == nil {
							_ = json.NewDecoder(resp.Body).Decode(&out)
							_ = resp.Body.Close()
							if len(out) > 0 {
								return out
							}
						}
					}
				}
			}
			time.Sleep(150 * time.Millisecond)
		}
		var allPods corev1.PodList
		_ = emu.Client.List(ctx, &allPods, client.InNamespace(cfg.Namespace))
		var logs []string
		for _, p := range allPods.Items {
			logs = append(logs, fmt.Sprintf("%s: %s", p.Name, emu.PodRunner.Logs(cfg.Namespace, p.Name)))
		}
		t.Fatalf("timed out waiting for %s running; pods=%d logs=%v events=%+v", ejName, len(allPods.Items), logs, emu.Events.List(""))
		return nil
	}

	e1 := waitEnv("pod-comp-1")
	e2 := waitEnv("pod-comp-2")

	for _, key := range []string{"PORT", "COMPUTER_APP_PORT", "APP_SERVER_PORT", "CUSTOM_SIDECAR_PORT"} {
		if e1[key] == "" || e1[key] == "4100" || e2[key] == "" || e2[key] == "4100" {
			t.Fatalf("expected dynamically allocated non-4100 port for %s: p1=%q p2=%q", key, e1[key], e2[key])
		}
		if e1[key] == e2[key] {
			t.Fatalf("expected disjoint %s across concurrent pods, both got %q", key, e1[key])
		}
	}

	proxy1URL, _ := url.Parse(e1["HTTP_PROXY"])
	c1 := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxy1URL)}, Timeout: 5 * time.Second}

	// Pod 1 can reach its own COMPUTER_APP_PORT through its own HTTP_PROXY.
	okResp, err := c1.Get(fmt.Sprintf("http://127.0.0.1:%s/healthz", e1["COMPUTER_APP_PORT"]))
	if err != nil {
		t.Fatalf("pod 1 proxy to own computer port failed: %v", err)
	}
	okBody, _ := io.ReadAll(okResp.Body)
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || string(okBody) != "computer-ok" {
		t.Fatalf("expected pod 1 computer-ok via own proxy, got status=%d body=%q", okResp.StatusCode, string(okBody))
	}

	// Pod 1 CANNOT reach Pod 2's COMPUTER_APP_PORT through Pod 1's proxy.
	crossResp, err := c1.Get(fmt.Sprintf("http://127.0.0.1:%s/healthz", e2["COMPUTER_APP_PORT"]))
	if err != nil {
		t.Fatalf("expected 403 for cross-pod loopback access: %v", err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for Pod 1 accessing Pod 2's sidecar port, got %d", crossResp.StatusCode)
	}
}
