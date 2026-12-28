#!/usr/bin/env python3
"""ADR-108 amendment 2026-12-25 (published apps), driven by 108-published-apps.sh.

Emits OK/BAD lines; DONE when it reaches the end.
"""
import json
import os
import subprocess
import sys
import time
from pathlib import Path

WORK, KAKT = Path(sys.argv[1]), sys.argv[2]
CFG = WORK / "emu.yaml"
NS = "tenant-pub"


def check(cond, good, wrong):
    print(f"OK\t{good}" if cond else f"BAD\t{wrong}", flush=True)


def run(*args, input=None):
    return subprocess.run([str(a) for a in args], capture_output=True, text=True, timeout=300, input=input)


def must(r, what):
    if r.returncode:
        raise SystemExit(f"BAD\t{what}: {(r.stderr or r.stdout).strip()[:1500]}")
    return r.stdout.strip()


(WORK / "api.py").write_text('''
import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer
class H(BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({"authorization": bool(self.headers.get("Authorization"))}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        # The application's own CORS: the platform replaces it with exactly the admitted app host.
        self.send_header("Access-Control-Allow-Origin", "*")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *a):
        pass
HTTPServer(("127.0.0.1", int(os.environ["APP_PORT"])), H).serve_forever()
''')
CFG.write_text(f"""name: pubapp
namespace: {NS}
tenantId: local_tenant
appId: pubapp
capabilities: {{observability: false, platformMcp: false, openfga: false, s3: true}}
s3: {{buckets: [exports]}}
mode: source
apps:
  - name: api
    artifact:
      release: "ghcr.io/example/pubapp-api@sha256:{'1' * 64}"
      source:
        command: ["python3", "{WORK}/api.py"]
        workdir: "{WORK}"
    ports:
      - name: http
        containerPort: 8080
        env: APP_PORT
    readiness:
      http: {{port: http, path: /healthz}}
      timeoutSeconds: 20
routes:
  - path: /api/
    target: {{app: api, port: http}}
    auth: inject
    appHosts: true
""")

must(run(KAKT, "emu", "up", "--name", "pubapp", "--config", CFG), "starting pubapp")
E = {}
for line in must(run(KAKT, "emu", "env", "--name", "pubapp"), "env").splitlines():
    if line.startswith("export ") and "=" in line:
        k, v = line[7:].split("=", 1)
        E[k] = v.strip("'\"")
kc = ["kubectl", "--kubeconfig", E["KAKT_KUBECONFIG"], "-n", NS]
creds = dict(l.split(" = ") for l in Path(E["KAKT_S3_CREDENTIALS_FILE"]).read_text().splitlines() if " = " in l)


def s3put(key, body, ctype):
    f = WORK / "obj"
    f.write_text(body)
    must(run("curl", "-sS", "-f", "--cacert", E["KAKT_CA_BUNDLE"], "--aws-sigv4", "aws:amz:us-east-1:s3",
             "-u", f"{creds['aws_access_key_id']}:{creds['aws_secret_access_key']}", "-H", f"Content-Type: {ctype}",
             "-T", f, f"{E['KAKT_S3_ENDPOINT']}/exports/{key}"), f"writing {key}")


def http(url, *headers, method="GET", cacert=None):
    args = ["curl", "-sS", "-D", "-", "-o", WORK / "body", "-X", method]
    if cacert:
        args += ["--cacert", cacert]
    for h in headers:
        args += ["-H", h]
    out = must(run(*args, url), f"{method} {url}")
    status = int(out.split("\n", 1)[0].split()[1])
    hdrs = {}
    for l in out.splitlines()[1:]:
        if ":" in l:
            k, v = l.split(":", 1)
            hdrs.setdefault(k.strip().lower(), []).append(v.strip())
    return status, hdrs, (WORK / "body").read_text()


def record(name, spec):
    return json.dumps({"apiVersion": "compute.nutgraf.in/v1alpha1", "kind": "PreviewAccess",
                       "metadata": {"name": name, "namespace": NS}, "spec": spec})


s3put("app/v1/index.html", "<!doctype html><title>v1</title>PUBLISHED-V1", "text/html")
s3put("app/v1/assets/app.js", "console.log('v1')", "application/javascript")
s3put("app/v2/index.html", "<!doctype html><title>v2</title>PUBLISHED-V2", "text/html")

# 2. A live workload is never public.
for name, target in (("pub-actor", {"actorRef": {"atespace": "default", "name": "x"}, "port": 5173, "expiresAt": "2099-01-01T00:00:00Z"}),
                     ("pub-job", {"jobRef": "x", "port": 5173, "expiresAt": "2099-01-01T00:00:00Z"})):
    r = run(*kc, "apply", "-f", "-", input=record(name, {**target, "access": "public", "ownerSubject": "someone"}))
    check(r.returncode != 0 and "never public" in (r.stderr + r.stdout), f"admission refuses a public record with {list(target)[0]}",
          f"a public record with {list(target)[0]} was admitted: {(r.stderr or r.stdout).strip()[:300]}")

