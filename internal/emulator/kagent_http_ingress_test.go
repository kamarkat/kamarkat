package emulator

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/client-go/rest"
)

func TestKagentActorHTTPIngressAndWebSocket(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	pki, err := GenerateLocalPKI(filepath.Join(tmpDir, "pki"), "http-ingress-test", "")
	if err != nil {
		t.Fatalf("GenerateLocalPKI: %v", err)
	}

	callerTokFile := filepath.Join(tmpDir, "caller-token")
	const validCallerToken = "test-kagent-caller-token"
	if err := os.WriteFile(callerTokFile, []byte(validCallerToken+"\n"), 0o600); err != nil {
		t.Fatalf("writing caller token: %v", err)
	}

	const allowedSPIFFE = "spiffe://cluster.local/ns/test-ns/sa/allowed-sdk"
	const deniedSPIFFE = "spiffe://cluster.local/ns/test-ns/sa/untrusted"

	sup := &KagentSupervisor{
		Namespace:       "test-ns",
		dir:             tmpDir,
		pki:             pki,
		CallerTokenFile: callerTokFile,
		runCtx:          ctx,
		cfg: Config{
			Namespace: "test-ns",
			Kagent: KagentConfig{
				IngressAllowedSPIFFEIDs: []string{
					"spiffe://cluster.local/ns/test-ns/sa/kagent-caller",
					allowedSPIFFE,
				},
			},
		},
	}
	sup.bridge = newAteapiBridge(sup)
	t.Cleanup(func() {
		for _, srv := range sup.httpServers {
			_ = srv.Close()
		}
		for _, srv := range sup.grpcServers {
			srv.Stop()
		}
		sup.bridge.mu.Lock()
		for _, rec := range sup.bridge.actors {
			rec.Proc.stop()
		}
		sup.bridge.mu.Unlock()
	})

	usedPorts := map[int]bool{}
	_, routerURL, err := sup.StartAteServers(ctx, usedPorts)
	if err != nil {
		t.Fatalf("StartAteServers: %v", err)
	}

	// Minimal Python HTTP + WebSocket echo server listening on KAKT_ACTOR_GRPC_PORT (container port 80).
	pyServer := `
import base64, hashlib, http.server, os, socketserver, struct

PORT = int(os.environ["KAKT_ACTOR_GRPC_PORT"])

class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        if self.path == "/readyz":
            body = b"ready"
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        if self.headers.get("Upgrade", "").lower() == "websocket":
            key = self.headers.get("Sec-WebSocket-Key", "")
            accept = base64.b64encode(hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode()).digest()).decode()
            self.send_response(101, "Switching Protocols")
            self.send_header("Upgrade", "websocket")
            self.send_header("Connection", "Upgrade")
            self.send_header("Sec-WebSocket-Accept", accept)
            self.end_headers()
            self.wfile.flush()
            conn = self.connection
            while True:
                hdr = conn.recv(2)
                if len(hdr) < 2:
                    break
                b1, b2 = hdr[0], hdr[1]
                opcode = b1 & 0x0F
                if opcode == 0x8:
                    break
                masked = (b2 & 0x80) != 0
                ln = b2 & 0x7F
                if ln == 126:
                    ln = struct.unpack("!H", conn.recv(2))[0]
                elif ln == 127:
                    ln = struct.unpack("!Q", conn.recv(8))[0]
                mask = conn.recv(4) if masked else b""
                data = bytearray()
                while len(data) < ln:
                    chunk = conn.recv(ln - len(data))
                    if not chunk:
                        break
                    data.extend(chunk)
                if masked:
                    data = bytearray(data[i] ^ mask[i % 4] for i in range(len(data)))
                out = bytes(data)
                resp = bytearray([0x81])
                if len(out) < 126:
                    resp.append(len(out))
                else:
                    resp.extend([126])
                    resp.extend(struct.pack("!H", len(out)))
                resp.extend(out)
                conn.sendall(bytes(resp))
            return
        body = f"actor-ok:{self.path}".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("X-Actor-Header", "preserved")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

class ThreadedHTTP(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

ThreadedHTTP(("127.0.0.1", PORT), Handler).serve_forever()
`
	if _, err := sup.bridge.CreateAtespace(ctx, &ateapipb.CreateAtespaceRequest{
		Atespace: &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: "test-ns"}},
	}); err != nil {
		t.Fatalf("CreateAtespace: %v", err)
	}
	if _, err := sup.bridge.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{
		ActorTemplate: &ateapipb.ActorTemplate{
			Metadata: &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "view-tpl"},
			Containers: []*ateapipb.Container{
				{
					Name:    "view",
					Command: []string{"python3", "-u", "-c", pyServer},
					WakeupProbe: &ateapipb.WakeupProbe{
						HttpGet: &ateapipb.HttpGetAction{Path: "/readyz", Port: 80},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("CreateActorTemplate: %v", err)
	}
	if _, err := sup.bridge.CreateActor(ctx, &ateapipb.CreateActorRequest{
		Actor: &ateapipb.Actor{
			Metadata:      &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "view-1"},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "view-tpl"},
		},
	}); err != nil {
		t.Fatalf("CreateActor: %v", err)
	}

	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(pki.CACertPEM)
	bearerClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool, MinVersion: tls.VersionTLS12},
		},
		Timeout: 10 * time.Second,
	}

	// 1. HTTP GET / with bearer token reaches port 80 and returns exact response.
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/hello?x=1", nil)
	req.Header.Set("ate-target-actor", "test-ns/view-1")
	req.Header.Set("Authorization", "Bearer "+validCallerToken)
	resp, err := bearerClient.Do(req)
	if err != nil {
		t.Fatalf("GET /hello: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "actor-ok:/hello?x=1" || resp.Header.Get("X-Actor-Header") != "preserved" {
		t.Fatalf("unexpected HTTP response: status=%d header=%q body=%q", resp.StatusCode, resp.Header.Get("X-Actor-Header"), string(body))
	}

	// 2. WebSocket upgrade through atenet-router echoes multiple messages.
	u, _ := url.Parse(routerURL)
	wsConn, err := tls.Dial("tcp", u.Host, &tls.Config{
		RootCAs:    caPool,
		MinVersion: tls.VersionTLS12,
		NextProtos: []string{"http/1.1"},
	})
	if err != nil {
		t.Fatalf("WS TLS dial: %v", err)
	}
	defer wsConn.Close()

	wsKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	handshake := fmt.Sprintf(
		"GET /ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nate-target-actor: test-ns/view-1\r\nAuthorization: Bearer %s\r\n\r\n",
		u.Host, wsKey, validCallerToken,
	)
	if _, err := io.WriteString(wsConn, handshake); err != nil {
		t.Fatalf("writing WS handshake: %v", err)
	}
	br := bufio.NewReader(wsConn)
	hsResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("reading WS handshake response: %v", err)
	}
	if hsResp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101 Switching Protocols, got %d", hsResp.StatusCode)
	}
	expectedAccept := sha1.Sum([]byte(wsKey + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	if got := hsResp.Header.Get("Sec-WebSocket-Accept"); got != base64.StdEncoding.EncodeToString(expectedAccept[:]) {
		t.Fatalf("unexpected Sec-WebSocket-Accept: %q", got)
	}

	for _, msg := range []string{"ping-one", "ping-two"} {
		if err := writeMaskedTextFrame(wsConn, msg); err != nil {
			t.Fatalf("writeMaskedTextFrame(%q): %v", msg, err)
		}
		got, err := readServerTextFrame(br)
		if err != nil {
			t.Fatalf("readServerTextFrame(%q): %v", msg, err)
		}
		if got != msg {
			t.Fatalf("WS echo mismatch: got %q, want %q", got, msg)
		}
	}
	_ = wsConn.Close()

	// 3. SuspendActor -> next GET / resumes Actor, waits for wakeupProbe, returns 200, state is RUNNING.
	if _, err := sup.bridge.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "view-1"},
	}); err != nil {
		t.Fatalf("SuspendActor: %v", err)
	}
	req2, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/resumed", nil)
	req2.Header.Set("ate-target-actor", "test-ns/view-1")
	req2.Header.Set("Authorization", "Bearer "+validCallerToken)
	resp2, err := bearerClient.Do(req2)
	if err != nil {
		t.Fatalf("GET /resumed: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || string(body2) != "actor-ok:/resumed" {
		t.Fatalf("unexpected resumed response: status=%d body=%q", resp2.StatusCode, string(body2))
	}
	gotActor, err := sup.bridge.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "view-1"},
	})
	if err != nil || gotActor.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_RUNNING {
		t.Fatalf("expected RUNNING after resume, got state=%v err=%v", gotActor.GetStatus().GetState(), err)
	}

	// 4. Suspend again -> unauthorized callers are refused AND Actor remains SUSPENDED.
	if _, err := sup.bridge.SuspendActor(ctx, &ateapipb.SuspendActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "view-1"},
	}); err != nil {
		t.Fatalf("SuspendActor #2: %v", err)
	}

	// 4a. Unauthenticated request -> 401.
	unauthReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/", nil)
	unauthReq.Header.Set("ate-target-actor", "test-ns/view-1")
	unauthResp, err := bearerClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauthenticated GET /: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated caller, got %d", unauthResp.StatusCode)
	}

	// 4b. mTLS client cert with denied SPIFFE ID -> 403.
	deniedCert := mintTestSPIFFECert(t, pki, deniedSPIFFE)
	deniedClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      caPool,
				Certificates: []tls.Certificate{deniedCert},
				MinVersion:   tls.VersionTLS12,
			},
		},
		Timeout: 10 * time.Second,
	}
	deniedReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/", nil)
	deniedReq.Header.Set("ate-target-actor", "test-ns/view-1")
	deniedResp, err := deniedClient.Do(deniedReq)
	if err != nil {
		t.Fatalf("denied SPIFFE GET /: %v", err)
	}
	_ = deniedResp.Body.Close()
	if deniedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for denied SPIFFE caller, got %d", deniedResp.StatusCode)
	}

	// Verify Actor remained SUSPENDED (unauthorized requests did NOT resume it).
	stillSuspended, err := sup.bridge.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "view-1"},
	})
	if err != nil || stillSuspended.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		t.Fatalf("expected Actor to stay SUSPENDED after refused calls, got state=%v err=%v", stillSuspended.GetStatus().GetState(), err)
	}

	// 5. mTLS client cert with allowlisted SPIFFE ID succeeds and resumes Actor.
	allowedCert := mintTestSPIFFECert(t, pki, allowedSPIFFE)
	allowedClient := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:      caPool,
				Certificates: []tls.Certificate{allowedCert},
				MinVersion:   tls.VersionTLS12,
			},
		},
		Timeout: 10 * time.Second,
	}
	allowedReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/mtls-ok", nil)
	allowedReq.Header.Set("ate-target-actor", "test-ns/view-1")
	allowedResp, err := allowedClient.Do(allowedReq)
	if err != nil {
		t.Fatalf("allowed SPIFFE GET /mtls-ok: %v", err)
	}
	allowedBody, _ := io.ReadAll(allowedResp.Body)
	_ = allowedResp.Body.Close()
	if allowedResp.StatusCode != http.StatusOK || strings.TrimSpace(string(allowedBody)) != "actor-ok:/mtls-ok" {
		t.Fatalf("unexpected allowlisted mTLS response: status=%d body=%q", allowedResp.StatusCode, string(allowedBody))
	}
}

