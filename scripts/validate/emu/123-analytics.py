#!/usr/bin/env python3
"""ADR-123 Stage 1, run inside `kakt emu run` by 123-analytics.sh.

WHY THIS EXISTS

Each guarantee below is one line of SQL, one header or one claim in a token.
Drop the SECURITY DEFINER, append the scope filter to only the first cube, take
the application from a header, or sign whatever builder id a caller names, and
every happy path still works. So each is proven by a refusal as well as a
success, from the workload that should and should not be able to do it.

Emits OK/BAD lines; DONE when it reaches the end.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

WORK, KAKT, SAMPLE = Path(sys.argv[1]), sys.argv[2], Path(sys.argv[3])

# The contract's names, each equal to its Go constant (checked by
# scripts/validate/preflight/123-analytics-contract-names.sh).
HEADER_SCOPE = "x-analytics-scope"  # HeaderScope
HEADER_DIGEST = "x-analytics-digest"  # HeaderDigest
HEADER_AUTHORIZATION = "Authorization"  # HeaderAuthorization
BEARER_PREFIX = "Bearer "  # BearerPrefix
HEADER_CONTENT_TYPE = "Content-Type"  # HeaderContentType
MEDIA_TYPE_JSON = "application/json"  # MediaTypeJSON
CONTROL_PREFIX = "/__emu/analytics/"  # AnalyticsControlPrefix
CLOCK_PATH = CONTROL_PREFIX + "clock"
OCI_MANIFEST_MEDIA_TYPE = "application/vnd.oci.image.manifest.v1+json"  # OCIManifestMediaType
ARTEFACT_CONFIG_MEDIA_TYPE = "application/vnd.kamarkat.analytics.config.v1+json"  # ArtefactConfigMediaType
ARTEFACT_LAYER_MEDIA_TYPE = "application/vnd.kamarkat.analytics.layer.v1.tar"  # ArtefactLayerMediaType
MANIFEST_FILE = "analytics.json"  # ManifestFile
LAYOUT = ("dbt/", "cube/", "app/")
DB_ADMIN_ROLE = "kakt"  # the emulator Postgres superuser
# Cube's own REST API, not part of the platform contract.
CUBE_LOAD_PATH = "/v1/load"
NS = "tenant-example-shop"
KUBECONFIG = os.environ["KAKT_KUBECONFIG"]
EMU = os.environ["KAKT_EMU_URL"]


def ok(m): print(f"OK\t{m}", flush=True)
def bad(m): print(f"BAD\t{m}", flush=True)


def check(cond, good, wrong):
    (ok if cond else bad)(good if cond else wrong)
    return cond


def wait_env(name, timeout=90):
    p = WORK / f"{name}.env"
    end = time.time() + timeout
    while time.time() < end:
        if p.exists():
            env = dict(l.split("=", 1) for l in p.read_text().splitlines() if "=" in l)
            files = [v for k, v in env.items() if k.endswith("TOKEN_FILE")]
            if all(Path(f).exists() for f in files):
                return env
        time.sleep(0.5)
    raise SystemExit(f"BAD\t{name} never started with its variables")


def psql(env, sql, user=None, password=True):
    e = {"PATH": os.environ["PATH"], "PGCONNECT_TIMEOUT": "5"}
    if password:
        e["PGPASSWORD"] = Path(env["ANALYTICS_DB_PASSWORD_FILE"]).read_text().strip()
    r = subprocess.run(["psql", "-X", "-A", "-t", "-v", "ON_ERROR_STOP=1",
                        "-h", env["ANALYTICS_DB_HOST"], "-p", env["ANALYTICS_DB_PORT"],
                        "-U", user or env["ANALYTICS_DB_USER"], "-d", env["ANALYTICS_DB_NAME"], "-c", sql],
                       capture_output=True, text=True, env=e)
    return r.returncode, r.stdout.strip(), r.stderr.strip()


def append(ing, key, digest, scope, amount):
    sql = (f"SELECT raw.append('{key}', '{digest}', '{scope}', 'order', now(), "
           f"'{{\"amount\": {amount}}}'::jsonb)::text")
    return psql(ing, sql)


def kubectl(*args, input=None):
    r = subprocess.run(["kubectl", "--kubeconfig", KUBECONFIG, "-n", NS, *args],
                       capture_output=True, text=True, input=input)
    return r.returncode, r.stdout, r.stderr


def apply_modelset(name, artefact, build_request=""):
    doc = {"apiVersion": "analytics.kamarkat.io/v1alpha1", "kind": "AnalyticsModelSet",
           "metadata": {"name": name, "namespace": NS},
           "spec": {"artefact": artefact, "refreshSeconds": 300, "models": ["orders"], "buildRequest": build_request}}
    rc, _, err = kubectl("apply", "-f", "-", input=json.dumps(doc))
    if rc != 0:
        raise SystemExit(f"BAD\tapplying {name}: {err.strip()}")


def status(name):
    rc, out, _ = kubectl("get", "analyticsmodelsets", name, "-o", "json")
    return json.loads(out).get("status", {}) if rc == 0 else None


def wait_status(name, pred, timeout=300):
    end, st = time.time() + timeout, None
    while time.time() < end:
        st = status(name)
        if st is not None and pred(st):
            return st
        time.sleep(2)
    return st


def publish(env, src, repo, org):
    e = {**os.environ, **env}
    r = subprocess.run([KAKT, "emu", "analytics", "publish", "--dir", str(src), "--repository", repo,
                        "--source-uri", f"https://github.com/{org}/business-release",
                        "--commit", "0123456789abcdef0123456789abcdef01234567"],
                       capture_output=True, text=True, env=e)
    return r.returncode, r.stdout, r.stderr


def cube(token_file, scope, digest, query, path=CUBE_LOAD_PATH):
    q = urllib.parse.urlencode({"query": json.dumps(query)})
    req = urllib.request.Request(f"{CUBE}{path}?{q}")
    if token_file:
        req.add_header(HEADER_AUTHORIZATION, BEARER_PREFIX + Path(token_file).read_text().strip())
    if scope is not None:
        req.add_header(HEADER_SCOPE, scope)
    if digest is not None:
        req.add_header(HEADER_DIGEST, digest)
    try:
        with urllib.request.urlopen(req, timeout=120) as r:
            return r.status, json.loads(r.read())
    except urllib.error.HTTPError as e:
        return e.code, json.loads(e.read() or b"{}")


TOTALS = {"measures": ["orders.count", "orders.total"], "dimensions": ["orders.watermark"]}


def row(code, body):
    return body.get("data", [{}])[0] if code == 200 and body.get("data") else {}


ing = wait_env("ingest")
reader = wait_env("reader")
builder = wait_env("builder")
bystander = wait_env("bystander")
CUBE = reader["ANALYTICS_CUBE_URL"]

# 7. Start reliably: every declared workload got exactly its own variables.
check(set(ing) >= {"ANALYTICS_DB_USER", "ANALYTICS_DB_PASSWORD_FILE"} and "ANALYTICS_TOKEN_FILE" not in ing,
      "the ingestion workload received the ingest credential, as a 0600 file", f"ingest variables: {sorted(ing)}")
check("ANALYTICS_DB_PASSWORD_FILE" not in reader and "ANALYTICS_TOKEN_FILE" in reader,
      "the calling workload received Cube and its own token, and no database credential", f"reader variables: {sorted(reader)}")
check(not bystander, "an undeclared workload received nothing", f"bystander variables: {sorted(bystander)}")
check(oct(Path(ing["ANALYTICS_DB_PASSWORD_FILE"]).stat().st_mode & 0o777) == "0o600",
      "the ingest password file is 0600", "the ingest password file is not 0600")

# 1. Write facts; follow-up 3: the landing transaction id.
rc, x_a1, err = append(ing, "a1", "d-a1", "A", 10)
check(rc == 0 and x_a1.isdigit(), f"raw.append returns the fact's landing id ({x_a1})", f"raw.append failed: {err}")
append(ing, "a2", "d-a2", "A", 5)
append(ing, "b1", "d-b1", "B", 20)
rc, again, _ = append(ing, "a1", "d-a1", "A", 10)
check(again == x_a1, "a repeated key with the same digest returns the original landing id", f"repeat returned {again}, first {x_a1}")
rc, _, err = append(ing, "a1", "d-OTHER", "A", 99)
check(rc != 0 and "different content digest" in err, "a repeated key with a different digest is refused, naming the key", f"conflicting repeat: rc={rc} {err}")
rc, _, err = psql(ing, "SELECT count(*) FROM raw.facts")
check(rc != 0, "the ingest role cannot read raw", "the ingest role read raw.facts")
rc, _, err = psql(ing, "INSERT INTO raw.key_registry(key, content_digest) VALUES ('x', 'y')")
check(rc != 0, "the ingest role cannot write raw directly", "the ingest role inserted into raw directly")

# 2. Submit a model set. Follow-up 1: an organisation never declared before.
rc, out, err = publish(builder, SAMPLE, "example/shop-analytics", "customer-org-never-seen")
pub = json.loads(out) if rc == 0 else {}
check(rc == 0 and pub.get("artefact"), f"the declared builder published and signed {pub.get('digest', '')[:19]}…", f"publish failed: {err.strip()}")
ref_a, dig_a = pub["artefact"], pub["digest"]
rc, _, err = publish({**builder, "ANALYTICS_SIGNING_TOKEN_FILE": reader["ANALYTICS_TOKEN_FILE"]}, SAMPLE, "example/other", "customer-org")
check(rc != 0 and ("401" in err or "403" in err), "a signing request with any other identity is refused", f"signing with the reader's token: rc={rc} {err.strip()}")
# The registry is the platform's and admits declared builders only.
def registry_get(token_file):
    req = urllib.request.Request(f"http://{builder['ANALYTICS_REGISTRY']}/v2/")
    if token_file:
        req.add_header(HEADER_AUTHORIZATION, "Bearer " + Path(token_file).read_text().strip())
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
for label, tok, want in (("without a token", None, 401), ("with a calling workload's token", reader["ANALYTICS_TOKEN_FILE"], 401),
                         ("as the declared builder", builder["ANALYTICS_SIGNING_TOKEN_FILE"], 200)):
    code = registry_get(tok)
    check(code == want, f"the registry answers {want} {label}", f"registry {label}: HTTP {code}, want {want}")

apply_modelset("release-a", ref_a)
st = wait_status("release-a", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st and st.get("phase") == "Ready" and all(m["ready"] for m in st.get("models", [])),
      f"model set release-a is Ready, per model ({st and st.get('models')})", f"release-a: {st}")
wm1 = st["watermark"]
check(st.get("previousWatermark", "") == "", "the first build has no previous watermark", f"first build previous: {st.get('previousWatermark')}")
check(int(x_a1) < int(wm1), f"the build's watermark ({wm1}) is above the fact's landing id ({x_a1})", f"watermark {wm1} <= landing id {x_a1}")

# 3. Query it; 4. scope enforced.
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", dig_a, TOTALS)
r = row(code, body)
check(r.get("orders.count") == "2" and r.get("orders.total") == "15" and r.get("orders.watermark") == wm1,
      f"scope A reads its 2 facts and the build's watermark {wm1}", f"scope A: HTTP {code} {body}")
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "B", dig_a, TOTALS)
check(row(code, body).get("orders.count") == "1", "scope B reads only its own fact", f"scope B: HTTP {code} {body}")
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", dig_a,
                  {"measures": ["orders.count"], "filters": [{"or": [{"member": "orders.scope", "operator": "equals", "values": ["B"]},
                                                                      {"member": "orders.scope", "operator": "set"}]}]})
check(row(code, body).get("orders.count") == "2", "a filter naming another scope can't widen the result", f"widening filter: HTTP {code} {body}")
for label, tok, scope, dig, want in [
    ("no token", None, "A", dig_a, 401),
    ("a token for another audience", builder["ANALYTICS_SIGNING_TOKEN_FILE"], "A", dig_a, 401),
    ("no scope", reader["ANALYTICS_TOKEN_FILE"], None, dig_a, 401),
    ("an unknown digest", reader["ANALYTICS_TOKEN_FILE"], "A", "sha256:" + "0" * 64, 403),
]:
    code, body = cube(tok, scope, dig, {"measures": ["orders.count"]})
    check(code == want, f"{label} is refused ({code})", f"{label}: HTTP {code} {body}")

# 6. Refresh; follow-up 2: both bounds.
_, x_a3, _ = append(ing, "a3", "d-a3", "A", 1)
apply_modelset("release-a", ref_a, build_request="activate-1")
st = wait_status("release-a", lambda s: s.get("observedBuildRequest") == "activate-1" and s.get("watermark") != wm1)
check(st and st.get("previousWatermark") == wm1 and int(x_a3) >= int(wm1) and int(x_a3) < int(st["watermark"]),
      f"the second build's bounds are [{wm1}, {st and st.get('watermark')}), and contain the new fact ({x_a3})", f"second build: {st}")
# Cube serves its result cache stale-while-revalidate, keyed on the serving
# build's watermark: a query just after a swap may still read the previous
# build, and says so. Every answer must match the build it names, and the new
# build must be served within seconds.
consistent, fresh = True, False
for _ in range(20):
    code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", dig_a, TOTALS)
    r = row(code, body)
    want = {wm1: "2", st["watermark"]: "3"}.get(r.get("orders.watermark"))
    consistent = consistent and want is not None and r.get("orders.count") == want
    if r.get("orders.watermark") == st["watermark"]:
        fresh = True
        break
    time.sleep(0.5)
check(consistent, "every result's watermark names the build its data came from", f"inconsistent result: HTTP {code} {body}")
check(fresh, "the new fact is served after the build, with the new watermark, within 10 seconds", f"after refresh: HTTP {code} {body}")

# 5. Two model sets side by side, then retire one.
second = Path(tempfile.mkdtemp())
shutil.copytree(SAMPLE, second, dirs_exist_ok=True)
(second / "cube/orders.yml").write_text((second / "cube/orders.yml").read_text().replace(
    "      - name: total\n", "      - name: average\n        sql: amount\n        type: avg\n      - name: total\n"))
rc, out, err = publish(builder, second, "example/shop-analytics", "customer-org-never-seen")
pub_b = json.loads(out) if rc == 0 else {}
apply_modelset("release-b", pub_b.get("artefact", ""))
st_b = wait_status("release-b", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st_b and st_b.get("phase") == "Ready", "a second model set is Ready beside the first", f"release-b: {st_b}")
code_b, body_b = cube(reader["ANALYTICS_TOKEN_FILE"], "A", pub_b.get("digest"), {"measures": ["orders.average"]})
code_a, body_a = cube(reader["ANALYTICS_TOKEN_FILE"], "A", dig_a, {"measures": ["orders.average"]})
check(code_b == 200 and code_a != 200, "each query is served by the digest it names", f"b: {code_b} {body_b}; a: {code_a} {body_a}")
kubectl("delete", "analyticsmodelsets", "release-a", "--wait=true", "--timeout=120s")
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", dig_a, {"measures": ["orders.count"]})
check(code == 403, "a deleted model set is no longer served", f"after delete: HTTP {code} {body}")
admin = {**ing, "ANALYTICS_DB_USER": DB_ADMIN_ROLE}
_, schemas, _ = psql(admin, "SELECT string_agg(nspname, ',') FROM pg_namespace WHERE nspname LIKE 'ms_%' OR nspname LIKE 'src_%'", password=False)
hex_a = dig_a.split(":")[1][:16]
check(hex_a not in (schemas or ""), "its schemas were dropped", f"schemas left: {schemas}")

# A failed dbt test is a named failure, and nothing is served.
broken = Path(tempfile.mkdtemp())
shutil.copytree(SAMPLE, broken, dirs_exist_ok=True)
(broken / "dbt/models/schema.yml").write_text((broken / "dbt/models/schema.yml").read_text().replace(
    "data_tests: [not_null]", "data_tests: [not_null, {accepted_values: {arguments: {values: ['A']}}}]"))
rc, out, err = publish(builder, broken, "example/shop-analytics", "customer-org-never-seen")
pub_c = json.loads(out) if rc == 0 else {}
apply_modelset("release-broken", pub_c.get("artefact", ""))
st_c = wait_status("release-broken", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st_c and st_c.get("phase") == "Failed" and st_c.get("reason") == "FailedTest" and "accepted_values" in st_c.get("message", ""),
      f"a failing dbt test fails the model set, named ({(st_c or {}).get('message', '')[:80]})", f"release-broken: {st_c}")
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", pub_c.get("digest"), {"measures": ["orders.count"]})
check(code == 403, "a failed model set is not served", f"failed set: HTTP {code} {body}")

# Retention (retentionDays: 3): the boundary each build used is the one applied,
# drops remove whole ingestion-time ranges below it, and a model set built
# incrementally through a drop equals one built from scratch.
def advance(days):
    req = urllib.request.Request(f"{EMU}{CLOCK_PATH}", data=json.dumps({"advanceDays": days}).encode(),
                                 headers={HEADER_CONTENT_TYPE: MEDIA_TYPE_JSON}, method="POST")
    with urllib.request.urlopen(req, timeout=120) as r:
        return json.loads(r.read())

def rebuild(name, artefact, request):
    apply_modelset(name, artefact, build_request=request)
    return wait_status(name, lambda s: s.get("observedBuildRequest") == request and s.get("phase") in ("Ready", "Failed"))

def table(schema):
    _, out, err = psql(admin, f"SELECT string_agg(order_key || ':' || scope || ':' || amount, ',' ORDER BY order_key) FROM {schema}.orders", password=False)
    return out

day0 = advance(2)
check(day0["retentionBoundary"] == "", "nothing is dropped inside the retention", f"after 2 days: {day0}")
append(ing, "r1", "d-r1", "A", 100)
st = rebuild("release-b", pub_b["artefact"], "retention-1")
check(st and st.get("phase") == "Ready" and not st.get("retentionBoundary"), "a build before any drop reports no retention boundary", f"release-b: {st}")
after = advance(2)
bound = after["retentionBoundary"]
check(bound != "", f"retention dropped the oldest ingestion day and recorded the boundary it applied ({bound})", f"after 4 days: {after}")
_, parts, _ = psql(admin, "SELECT count(*) FROM raw.facts WHERE ingested_at < '%s'" % bound, password=False)
_, kept, _ = psql(admin, "SELECT count(*) FROM raw.facts WHERE key IN ('r1')", password=False)
check(parts == "0" and kept == "1", "no fact before the boundary remains, and none after it was dropped", f"below boundary: {parts}; r1 kept: {kept}")
append(ing, "r2", "d-r2", "A", 200)
st = rebuild("release-b", pub_b["artefact"], "retention-2")
check(st and st.get("retentionBoundary") == bound and not st.get("previousRetentionBoundary"),
      f"the incremental build reports the boundary it used ({bound}), and the previous build's (none)", f"release-b: {st}")
_, rec, _ = psql(admin, f"SELECT to_char(retention_boundary AT TIME ZONE 'UTC', 'YYYY-MM-DD\"T\"HH24:MI:SS\"Z\"') FROM {st['servingSchema']}._build", password=False)
check(rec == bound, "the build record names the same boundary", f"_build retention_boundary: {rec}")

third = Path(tempfile.mkdtemp())
shutil.copytree(SAMPLE, third, dirs_exist_ok=True)
(third / "cube/orders.yml").write_text((third / "cube/orders.yml").read_text().replace(
    "      - name: total\n", "      - name: largest\n        sql: amount\n        type: max\n      - name: total\n"))
rc, out, err = publish(builder, third, "example/shop-analytics", "customer-org-never-seen")
pub_d = json.loads(out) if rc == 0 else {}
apply_modelset("release-fresh", pub_d.get("artefact", ""))
st_d = wait_status("release-fresh", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st_d and st_d.get("phase") == "Ready" and st_d.get("retentionBoundary") == bound,
      "a model set built from scratch reports the same boundary", f"release-fresh: {st_d}")
inc, fresh = table(st["servingSchema"]), table(st_d["servingSchema"])
check(inc == fresh and inc != "", f"the incrementally built and the from-scratch model sets hold identical rows ({inc})", f"incremental {inc!r} vs fresh {fresh!r}")
for scope, want in (("A", "300"), ("B", None)):
    code, body = cube(reader["ANALYTICS_TOKEN_FILE"], scope, pub_b["digest"], {"measures": ["orders.total"]})
    got = row(code, body).get("orders.total")
    check(got == want, f"scope {scope} reads only retained facts ({got})", f"scope {scope}: HTTP {code} {body}")

# The artefact format, reproduced by an independent implementation of the
# published rules (stdlib only): the same directory gives the same digest.
def sha(b):
    import hashlib
    return "sha256:" + hashlib.sha256(b).hexdigest()

def ustar(name, data):
    h = bytearray(512)
    def put(off, b): h[off:off + len(b)] = b
    put(0, name.encode()); put(100, b"0000644\0"); put(108, b"0000000\0"); put(116, b"0000000\0")
    put(124, b"%011o\0" % len(data)); put(136, b"00000000000\0"); put(148, b" " * 8); h[156] = ord("0")
    put(257, b"ustar\0"); put(263, b"00"); put(329, b"0000000\0"); put(337, b"0000000\0")
    put(148, b"%06o\0 " % sum(h))
    return bytes(h) + data + b"\0" * ((512 - len(data) % 512) % 512)

def tree(d):
    out = {}
    for p in sorted(Path(d).rglob("*")):
        rel = p.relative_to(d).as_posix()
        if p.is_file() and (rel == MANIFEST_FILE or rel.startswith(LAYOUT)):
            out[rel] = p.read_bytes()
    return out

def independent_digest(d):
    files = tree(d)
    layer = b"".join(ustar(n, files[n]) for n in sorted(files, key=lambda n: n.encode())) + b"\0" * 1024
    manifest = json.dumps({"schemaVersion": 2, "mediaType": OCI_MANIFEST_MEDIA_TYPE, "artifactType": ARTEFACT_CONFIG_MEDIA_TYPE,
                           "config": {"mediaType": ARTEFACT_CONFIG_MEDIA_TYPE, "digest": sha(b"{}"), "size": 2},
                           "layers": [{"mediaType": ARTEFACT_LAYER_MEDIA_TYPE, "digest": sha(layer), "size": len(layer)}]},
                          separators=(",", ":")).encode()
    return sha(manifest)

own = Path(tempfile.mkdtemp())
shutil.copytree(SAMPLE, own, dirs_exist_ok=True)
(own / "app").mkdir()
# Its own copy of the platform's source file, so it parses offline; the
# platform replaces it at build.
(own / "dbt/models/_kamarkat_sources.yml").write_text(
    "version: 2\nsources:\n  - name: kamarkat\n    schema: kamarkat\n    tables:\n      - name: facts\n      - name: facts_since_last_build\n")
(own / "app/lineage.json").write_text('{"metric": "revenue", "member": "orders.total", "model": "orders", "event": "order"}\n')
dbt_files = {k: v for k, v in tree(own).items() if k.startswith("dbt/")}
dbt_digest = sha(b"".join(p.encode() + b"\0" + sha(b).encode() + b"\n" for p, b in sorted(dbt_files.items(), key=lambda kv: kv[0].encode())))
(own / MANIFEST_FILE).write_text(json.dumps({"schemaVersion": 1, "dbtProject": {"digest": dbt_digest},
    "models": [{"id": "sales", "file": "cube/orders.yml", "digest": sha((own / "cube/orders.yml").read_bytes())}]}, indent=1))
want = independent_digest(own)
rc, out, err = publish(builder, own, "example/shop-analytics", "customer-org-never-seen")
pub_own = json.loads(out) if rc == 0 else {}
check(pub_own.get("digest") == want, f"an independent packer reproduces the published digest ({want[:19]}…)", f"independent {want} vs kakt {pub_own.get('digest')} {err.strip()}")
apply_modelset_models = lambda name, artefact, models: kubectl("apply", "-f", "-", input=json.dumps({
    "apiVersion": "analytics.kamarkat.io/v1alpha1", "kind": "AnalyticsModelSet", "metadata": {"name": name, "namespace": NS},
    "spec": {"artefact": artefact, "refreshSeconds": 300, "models": models}}))
apply_modelset_models("release-own", pub_own.get("artefact", ""), ["sales"])
st = wait_status("release-own", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st and st.get("phase") == "Ready" and [m["id"] for m in st.get("models", [])] == ["sales"],
      "the builder's own analytics.json, app/ file and copy of the kamarkat source are admitted and built, and spec.models resolves its ids", f"release-own: {st}")

# Joins, meta and internal cubes: a join must equate scopes, and a query across
# it returns only the caller's scope, even where keys collide across scopes.
def put_fact(key, scope, typ, payload):
    rc, out, err = psql(ing, f"SELECT raw.append('{key}', 'd-{key}', '{scope}', '{typ}', now(), '{json.dumps(payload)}'::jsonb)::text")
    if rc != 0:
        bad(f"landing {key}: {err}")

joined = Path(tempfile.mkdtemp())
shutil.copytree(SAMPLE, joined, dirs_exist_ok=True)
orders_sql = (joined / "dbt/models/orders.sql").read_text().replace("    ingested_at\n", "    ingested_at,\n    payload->>'customer' as customer_id\n")
(joined / "dbt/models/orders.sql").write_text(orders_sql)
(joined / "dbt/models/customers.sql").write_text(
    "{{ config(materialized='table') }}\nselect key as customer_key, scope, payload->>'id' as customer_id, payload->>'name' as name\n"
    "from {{ source('kamarkat', 'facts') }} where type = 'customer'\n")
SCHEMA = "{COMPILE_CONTEXT.security_context.schema}"
(joined / "cube/orders.yml").write_text(f"""cubes:
  - name: orders
    sql_table: "{SCHEMA}.orders"
    meta:
      lineage: orders-model
    joins:
      - name: customers
        relationship: many_to_one
        sql: "{{CUBE}}.scope = {{customers}}.scope AND ({{CUBE}}.customer_id = {{customers}}.customer_id)"
    measures:
      - name: total
        sql: amount
        type: sum
    dimensions:
      - name: scope
        sql: scope
        type: string
      - name: order_key
        sql: order_key
        type: string
        primary_key: true
      - name: customer_id
        sql: customer_id
        type: string