# 1. A published host serves the export at its root to an anonymous browser.
must(run(*kc, "apply", "-f", "-", input=record("published", {"staticRef": {"bucket": "exports", "prefix": "app/v1/"},
                                                              "access": "public", "ownerSubject": "studio-owner"})), "creating the published record")
host = ""
for _ in range(60):
    st = json.loads(must(run(*kc, "get", "previewaccess", "published", "-o", "json"), "reading the record")).get("status", {})
    ready = any(c["type"] == "Ready" and c["status"] == "True" for c in st.get("conditions", []))
    if ready and st.get("host"):
        host = st["host"]
        break
    time.sleep(1)
check(bool(host), f"the published record is Ready at {host}", "the published record never became Ready")
base = E["KAKT_PREVIEW_HOST_URL"]
port = base.rsplit(":", 1)[1]
status, hdrs, body = http(base + "/", f"Host: {host}:{port}")
check(status == 200 and "PUBLISHED-V1" in body and "set-cookie" not in hdrs,
      "an anonymous request gets the export's index.html at the root, with no cookie", f"root answered {status} {body[:80]!r} cookie={'set-cookie' in hdrs}")
status, hdrs, body = http(base + "/classes/today", f"Host: {host}:{port}")
check(status == 200 and "PUBLISHED-V1" in body, "an app route falls back to the export's index.html", f"an app route answered {status} {body[:80]!r}")
status, hdrs, body = http(base + "/assets/app.js", f"Host: {host}:{port}")
check(status == 200 and "javascript" in ",".join(hdrs.get("content-type", [])), "an asset is served with its type",
      f"the asset answered {status} {hdrs.get('content-type')}")
status, _, _ = http(base + "/", f"Host: {host}:{port}", method="POST")
check(status == 405, "a published app answers only GET and HEAD", f"a POST answered {status}")

must(run(*kc, "patch", "previewaccess", "published", "--type", "merge", "-p", json.dumps({"spec": {"staticRef": {"bucket": "exports", "prefix": "app/v2/"}}})), "republishing")
time.sleep(2)
st = json.loads(must(run(*kc, "get", "previewaccess", "published", "-o", "json"), "reading the record")).get("status", {})
status, _, body = http(base + "/", f"Host: {host}:{port}")
check(st.get("host") == host and status == 200 and "PUBLISHED-V2" in body, "republishing serves the new export at the same host",
      f"after republishing host={st.get('host')} answered {status} {body[:80]!r}")

# 3 and 4. The application's appHosts route: CORS for its app hosts only, no cookie, no platform identity.
gw, ca, origin = E["KAKT_GATEWAY_URL"], E["KAKT_CA_BUNDLE"], f"http://{host}:{port}"
status, hdrs, body = http(gw + "/api/echo", f"Origin: {origin}", cacert=ca)
check(status == 200 and hdrs.get("access-control-allow-origin") == [origin] and "access-control-allow-credentials" not in hdrs,
      "the route grants CORS to its own app host only, replacing the application's own, with no credentials mode",
      f"app host got {status} allow-origin={hdrs.get('access-control-allow-origin')} credentials={hdrs.get('access-control-allow-credentials')}")
check(status == 200 and json.loads(body)["authorization"] is False, "an app host's request reaches the application with no platform identity",
      f"the application saw authorization={body[:80]!r}")
status, hdrs, _ = http(gw + "/api/echo", f"Origin: {origin}", "Access-Control-Request-Method: POST", method="OPTIONS", cacert=ca)
check(status == 204 and hdrs.get("access-control-allow-origin") == [origin], "a preflight from the app host is answered for that host",
      f"preflight answered {status} {hdrs.get('access-control-allow-origin')}")
status, _, _ = http(gw + "/api/echo", f"Origin: {origin}", "Cookie: session=abc", cacert=ca)
check(status == 403, "a credentialed (cookie) request from the app host is refused", f"a cookie request answered {status}")
status, hdrs, _ = http(gw + "/api/echo", "Origin: http://elsewhere.localhost:1", cacert=ca)
check("access-control-allow-origin" not in hdrs, "another origin gets no CORS grant (the application's own is removed)",
      f"another origin got {hdrs.get('access-control-allow-origin')}")
status, _, body = http(gw + "/api/echo", cacert=ca)
check(status == 200 and json.loads(body)["authorization"] is True, "the route's own injection still serves the application's own callers",
      f"a same-origin call saw {body[:80]!r}")

print("DONE")
