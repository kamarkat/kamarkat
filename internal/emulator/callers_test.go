package emulator

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeCallerCalleeFixture(t *testing.T, dir string) string {
	t.Helper()

	calleePy := `
import json, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
import base64

def parse_allowed(raw):
    m = {}
    for item in raw.replace(",", " ").split():
        if "=" not in item:
            continue
        cid, rest = item.split("=", 1)
        if ":" not in rest:
            continue
        app, kind = rest.rsplit(":", 1)
        if kind in ("user", "service"):
            m[cid] = (app, kind)
    return m

def decode_jwt_payload(tok):
    parts = tok.split(".")
    if len(parts) != 3:
        raise ValueError("bad jwt")
    pad = parts[1] + "=" * (-len(parts[1]) % 4)
    return json.loads(base64.urlsafe_b64decode(pad))

ALLOWED = parse_allowed(os.environ.get("OIDC_ALLOWED_AZP", ""))
PROJECT_ID = os.environ.get("OIDC_PROJECT_ID", "")
ORG_ID = os.environ.get("OIDC_ORG_ID", "")

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        if self.path == "/env":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(json.dumps({
                "projectId": PROJECT_ID,
                "orgId": ORG_ID,
                "allowedAzp": os.environ.get("OIDC_ALLOWED_AZP", ""),
                "hasAllowedAzp": "OIDC_ALLOWED_AZP" in os.environ,
            }).encode())
            return
        self.send_response(404)
        self.end_headers()

    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        if n > 0:
            _ = self.rfile.read(n)
        if not ALLOWED:
            self.send_response(503)
            self.end_headers()
            self.wfile.write(b"no callers configured")
            return
        auth = self.headers.get("Authorization", "")
        if not auth.startswith("Bearer "):
            self.send_response(401)
            self.end_headers()
            return
        claims = decode_jwt_payload(auth[7:])
        if "at_hash" in claims:
            self.send_response(401)
            self.end_headers()
            self.wfile.write(b"id_token_presented")
            return
        aud = claims.get("aud", [])
        if isinstance(aud, str):
            aud = [aud]
        if PROJECT_ID not in aud:
            self.send_response(401)
            self.end_headers()
            self.wfile.write(b"invalid_audience")
            return
        if claims.get("tenant_id") != ORG_ID:
            self.send_response(403)
            self.end_headers()
            self.wfile.write(b"tenant_mismatch")
            return
        azp = claims.get("azp") or claims.get("client_id")
        if azp not in ALLOWED:
            self.send_response(403)
            self.end_headers()
            self.wfile.write(b"caller_not_allowed")
            return
        app_id, kind = ALLOWED[azp]
        if kind == "user" and (not claims.get("sub") or not claims.get("email")):
            self.send_response(400)
            self.end_headers()
            self.wfile.write(b"user_missing")
            return
        out = json.dumps({
            "accepted": True,
            "consumerAppId": app_id,
            "callerKind": kind,
            "tenantId": claims.get("tenant_id"),
            "sub": claims.get("sub"),
            "email": claims.get("email", ""),
        }).encode()
        self.send_response(202)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`

	callerPy := `
import json, os, urllib.parse, urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer

TOKEN_ENDPOINT = os.environ["OIDC_ISSUER_URL"].rstrip("/") + "/oauth/v2/token"
CLIENT_ID = os.environ["OIDC_SERVICE_CLIENT_ID"]
CLIENT_SECRET = os.environ["OIDC_SERVICE_CLIENT_SECRET"]
SCOPES = os.environ["OIDC_BACKEND_AUDIENCE_SCOPES"]
CALLEE_URL = os.environ["CALLEE_URL"]

def mint_service_token():
    data = urllib.parse.urlencode({
        "grant_type": "client_credentials",
        "client_id": CLIENT_ID,
        "client_secret": CLIENT_SECRET,
        "scope": SCOPES,
    }).encode()
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    req = urllib.request.Request(TOKEN_ENDPOINT, data=data, method="POST")
    with opener.open(req, timeout=5) as resp:
        return json.loads(resp.read().decode())["access_token"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        if self.path == "/emit":
            import traceback
            try:
                tok = mint_service_token()
                opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                req = urllib.request.Request(CALLEE_URL + "/consumer/v1/events", data=b'{"type":"order.placed"}', method="POST")
                req.add_header("Authorization", "Bearer " + tok)
                with opener.open(req, timeout=5) as resp:
                    body = json.loads(resp.read().decode())
                    status = resp.status
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(json.dumps({"upstreamStatus": status, "upstream": body}).encode())
            except Exception:
                tb = traceback.format_exc()
                self.send_response(500)
                self.end_headers()
                self.wfile.write(tb.encode())
            return
        self.send_response(404)
        self.end_headers()

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`

	if err := os.WriteFile(filepath.Join(dir, "callee.py"), []byte(calleePy), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "caller.py"), []byte(callerPy), 0o644); err != nil {
		t.Fatal(err)
	}

	yamlCfg := `name: callers-proof
namespace: callers-ns
tenantId: acme
appId: callee-api
mode: source

apps:
  - name: callee-api
    identity: callee-sa
    artifact:
      release: "ghcr.io/example/callee@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/callee.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8080
    readiness:
      http:
        port: http
        path: /healthz

  - name: uncalled-api
    identity: uncalled-sa
    artifact:
      release: "ghcr.io/example/callee@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/callee.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8082
    readiness:
      http:
        port: http
        path: /healthz

  - name: caller-svc
    identity: caller-sa
    dependsOn: [callee-api]
    backendDependencies: [callee-api]
    artifact:
      release: "ghcr.io/example/caller@sha256:2222222222222222222222222222222222222222222222222222222222222222"
      source:
        command: ["python3", "${repo}/caller.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8081
    env:
      CALLEE_URL: "${app.callee-api.url}"
      CALLEE_PROJECT_CHECK: "${app.callee-api.oidcProjectId}"
    readiness:
      http:
        port: http
        path: /healthz

callers:
  - name: producer-cli
    appId: order-producer
    backendDependencies: [callee-api]

routes:
  - path: /consumer/v1/
    target:
      app: callee-api
      port: http
    auth: verify
`
	cfgPath := filepath.Join(dir, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestConsumerCallersEndToEndAndRefusals(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	cfgPath := writeCallerCalleeFixture(t, dir)

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	emu, err := Start(ctx, cfg, filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// 1. Inspect injected env on callee-api and uncalled-api
	calleePort := emu.Descriptor.Apps["callee-api"]["http"]
	resp, err := http.Get(urlString("127.0.0.1", calleePort, "/env"))
	if err != nil {
		t.Fatalf("GET callee /env: %v", err)
	}
	var calleeEnv struct {
		ProjectID     string `json:"projectId"`
		OrgID         string `json:"orgId"`
		AllowedAzp    string `json:"allowedAzp"`
		HasAllowedAzp bool   `json:"hasAllowedAzp"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&calleeEnv)
	_ = resp.Body.Close()
	if calleeEnv.ProjectID != "proj-callee-api" || calleeEnv.OrgID != "acme" || !calleeEnv.HasAllowedAzp {
		t.Fatalf("unexpected callee identity env: %+v", calleeEnv)
	}
	for _, wantEntry := range []string{
		"svc-caller-svc=caller-svc:service",
		"user-caller-svc=caller-svc:user",
		"svc-producer-cli=order-producer:service",
		"user-producer-cli=order-producer:user",
	} {
		if !strings.Contains(calleeEnv.AllowedAzp, wantEntry) {
			t.Fatalf("callee OIDC_ALLOWED_AZP %q missing %q", calleeEnv.AllowedAzp, wantEntry)
		}
	}

	uncalledPort := emu.Descriptor.Apps["uncalled-api"]["http"]
	resp, err = http.Get(urlString("127.0.0.1", uncalledPort, "/env"))
	if err != nil {
		t.Fatalf("GET uncalled /env: %v", err)
	}
	var uncalledEnv struct {
		HasAllowedAzp bool `json:"hasAllowedAzp"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&uncalledEnv)
	_ = resp.Body.Close()
	if uncalledEnv.HasAllowedAzp {
		t.Fatalf("expected uncalled-api NOT to receive OIDC_ALLOWED_AZP")
	}

	// Uncalled receiver refuses callers with 503.
	if r, rErr := http.Post(urlString("127.0.0.1", uncalledPort, "/consumer/v1/events"), "application/json", strings.NewReader(`{}`)); rErr != nil || r.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 on uncalled-api, got err=%v resp=%v", rErr, r)
	} else {
		_ = r.Body.Close()
	}

	// 2. App-to-app service token flow (caller-svc -> client_credentials -> callee-api)
	callerPort := emu.Descriptor.Apps["caller-svc"]["http"]
	resp, err = http.Get(urlString("127.0.0.1", callerPort, "/emit"))
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(resp.Body)
			_ = resp.Body.Close()
			t.Fatalf("caller /emit failed: status=%d body=%s", resp.StatusCode, buf.String())
		}
		t.Fatalf("caller /emit failed: err=%v resp=%v", err, resp)
	}
	var emitOut struct {
		UpstreamStatus int `json:"upstreamStatus"`
		Upstream       struct {
			Accepted      bool   `json:"accepted"`
			ConsumerAppID string `json:"consumerAppId"`
			CallerKind    string `json:"callerKind"`
			TenantID      string `json:"tenantId"`
		} `json:"upstream"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&emitOut)
	_ = resp.Body.Close()
	if emitOut.UpstreamStatus != http.StatusAccepted || !emitOut.Upstream.Accepted ||
		emitOut.Upstream.ConsumerAppID != "caller-svc" || emitOut.Upstream.CallerKind != "service" || emitOut.Upstream.TenantID != "acme" {
		t.Fatalf("unexpected caller /emit result: %+v", emitOut)
	}

	// 3. Standalone caller ("producer-cli" -> appId "order-producer") via control API: service + user tokens
	mintControl := func(payload map[string]any) (int, string) {
		b, _ := json.Marshal(payload)
		r, err := http.Post(emu.Descriptor.Endpoints.Control+"/__emu/auth/token", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatalf("POST /__emu/auth/token: %v", err)
		}
		defer r.Body.Close()
		var res struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&res)
		return r.StatusCode, res.AccessToken
	}

	st, svcTok := mintControl(map[string]any{
		"caller": "producer-cli",
		"kind":   "service",
		"target": "callee-api",
	})
	if st != http.StatusOK || svcTok == "" {
		t.Fatalf("minting standalone caller service token failed: status=%d", st)
	}
	callCallee := func(tok string) (int, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, emu.Descriptor.Endpoints.Gateway+"/consumer/v1/events", strings.NewReader(`{"type":"order.placed"}`))
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /consumer/v1/events: %v", err)
		}
		defer r.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(r.Body).Decode(&out)
		return r.StatusCode, out
	}

	code, body := callCallee(svcTok)
	if code != http.StatusAccepted || body["consumerAppId"] != "order-producer" || body["callerKind"] != "service" {
		t.Fatalf("expected producer-cli service acceptance (202), got status=%d body=%v", code, body)
	}

	// User token for same standalone caller (with subject + email).
	if stBad, _ := mintControl(map[string]any{"caller": "producer-cli", "kind": "user", "target": "callee-api"}); stBad != http.StatusBadRequest {
		t.Fatalf("expected user token without sub/email to fail 400, got %d", stBad)
	}
	st, usrTok := mintControl(map[string]any{
		"caller": "producer-cli",
		"kind":   "user",
		"target": "callee-api",
		"sub":    "usr-42",
		"email":  "ada@acme.test",
	})
	if st != http.StatusOK || usrTok == "" {
		t.Fatalf("minting user caller token failed: status=%d", st)
	}
	code, body = callCallee(usrTok)
	if code != http.StatusAccepted || body["consumerAppId"] != "order-producer" || body["callerKind"] != "user" || body["sub"] != "usr-42" || body["email"] != "ada@acme.test" {
		t.Fatalf("expected producer-cli user acceptance (202), got status=%d body=%v", code, body)
	}

	// 4. Negative checks: undeclared caller refused (403), wrong tenant refused (403), wrong audience refused (401)
	_, rogueTok := mintControl(map[string]any{
		"azp":       "undeclared-caller-app",
		"target":    "callee-api",
		"tenant_id": "acme",
	})
	if c, _ := callCallee(rogueTok); c != http.StatusForbidden {
		t.Fatalf("expected undeclared caller to be refused 403, got %d", c)
	}

	_, wrongTenantTok := mintControl(map[string]any{
		"caller":    "producer-cli",
		"kind":      "service",
		"target":    "callee-api",
		"tenant_id": "other-tenant",
	})
	if c, _ := callCallee(wrongTenantTok); c != http.StatusForbidden {
		t.Fatalf("expected cross-tenant caller token to be refused 403, got %d", c)
	}

	_, wrongAudTok := mintControl(map[string]any{
		"azp":       "svc-producer-cli",
		"aud":       []string{"proj-uncalled-api"},
		"tenant_id": "acme",
	})
	if c, _ := callCallee(wrongAudTok); c != http.StatusUnauthorized {
		t.Fatalf("expected wrong-audience caller token to be refused 401, got %d", c)
	}

	// 5. OAuth2 /oauth/v2/token rejects wrong secret (401) and undeclared target scope (403).
	badSecretResp, err := http.PostForm(emu.Descriptor.Endpoints.OIDCIssuer+"/oauth/v2/token", url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {"svc-producer-cli"},
		"client_secret": {"wrong-secret"},
		"scope":         {"urn:zitadel:iam:org:project:id:proj-callee-api:aud"},
	})
	if err != nil || badSecretResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong secret, got err=%v resp=%v", err, badSecretResp)
	} else {
		_ = badSecretResp.Body.Close()
	}

	badScopeResp, err := http.PostForm(emu.Descriptor.Endpoints.OIDCIssuer+"/oauth/v2/token", url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {"svc-producer-cli"},
		"client_secret": {appServiceSecret("producer-cli")},
		"scope":         {"urn:zitadel:iam:org:project:id:proj-uncalled-api:aud"},
	})
	if err != nil || badScopeResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for undeclared target project scope, got err=%v resp=%v", err, badScopeResp)
	} else {
		_ = badScopeResp.Body.Close()
	}
}

func TestBackendDependenciesAndCallerValidationHardFailures(t *testing.T) {
	baseApp := func(name string) AppSpec {
		return AppSpec{
			Name: name,
			Artifact: AppArtifactSpec{
				Release: "ghcr.io/example/app@sha256:1111111111111111111111111111111111111111111111111111111111111111",
				Source:  &AppSourceSpec{Command: []string{"true"}},
			},
			Ports: []AppPortSpec{{Name: "http", ContainerPort: 8080}},
		}
	}

	t.Run("unknown target app fails", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mode = ModeSource
		a := baseApp("caller")
		a.BackendDependencies = []string{"nonexistent"}
		cfg.Apps = []AppSpec{a}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "unknown app") {
			t.Fatalf("expected unknown app error, got %v", err)
		}
	})

	t.Run("self dependency fails", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mode = ModeSource
		a := baseApp("self-app")
		a.BackendDependencies = []string{"self-app"}
		cfg.Apps = []AppSpec{a}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "lists itself") {
			t.Fatalf("expected self dependency error, got %v", err)
		}
	})

	t.Run("caller referencing unknown app fails", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mode = ModeSource
		cfg.Apps = []AppSpec{baseApp("callee")}
		cfg.Callers = []CallerSpec{{Name: "ext", BackendDependencies: []string{"missing"}}}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "unknown app") {
			t.Fatalf("expected unknown app error, got %v", err)
		}
	})

	t.Run("uncalled app allowedAzp reference fails validation", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Mode = ModeSource
		a := baseApp("lonely")
		a.Env = map[string]string{"BAD": "${app.lonely.allowedAzp}"}
		cfg.Apps = []AppSpec{a}
		if err := ValidateConfig(cfg); err == nil || !strings.Contains(err.Error(), "no callers") {
			t.Fatalf("expected no callers error, got %v", err)
		}
	})
}

func urlString(host string, port int, p string) string {
	return "http://" + host + ":" + strings.TrimSpace(strconvItoa(port)) + p
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
