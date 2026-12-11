# Sample Consumer (`kakt emu` Conformance Example)

Minimal multi-service consumer application demonstrating how any repository wires itself onto `kakt emu` with zero consumer-specific code in Kamarkat:

- **Two apps (`worker-svc`, `gateway-api`):** Declared under `apps:` with `dependsOn`, projected `ServiceAccount` tokens (`KAKT_IDENTITY_TOKEN_FILE`), an `internal: true` port (`9090` -> `INTERNAL_PORT`) blocked from sandbox egress under ADR-106, and both `release` and `source` artifacts.
- **Declared routing & webhooks:** AgentGateway routes `/api/` (with RS256 OIDC injection) and `/v1/webhooks/sample` (raw body + HMAC verification) to `gateway-api`.
- **Typed variables & capabilities:** Enables `credits` and `observability`, wiring `${repo}`, `${app.worker-svc.url}`, `${binding.KAKT_CREDITS_URL}`, and `${secret.webhook.hmac_secret}` cleanly in `kamarkat-emu.yaml`.

## Quick start

```bash
# Release mode (default): runs imageMap commands matching each app's @sha256: digest
kakt emu up --config kamarkat-emu.yaml --mode release

# Source mode: runs artifact.source.command directly in workdir
kakt emu up --config kamarkat-emu.yaml --mode source

# Trigger a local signed webhook through AgentGateway
kakt emu webhook send sample --event ping --payload '{"ok":true}'

# Tear down cleanly
kakt emu down
```

---

## `kamarkat-emu.yaml`

```yaml
name: sample-consumer
namespace: sample-ns
tenantId: sample-tenant
appId: sample-app

capabilities:
  credits: true
  observability: true

secrets:
  webhook:
    hmac_secret: sample-hmac-secret

imageMap:
  "ghcr.io/example/sample-worker@sha256:1111111111111111111111111111111111111111111111111111111111111111":
    command: ["python3", "${repo}/release/worker.py"]
  "ghcr.io/example/sample-api@sha256:2222222222222222222222222222222222222222222222222222222222222222":
    command: ["python3", "${repo}/release/api.py"]

apps:
  - name: worker-svc
    identity: worker-sa
    artifact:
      release: "ghcr.io/example/sample-worker@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/src/worker.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8081
    readiness:
      http:
        port: http
        path: /healthz
      timeoutSeconds: 20

  - name: gateway-api
    identity: api-sa
    dependsOn: [worker-svc]
    artifact:
      release: "ghcr.io/example/sample-api@sha256:2222222222222222222222222222222222222222222222222222222222222222"
      source:
        command: ["python3", "${repo}/src/api.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8080
      - name: internal
        containerPort: 9090
        env: INTERNAL_PORT
        internal: true
    env:
      WORKER_URL: "${app.worker-svc.url}"
      CREDITS_ENDPOINT: "${binding.KAKT_CREDITS_URL}"
      WEBHOOK_SECRET: "${secret.webhook.hmac_secret}"
    readiness:
      http:
        port: http
        path: /healthz
      timeoutSeconds: 20

routes:
  - path: /api/
    target:
      app: gateway-api
      port: http
    auth: inject
  - path: /v1/webhooks/sample
    target:
      app: gateway-api
      port: http
    auth: none

webhooks:
  - name: sample
    path: /v1/webhooks/sample
    secret: "${secret.webhook.hmac_secret}"
```

---

## Services

### `release/worker.py`

```python
import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"service": "worker", "mode": "release"}).encode())

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
```

### `release/api.py`