func TestKagentActorSpawnWorkingDirectory(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	pki, err := GenerateLocalPKI(filepath.Join(tmpDir, "pki"), "spawn-cwd-test", "")
	if err != nil {
		t.Fatalf("GenerateLocalPKI: %v", err)
	}
	callerTokFile := filepath.Join(tmpDir, "caller-token")
	const validCallerToken = "test-spawn-cwd-token"
	if err := os.WriteFile(callerTokFile, []byte(validCallerToken+"\n"), 0o600); err != nil {
		t.Fatalf("writing caller token: %v", err)
	}

	shimPath := filepath.Join(tmpDir, actorShimFilename())
	if err := compileActorShim(ctx, shimPath); err != nil {
		t.Fatalf("compileActorShim: %v", err)
	}
	unsipRoot := ""
	if runtime.GOOS == "darwin" {
		unsipRoot = filepath.Join(tmpDir, "unsip-root")
		if err := prepareUnsipRoot(ctx, unsipRoot); err != nil {
			t.Fatalf("prepareUnsipRoot: %v", err)
		}
	}

	sup := &KagentSupervisor{
		Namespace:       "test-ns",
		dir:             tmpDir,
		pki:             pki,
		CallerTokenFile: callerTokFile,
		runCtx:          ctx,
		resolved: ResolvedKagentPaths{
			ActorShimLib: shimPath,
			UnsipRoot:    unsipRoot,
		},
		cfg: Config{Namespace: "test-ns"},
	}
	sup.bridge = newAteapiBridge(sup)
	t.Cleanup(func() {
		for _, srv := range sup.httpServers {
			_ = srv.Close()
		}
		for _, srv := range sup.grpcServers {
			srv.Stop()
		}
		sup.bridge.mu.Lock()
		for _, rec := range sup.bridge.actors {
			rec.Proc.stop()
		}
		sup.bridge.mu.Unlock()
	})

	usedPorts := map[int]bool{}
	_, routerURL, err := sup.StartAteServers(ctx, usedPorts)
	if err != nil {
		t.Fatalf("StartAteServers: %v", err)
	}

	pyServer := `
import asyncio, http.server, json, os, pathlib, socketserver, subprocess, sys

PORT = int(os.environ["KAKT_ACTOR_GRPC_PORT"])

class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    def log_message(self, fmt, *args):
        pass
    def do_GET(self):
        if self.path == "/readyz":
            body = b"ready"
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
            return
        try:
            os.makedirs("/data/workspace", exist_ok=True)
            pathlib.Path("/data/workspace/from_parent.txt").write_text("parent-data-ok")

            # 1. subprocess.run(['pwd'], cwd='/data')
            r1 = subprocess.run(["pwd"], cwd="/data", check=True, capture_output=True, text=True)

            # 2. asyncio.create_subprocess_exec(..., cwd='/data')
            async def run_async():
                proc = await asyncio.create_subprocess_exec(
                    "pwd", cwd="/data", stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE
                )
                out, _ = await proc.communicate()
                return proc.returncode, out.decode().strip()

            rc2, out2 = asyncio.run(run_async())

            # 3. Child started in /data/workspace sees files written by parent under /data/workspace.
            r3 = subprocess.run(
                [sys.executable, "-c", "import pathlib; print(pathlib.Path('from_parent.txt').read_text())"],
                cwd="/data/workspace",
                check=True,
                capture_output=True,
                text=True,
            )
            payload = json.dumps({
                "pwd_sync": r1.stdout.strip(),
                "pwd_async_rc": rc2,
                "pwd_async": out2,
                "child_read": r3.stdout.strip(),
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)
        except Exception as exc:
            import traceback
            err = traceback.format_exc().encode()
            self.send_response(500)
            self.send_header("Content-Length", str(len(err)))
            self.end_headers()
            self.wfile.write(err)

class ThreadedHTTP(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

ThreadedHTTP(("127.0.0.1", PORT), Handler).serve_forever()
`
	if _, err := sup.bridge.CreateAtespace(ctx, &ateapipb.CreateAtespaceRequest{
		Atespace: &ateapipb.Atespace{Metadata: &ateapipb.ResourceMetadata{Name: "test-ns"}},
	}); err != nil {
		t.Fatalf("CreateAtespace: %v", err)
	}
	if _, err := sup.bridge.CreateActorTemplate(ctx, &ateapipb.CreateActorTemplateRequest{
		ActorTemplate: &ateapipb.ActorTemplate{
			Metadata: &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "cwd-tpl"},
			Containers: []*ateapipb.Container{
				{
					Name:    "runtime",
					Command: []string{"python3", "-u", "-c", pyServer},
					WakeupProbe: &ateapipb.WakeupProbe{
						HttpGet: &ateapipb.HttpGetAction{Path: "/readyz", Port: 80},
					},
				},
			},
		},
	}); err != nil {
		t.Fatalf("CreateActorTemplate: %v", err)
	}
	if _, err := sup.bridge.CreateActor(ctx, &ateapipb.CreateActorRequest{
		Actor: &ateapipb.Actor{
			Metadata:      &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "cwd-actor"},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: "test-ns", Name: "cwd-tpl"},
		},
	}); err != nil {
		t.Fatalf("CreateActor: %v", err)
	}

	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(pki.CACertPEM)
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: caPool, MinVersion: tls.VersionTLS12},
		},
		Timeout: 15 * time.Second,
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, routerURL+"/check", nil)
	req.Header.Set("ate-target-actor", "test-ns/cwd-actor")
	req.Header.Set("Authorization", "Bearer "+validCallerToken)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /check: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s\nactor logs:\n%s", resp.StatusCode, string(body), sup.bridge.actorLogsString("test-ns", "cwd-actor"))
	}
	const want = `{"pwd_sync": "/data", "pwd_async_rc": 0, "pwd_async": "/data", "child_read": "parent-data-ok"}`
	if strings.TrimSpace(string(body)) != want {
		t.Fatalf("unexpected child cwd check result: got %s, want %s", string(body), want)
	}
}