""")
(joined / "cube/customers.yml").write_text(f"""cubes:
  - name: customers
    sql_table: "{SCHEMA}.customers"
    meta:
      lineage: customers-model
    dimensions:
      - name: scope
        sql: scope
        type: string
      - name: customer_key
        sql: customer_key
        type: string
        primary_key: true
      - name: name
        sql: name
        type: string
  - name: order_audit
    sql_table: "{SCHEMA}.orders"
    public: false
    dimensions:
      - name: scope
        sql: scope
        type: string
      - name: order_key
        sql: order_key
        type: string
        primary_key: true
""")
put_fact("cust-a", "A", "customer", {"id": "c1", "name": "Alice"})
put_fact("cust-b", "B", "customer", {"id": "c1", "name": "Bob"})
put_fact("oc1", "A", "order", {"amount": 7, "customer": "c1"})
put_fact("oc2", "B", "order", {"amount": 9, "customer": "c1"})
rc, out, err = publish(builder, joined, "example/shop-analytics", "customer-org-never-seen")
pub_j = json.loads(out) if rc == 0 else {}
apply_modelset_models("release-joined", pub_j.get("artefact", ""), ["orders", "customers"])
st = wait_status("release-joined", lambda s: s.get("phase") in ("Ready", "Failed"))
check(st and st.get("phase") == "Ready", "a two-cube model with a join, meta and an internal (public: false) cube is admitted and Ready", f"release-joined: {st} {err.strip()}")
code, body = cube(reader["ANALYTICS_TOKEN_FILE"], "A", pub_j.get("digest"), {"measures": ["orders.total"], "dimensions": ["customers.name"]})
names = {r.get("customers.name"): r.get("orders.total") for r in body.get("data", [])} if code == 200 else {}
if not check(names.get("Alice") == "7" and "Bob" not in names, f"a query across the join returns only the scope's rows ({names})", f"join query: HTTP {code} data={body.get('data')} error={body.get('error')}"):
    sc = (st or {}).get("servingSchema", "")
    print(psql(admin, f"SELECT 'orders', count(*), string_agg(order_key||'/'||scope||'/'||coalesce(customer_id,'-'), ',') FROM {sc}.orders UNION ALL SELECT 'customers', count(*), string_agg(customer_key||'/'||scope||'/'||customer_id||'/'||name, ',') FROM {sc}.customers", password=False))
bad = Path(tempfile.mkdtemp())
shutil.copytree(joined, bad, dirs_exist_ok=True)
(bad / "cube/orders.yml").write_text((bad / "cube/orders.yml").read_text().replace(
    "{CUBE}.scope = {customers}.scope AND ({CUBE}.customer_id = {customers}.customer_id)", "{CUBE}.customer_id = {customers}.customer_id"))
rc, out, err = publish(builder, bad, "example/shop-analytics", "customer-org-never-seen")
check(rc != 0 and "{CUBE}.scope = {customers}.scope AND (" in err, "a join that doesn't equate scopes is refused, naming the required form", f"unscoped join: rc={rc} {err.strip()[-200:]}")

print("DONE", flush=True)