```python
import hashlib
import hmac
import json
import os
import threading
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer


def fetch_worker():
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(os.environ["WORKER_URL"] + "/work", timeout=3) as resp:
        return json.loads(resp.read().decode())


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        token_file = os.environ.get("KAKT_IDENTITY_TOKEN_FILE", "")
        has_token = bool(token_file and os.path.exists(token_file))
        payload = {
            "service": "api",
            "mode": "release",
            "worker": fetch_worker(),
            "authHeaderPresent": self.headers.get("Authorization", "").startswith("Bearer "),
            "creditsConfigured": bool(os.environ.get("CREDITS_ENDPOINT")),
            "hasIdentityToken": has_token,
        }
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(payload).encode())

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        secret = os.environ.get("WEBHOOK_SECRET", "").encode()
        expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
        got = self.headers.get("X-Hub-Signature-256", "")
        if not hmac.compare_digest(expected, got):
            self.send_response(401)
            self.end_headers()
            self.wfile.write(b"invalid webhook signature")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"verified": True, "event": self.headers.get("X-Kakt-Webhook-Event", "")}).encode())

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    internal_port = int(os.environ["INTERNAL_PORT"])
    internal_srv = HTTPServer(("127.0.0.1", internal_port), Handler)
    threading.Thread(target=internal_srv.serve_forever, daemon=True).start()
    HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
```

### `src/worker.py`

```python
import json
import os
from http.server import BaseHTTPRequestHandler, HTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"service": "worker", "mode": "source"}).encode())

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
```

### `src/api.py`

```python
import hashlib
import hmac
import json
import os
import threading
import urllib.request
from http.server import BaseHTTPRequestHandler, HTTPServer


def fetch_worker():
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    with opener.open(os.environ["WORKER_URL"] + "/work", timeout=3) as resp:
        return json.loads(resp.read().decode())


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/healthz":
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")
            return
        token_file = os.environ.get("KAKT_IDENTITY_TOKEN_FILE", "")
        has_token = bool(token_file and os.path.exists(token_file))
        payload = {
            "service": "api",
            "mode": "source",
            "worker": fetch_worker(),
            "authHeaderPresent": self.headers.get("Authorization", "").startswith("Bearer "),
            "creditsConfigured": bool(os.environ.get("CREDITS_ENDPOINT")),
            "hasIdentityToken": has_token,
        }
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps(payload).encode())

    def do_POST(self):
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        secret = os.environ.get("WEBHOOK_SECRET", "").encode()
        expected = "sha256=" + hmac.new(secret, body, hashlib.sha256).hexdigest()
        got = self.headers.get("X-Hub-Signature-256", "")
        if not hmac.compare_digest(expected, got):
            self.send_response(401)
            self.end_headers()
            self.wfile.write(b"invalid webhook signature")
            return
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.end_headers()
        self.wfile.write(json.dumps({"verified": True, "event": self.headers.get("X-Kakt-Webhook-Event", "")}).encode())

    def log_message(self, *args):
        pass


if __name__ == "__main__":
    internal_port = int(os.environ["INTERNAL_PORT"])
    internal_srv = HTTPServer(("127.0.0.1", internal_port), Handler)
    threading.Thread(target=internal_srv.serve_forever, daemon=True).start()
    HTTPServer(("127.0.0.1", int(os.environ["PORT"])), Handler).serve_forever()
```

---

## Optional Extensions: Consumer Callers and Local GitHub Stand-In

Add `backendDependencies` + `callers[]` to test cross-service and external OIDC caller validation (`OIDC_ALLOWED_AZP` / `OIDC_PROJECT_ID` / `OIDC_ORG_ID`), or `capabilities.github: true` to run offline GitHub App repos, PRs, Actions release workflows (`oras`, `gh`, `github.packageOverrides`), and analytics provenance checks:

```yaml
capabilities:
  github: true

apps:
  - name: gateway-api
    appId: events-api
    # ... existing fields ...

callers:
  - name: event-producer
    appId: billing-worker
    backendDependencies: [gateway-api]

github:
  webhookName: sample
  orgs:
    - login: sample-org
  packageOverrides:
    "@acme/authoring-sdk": "${repo}/bin/authoring-cli.cjs"
```

```bash
# Mint a service caller token scoped to gateway-api's OIDC project
kakt emu token --caller event-producer --kind service --target gateway-api

# Mint a user caller token (also omits at_hash)
kakt emu token --caller event-producer --kind user --target gateway-api --sub alice --email alice@example.com
```