func TestKagentStableCallerUIDAndTokenReviewProxy(t *testing.T) {
	tmpDir := t.TempDir()
	secDir := filepath.Join(tmpDir, "kagent", "secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	uid1, err := ensureStableCallerUID(secDir)
	if err != nil || uid1 == "" {
		t.Fatalf("ensureStableCallerUID #1: uid=%q err=%v", uid1, err)
	}
	uid2, err := ensureStableCallerUID(secDir)
	if err != nil || uid2 != uid1 {
		t.Fatalf("expected stable caller UID across restarts: got %q, want %q (err=%v)", uid2, uid1, err)
	}

	// Simulate --fresh wiping stateDir.
	freshSecDir := filepath.Join(t.TempDir(), "kagent", "secrets")
	if err := os.MkdirAll(freshSecDir, 0o700); err != nil {
		t.Fatalf("MkdirAll fresh: %v", err)
	}
	uidFresh, err := ensureStableCallerUID(freshSecDir)
	if err != nil || uidFresh == "" || uidFresh == uid1 {
		t.Fatalf("expected new caller UID on fresh state: got %q (prev %q) err=%v", uidFresh, uid1, err)
	}

	// Mock upstream kube-apiserver returning an ephemeral random SA UID on TokenReview.
	var mockMu sync.Mutex
	ephemeralUID := "random-ephemeral-uid-1"
	upstreamAPI := http.NewServeMux()
	upstreamAPI.HandleFunc("/apis/authentication.k8s.io/v1/tokenreviews", func(w http.ResponseWriter, r *http.Request) {
		mockMu.Lock()
		u := ephemeralUID
		mockMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"kind":"TokenReview","apiVersion":"authentication.k8s.io/v1","status":{"authenticated":true,"audiences":["kagent-invocation"],"user":{"username":"system:serviceaccount:test-ns:kagent-caller","uid":%q}}}`, u)
	})
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock api: %v", err)
	}
	apiSrv := &http.Server{Handler: upstreamAPI}
	go func() { _ = apiSrv.Serve(apiLn) }()
	t.Cleanup(func() { _ = apiSrv.Close() })

	sup := &KagentSupervisor{
		Namespace: "test-ns",
		dir:       tmpDir,
		CallerUID: uid1,
		restCfg:   &rest.Config{Host: "http://" + apiLn.Addr().String()},
	}
	t.Cleanup(func() {
		for _, srv := range sup.httpServers {
			_ = srv.Close()
		}
	})

	usedPorts := map[int]bool{}
	kcPath, err := sup.startControllerKubeProxy(usedPorts)
	if err != nil {
		t.Fatalf("startControllerKubeProxy: %v", err)
	}
	kcBytes, err := os.ReadFile(kcPath)
	if err != nil || !strings.Contains(string(kcBytes), "http://127.0.0.1:") {
		t.Fatalf("unexpected controller kubeconfig %q err=%v", string(kcBytes), err)
	}

	// Extract proxy URL from kubeconfig server line and verify TokenReview UID rewrite across ephemeral UID changes.
	var proxyURL string
	for _, line := range strings.Split(string(kcBytes), "\n") {
		if strings.Contains(line, "server:") {
			proxyURL = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "server:"))
			break
		}
	}
	if proxyURL == "" {
		t.Fatalf("missing server URL in kubeconfig: %s", string(kcBytes))
	}

	for _, nextEphemeral := range []string{"random-ephemeral-uid-1", "random-ephemeral-uid-2"} {
		mockMu.Lock()
		ephemeralUID = nextEphemeral
		mockMu.Unlock()
		resp, err := http.Post(proxyURL+"/apis/authentication.k8s.io/v1/tokenreviews", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("POST tokenreviews: %v", err)
		}
		var tr authenticationv1.TokenReview
		if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
			_ = resp.Body.Close()
			t.Fatalf("decode TokenReview: %v", err)
		}
		_ = resp.Body.Close()
		if !tr.Status.Authenticated || tr.Status.User.UID != uid1 {
			t.Fatalf("expected rewritten stable UID %q when upstream returned %q, got %q", uid1, nextEphemeral, tr.Status.User.UID)
		}
	}
}

func mintTestSPIFFECert(t *testing.T, pki *LocalPKI, spiffeID string) tls.Certificate {
	t.Helper()
	u, err := url.Parse(spiffeID)
	if err != nil {
		t.Fatalf("parse spiffeID %q: %v", spiffeID, err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: spiffeID},
		NotBefore:    time.Now().Add(-1 * time.Minute),
		NotAfter:     time.Now().Add(1 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         []*url.URL{u},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, pki.caCert, &key.PublicKey, pki.caKey)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("X509KeyPair: %v", err)
	}
	return cert
}

func writeMaskedTextFrame(w io.Writer, msg string) error {
	payload := []byte(msg)
	if len(payload) >= 126 {
		return fmt.Errorf("test helper only supports short frames")
	}
	mask := [4]byte{0x12, 0x34, 0x56, 0x78}
	frame := make([]byte, 2+4+len(payload))
	frame[0] = 0x81
	frame[1] = 0x80 | byte(len(payload))
	copy(frame[2:6], mask[:])
	for i, b := range payload {
		frame[6+i] = b ^ mask[i%4]
	}
	_, err := w.Write(frame)
	return err
}

func readServerTextFrame(r *bufio.Reader) (string, error) {
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return "", err
	}
	ln := int(hdr[1] & 0x7F)
	if ln == 126 {
		ext := make([]byte, 2)
		if _, err := io.ReadFull(r, ext); err != nil {
			return "", err
		}
		ln = int(binary.BigEndian.Uint16(ext))
	}
	payload := make([]byte, ln)
	if _, err := io.ReadFull(r, payload); err != nil {
		return "", err
	}
	return string(payload), nil
}
