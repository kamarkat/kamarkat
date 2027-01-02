#!/usr/bin/env python3
"""ADR-125, driven by 125-backup.sh.

Emits OK/BAD lines; DONE when it reaches the end.
"""
import hashlib
import json
import os
import subprocess
import sys
import time
import urllib.parse
import urllib.request
from pathlib import Path

WORK, KAKT, WRITER = Path(sys.argv[1]), sys.argv[2], sys.argv[3]
STATE = Path(os.environ["KAKT_EMU_STATE_DIR"])
REPO, REMOTE, PW, RCLONE = WORK / "repo", WORK / "drive", WORK / "pw", WORK / "rclone.conf"
IMG = "example.invalid/writer@sha256:" + "0" * 64
PW.write_text("first-secret")
REMOTE.mkdir()
RCLONE.write_text(f"[drive]\ntype = alias\nremote = {REMOTE}\n")
RCLONE.chmod(0o600)
REMOTE_REPO = "rclone:drive:WaypointBackups"


def ok(m): print(f"OK\t{m}", flush=True)
def bad(m): print(f"BAD\t{m}", flush=True)


def check(cond, good, wrong):
    (ok if cond else bad)(good if cond else wrong)
    return cond


def run(*args, timeout=300):
    return subprocess.run([str(a) for a in args], capture_output=True, text=True, timeout=timeout)


def kakt(*args):
    return run(KAKT, "emu", *args)


def must(r, what):
    if r.returncode:
        raise SystemExit(f"BAD\t{what}: {r.stderr.strip()[:1500]}")
    return r.stdout


TOOLS = json.loads(must(kakt("fetch", "backup"), "fetch backup"))
PSQL = TOOLS["pgClient"] + "/psql"


def restic(repo, *args, pw=PW):
    env = {**os.environ, "PATH": f"{Path(TOOLS['rclone']).parent}:{os.environ['PATH']}", "RCLONE_CONFIG": str(RCLONE)}
    return subprocess.run([TOOLS["restic"], "-r", str(repo), "--password-file", str(pw), *args], capture_output=True, text=True, env=env)


def config(name):
    p = WORK / f"{name}.yaml"
    p.write_text(f"""name: {name}
namespace: tenant-backup
tenantId: local_tenant
appId: backupapp
mode: source
capabilities: {{observability: true, platformMcp: false, s3: true, openfga: true, ociRegistry: true, github: true, gitea: true}}
s3: {{buckets: [files]}}
databases: [{{key: main}}, {{key: second}}]
github:
  repositories: [{{owner: acme, repo: shop, installationId: 1, defaultBranch: main}}]
  tokens: [{{name: writer, installationId: 1, permissions: {{contents: write, pull_requests: write, checks: write, actions: read}}}}]
gitea:
  users: [{{name: builder}}]
  orgs: [{{name: acme, owners: [builder]}}]
  repositories: [{{owner: acme, repo: shop, defaultBranch: main}}]
  tokens: [{{name: builder, user: builder, scopes: ["write:repository"]}}]
imageMap:
  # Only a pod launched outside the app's own start runs this.
  "{IMG}": {{command: ["sh", "-c", "touch {WORK}/relaunched; exit 1"]}}
apps:
  - name: first
    artifact:
      release: {IMG}
      source: {{command: ["sleep", "86400"]}}
  - name: writer
    dependsOn: [first]
    telemetry: {{otlp: true, query: true}}
    artifact:
      release: {IMG}
      source: {{command: ["{sys.executable}", "{WRITER}", "{WORK}/{name}.beat", "{PSQL}"]}}
    env:
      S3: "${{binding.KAKT_S3_ENDPOINT}}"
      CA: "${{binding.KAKT_CA_BUNDLE}}"
      CREDS: "${{binding.KAKT_S3_CREDENTIALS_FILE}}"
      PGMAIN: "${{binding.KAKT_POSTGRES_MAIN_URL}}"
      PGSECOND: "${{binding.KAKT_POSTGRES_SECOND_URL}}"
""")
    return p


def up(name):
    must(kakt("up", "--name", name, "--config", config(name)), f"starting {name}")
    return json.loads((STATE / "instances" / f"{name}.json").read_text())


def beat(name):
    p = WORK / f"{name}.beat"
    return json.loads(p.read_text()) if p.exists() else {"n": 0, "pid": 0, "t": 0}


def wait_beat(name, n, timeout=60):
    end = time.time() + timeout
    while time.time() < end and beat(name)["n"] < n:
        time.sleep(0.2)
    return beat(name)


def sql(url, q):
    return must(run(PSQL, "-XAtq", "-v", "ON_ERROR_STOP=1", url, "-c", q), q).strip()


def env_of(name):
    out = must(kakt("env", "--name", name), "env")
    env = {}
    for l in out.splitlines():
        if l.startswith("export ") and "=" in l:
            k, v = l[7:].split("=", 1)
            env[k] = v.strip("'\"")
    return env


def s3get(env, path, query=""):
    creds = dict(l.split(" = ") for l in Path(env["KAKT_S3_CREDENTIALS_FILE"]).read_text().splitlines() if " = " in l)
    r = subprocess.run(["curl", "-sS", "-w", "\n%{http_code}", "--cacert", env["KAKT_CA_BUNDLE"], "--aws-sigv4", "aws:amz:us-east-1:s3",
                        "-u", f"{creds['aws_access_key_id']}:{creds['aws_secret_access_key']}", f"{env['KAKT_S3_ENDPOINT']}/files{path}{query}"], capture_output=True)
    body, code = r.stdout.rsplit(b"\n", 1)
    return int(code), body


def export(*extra, name="source", pw=PW, repo=REPO):
    return kakt("backup", "export", "--name", name, "--repo", repo, "--password-file", pw, *extra)


# --- refusals that must not look like success
r = export(name="absent")
check(r.returncode != 0 and "not running" in r.stderr and not REPO.exists(),
      "exporting an instance that does not run is refused", f"exporting an absent instance: rc={r.returncode} {r.stdout[:200]}")

up("source")
env = env_of("source")
PGADMIN = env["KAKT_POSTGRES_MAIN_URL"]
base = PGADMIN.split("@")[1].split("/")[0]
super_url = f"postgres://kakt@{base}/postgres?sslmode=disable"
main_db = PGADMIN.split("/")[-1].split("?")[0]

# State a naive capture loses: a role password, data in the postgres database, a sequence.
sql(super_url, "CREATE ROLE reporter LOGIN PASSWORD 'pw-reporter'; CREATE TABLE in_postgres AS SELECT 42 AS v; CREATE SEQUENCE s START 700; SELECT nextval('s')")
digest = "sha256:" + hashlib.sha256(b"release artefact").hexdigest()
oci = "http://" + env["KAKT_OCI_REGISTRY"]
req = urllib.request.Request(f"{oci}/v2/packs/demo/blobs/uploads/?digest={digest}", data=b"release artefact", method="POST")
with urllib.request.urlopen(req) as resp:
    check(resp.status == 201, "an OCI artefact is published to the source", f"OCI publish: {resp.status}")

kc = ["kubectl", "--kubeconfig", env["KAKT_KUBECONFIG"], "-n", "tenant-backup"]
must(run(*kc, "create", "configmap", "kept", "--from-literal=v=42"), "create configmap")
# Bulk rows that compress poorly, so what a second backup adds can be measured.
sql(PGADMIN, "CREATE TABLE bulk AS SELECT i, (SELECT string_agg(md5(random()::text || i || j), '') FROM generate_series(1, 200) j) AS t FROM generate_series(1, 10000) i")

# A pushed branch and tag, and a pull request, which the Git server holds in memory.
def git(*args, cwd=None):
    return must(run("git", *(["-C", cwd] if cwd else []), "-c", "user.name=v", "-c", "user.email=v@example.invalid", *args), f"git {args[0]}").strip()


def git_url(env):
    return f"http://x-access-token:{Path(env['KAKT_GITHUB_TOKEN_WRITER_FILE']).read_text().strip()}@{env['KAKT_GITHUB_WEB_URL'].removeprefix('http://')}/acme/shop.git"


def github(env, path, body=None):
    req = urllib.request.Request(f"{env['KAKT_GITHUB_API_URL']}/repos/acme/shop{path}", data=json.dumps(body).encode() if body else None,
                                 headers={"Authorization": "Bearer " + Path(env["KAKT_GITHUB_TOKEN_WRITER_FILE"]).read_text().strip(), "Content-Type": "application/json"})
    return json.load(urllib.request.urlopen(req))


def push(name, message):
    (WORK / "shop" / name).write_bytes(os.urandom(100_000))
    git("add", ".", cwd=WORK / "shop")
    git("commit", "-qm", message, cwd=WORK / "shop")
    git("push", "-q", git_url(env), "HEAD:refs/heads/feature", cwd=WORK / "shop")


git("clone", "-q", git_url(env), WORK / "shop")
push("before.bin", "before the backup")
git("tag", "v1", cwd=WORK / "shop")
git("push", "-q", git_url(env), "v1", cwd=WORK / "shop")
github(env, "/pulls", {"title": "before the backup", "head": "feature", "base": "main"})
github(env, "/releases", {"tag_name": "v1", "name": "Release before the backup"})
CHECKED = git("rev-parse", "HEAD", cwd=WORK / "shop")
github(env, "/check-runs", {"name": "business", "head_sha": CHECKED, "status": "completed", "conclusion": "success"})

# The same in Gitea, whose database and repositories are separate files.
def gitea(env, method="GET", path="", body=None):
    tok = Path(env["KAKT_GITEA_TOKEN_BUILDER_FILE"]).read_text().strip()
    return json.loads(must(run("curl", "-sSf", "--cacert", env["KAKT_CA_BUNDLE"], "-X", method, "-H", f"Authorization: token {tok}", "-H", "Content-Type: application/json",
                               *(["-d", json.dumps(body)] if body else []), env["KAKT_GITEA_URL"] + "/api/v1/repos/acme/shop" + path), f"gitea {method} {path}"))


def gitea_git(env, *args, cwd=None):
    tok = Path(env["KAKT_GITEA_TOKEN_BUILDER_FILE"]).read_text().strip()
    remote = env["KAKT_GITEA_URL"].replace("https://", f"https://builder:{tok}@") + "/acme/shop.git"
    return git("-c", f"http.sslCAInfo={env['KAKT_CA_BUNDLE']}", *[remote if a == "REMOTE" else a for a in args], cwd=cwd)


gitea_git(env, "push", "-q", "REMOTE", "HEAD~1:refs/heads/main", "HEAD:refs/heads/feature", "v1", cwd=WORK / "shop")
gitea(env, "POST", "/pulls", {"title": "before the backup", "head": "feature", "base": "main"})

# A metric sample sent the moment before the export: it is still in the store's memory.
def app_env(name):
    return dict(l.split("=", 1) for l in (WORK / f"{name}.beat.env").read_text().splitlines() if "=" in l)


def metric(name):
    e = app_env(name)
    req = urllib.request.Request(e["OBSERVABILITY_QUERY_URL"] + "/api/v1/query?" + urllib.parse.urlencode({"query": "last_over_time(backup_probe[1h])"}), headers={"Authorization": "Bearer " + e["OBSERVABILITY_QUERY_TOKEN"]})
    # The store answers a few seconds after it starts, once its index is loaded.
    end = time.time() + 15
    while True:
        res = json.load(urllib.request.urlopen(req))["data"]["result"]
        if res or time.time() > end:
            return res[0]["value"][1] if res else None
        time.sleep(0.5)


now = str(time.time_ns())
sample = {"resourceMetrics": [{"scopeMetrics": [{"metrics": [{"name": "backup_probe", "gauge": {"dataPoints": [{"asDouble": 42, "timeUnixNano": now}]}}]}]}]}

# --- an agent session: its workspace is kept, its temporary folder never is
SESSION = "kagent/ateapi/actors/default/session-validation/rootfs"
for rel, text in (("data/workspace/notes.md", "kept"), ("scratch/skill-copy/SKILL.md", "temporary"),
                  ("data/workspace/videos/CACHEDIR.TAG", "Signature: 8a477f597d28d172789f06886806bc55\n"), ("data/workspace/videos/joining/v1.webm", "a video")):
    f = STATE / "data/source" / SESSION / rel
    f.parent.mkdir(parents=True, exist_ok=True)
    f.write_text(text)

# --- a live export
before = wait_beat("source", 15)
urllib.request.urlopen(urllib.request.Request(app_env("source")["OTEL_EXPORTER_OTLP_ENDPOINT"] + "/v1/metrics", data=json.dumps(sample).encode(), headers={"Content-Type": "application/json"}))
t0 = time.time()
r = export("--tag", "validation")
took = time.time() - t0
first = json.loads(must(r, "live export"))
check(first["databaseCount"] == 3, f"a live export captured all 3 databases in {took:.1f}s", f"databaseCount={first['databaseCount']}")
after = wait_beat("source", beat("source")["n"] + 5, 20)
check(after["pid"] == before["pid"] and time.time() - after["t"] < 5,
      "the application kept its process and carried on writing", f"writer before={before} after={after}")
listing = must(restic(REPO, "ls", "latest"), "restic ls").splitlines()
want = ["/backup-capture/pg/globals.sql", "/backup-capture/pg/pg-inventory.json", "/backup-capture/etcd/member", "/s3/data/files/latest.txt", "/state/openfga.json", "/state/gateway.json", "/oci/blobs", "/github/state.json", "/gitea/data/gitea.db", "/gitea/data/secret-key"]
check(all(w in listing for w in want), "the snapshot holds databases, objects, permissions, artefacts and repositories", f"missing: {[w for w in want if w not in listing]}")
r = export()
second = json.loads(must(r, "second export"))
snap = [s for s in json.loads(must(restic(REPO, "snapshots", "--json"), "snapshots")) if s["id"] == second["snapshotId"]][0]
added, total = snap["summary"]["data_added"], snap["summary"]["total_bytes_processed"]
check(added < total / 4, f"a second backup stored {added >> 20} MiB of the {total >> 20} MiB it read", f"second backup stored {added} of {total} bytes")
leaks = [l for l in listing if l.startswith(("/s3/secrets", "/pki", "/postgres", "/logs", "/github/tokens", "/github/work", "/github/shims", "/gitea/secrets", "/gitea/conf", "/s3/data/.vgwlocks"))]
check(f"/{SESSION}/data/workspace/notes.md" in listing and not [l for l in listing if l.startswith(f"/{SESSION}/scratch")],
      "a session's workspace is in the snapshot and its temporary folder is not", "a session's temporary folder was backed up, or its workspace was not")
check(not [l for l in listing if "/videos/joining" in l], "a folder marked CACHEDIR.TAG is left out of the snapshot", "a folder marked CACHEDIR.TAG was backed up")
check(not leaks, "no secrets, PGDATA or scratch in the snapshot", f"leaked: {leaks[:5]}")
check(not (STATE / "data/source/backup-capture").exists(), "the capture directory is removed afterwards", "backup-capture was left behind")

# --- failures leave the application running
(WORK / "wrong").write_text("not-the-secret")
r = export(pw=WORK / "wrong")
check(r.returncode != 0 and "BackupWrongPassword" in r.stderr, "a wrong recovery secret is refused by name", f"wrong password: rc={r.returncode} {r.stderr[:300]}")
(WORK / "badrclone").write_text("[other]\ntype = local\n")
r = export("--remote-repo", REMOTE_REPO, "--rclone-config", WORK / "badrclone")
check(r.returncode != 0 and "is committed, but the remote copy failed" in r.stderr, "a failed upload says the local snapshot is safe", f"bad remote: rc={r.returncode} {r.stderr[:300]}")
n = beat("source")["n"]
check(wait_beat("source", n + 3, 20)["pid"] == before["pid"], "the application survives failed backups", "the writer stopped after a failed backup")

# --- remote copy
r = kakt("backup", "snapshots", "--repo", REMOTE_REPO, "--password-file", PW, "--rclone-config", RCLONE)
check(r.returncode != 0 and "BackupRepositoryNotFound" in r.stderr and not list(REMOTE.iterdir()), "a remote without a backup is named as such and left untouched", f"empty remote: {r.stderr[:300]}")
r = export("--remote-repo", REMOTE_REPO, "--rclone-config", RCLONE)
cloud = json.loads(must(r, "export with remote copy"))
refs = git("ls-remote", git_url(env))
gitea_refs = gitea_git(env, "ls-remote", "REMOTE")
push("after.bin", "after the backup")
gitea_git(env, "push", "-q", "REMOTE", "HEAD:refs/heads/feature", cwd=WORK / "shop")
ids = [s["id"] for s in json.loads(must(kakt("backup", "snapshots", "--repo", REMOTE_REPO, "--password-file", PW, "--rclone-config", RCLONE), "remote snapshots"))]
check(cloud["remoteSnapshotId"] in ids, "the remote copy is reported with the id it has in the remote", f"{cloud['remoteSnapshotId']} not in {ids}")
must(kakt("backup", "check", "--repo", REMOTE_REPO, "--password-file", PW, "--rclone-config", RCLONE, "--read-data"), "remote check")
ok("the remote repository passes a full data check")

# --- rotation
(WORK / "pw2").write_text("second-secret")
r = kakt("backup", "rotate-key", "--repo", REPO, "--remote-repo", REMOTE_REPO, "--rclone-config", WORK / "badrclone", "--old-password-file", PW, "--new-password-file", WORK / "pw2")
check(r.returncode != 0 and restic(REPO, "snapshots").returncode == 0 and restic(REMOTE_REPO, "snapshots").returncode == 0,
      "a rotation that cannot reach the remote leaves the old secret working on both", "a failed rotation locked out the old secret")
must(kakt("backup", "rotate-key", "--repo", REPO, "--remote-repo", REMOTE_REPO, "--rclone-config", RCLONE, "--old-password-file", PW, "--new-password-file", WORK / "pw2"), "rotate")
check(all(restic(x, "snapshots", pw=WORK / "pw2").returncode == 0 and restic(x, "snapshots").returncode != 0 for x in (REPO, REMOTE_REPO)),
      "after rotation only the new secret opens both repositories", "rotation left the wrong keys")
PW = WORK / "pw2"

# --- restore, from the remote only, into another state directory: a fresh machine
r = kakt("backup", "restore", "--name", "source", "--remote-repo", REMOTE_REPO, "--rclone-config", RCLONE, "--password-file", PW)
check(r.returncode != 0 and "running" in r.stderr, "restoring over a running instance is refused", f"restore over running: rc={r.returncode}")
r = kakt("backup", "restore", "--name", "restored", "--remote-repo", REMOTE_REPO, "--rclone-config", RCLONE, "--password-file", WORK / "wrong")
check(r.returncode != 0 and not (STATE / "data/restored").exists(), "a restore with a wrong secret creates nothing", "a refused restore left state")
t0 = time.time()
must(kakt("backup", "restore", "--name", "restored", "--snapshot", cloud["remoteSnapshotId"], "--remote-repo", REMOTE_REPO, "--rclone-config", RCLONE, "--password-file", PW), "restore")
ok(f"a restore from the remote alone completed in {time.time() - t0:.1f}s")
check(not list((STATE / "data").glob("restored.*")), "no staging directories are left", "staging was left behind")

# The restored writer appends as it starts; every row it adds has its object too.
must(kakt("down", "--name", "source"), "down source")
up("restored")
env2 = env_of("restored")
m, s = env2["KAKT_POSTGRES_MAIN_URL"], env2["KAKT_POSTGRES_SECOND_URL"]
su2 = "postgres://kakt@" + m.split("@")[1].split("/")[0] + "/postgres?sslmode=disable"
rows = [l.split("|") for l in sql(m, "SELECT n, sha FROM files ORDER BY n").splitlines()]
wrong = [n for n, sha in rows if (lambda c, b: c != 200 or hashlib.sha256(b).hexdigest() != sha)(*s3get(env2, f"/obj/{n}.txt"))]
check(len(rows) >= 15 and not wrong, f"all {len(rows)} restored rows have their exact S3 object", f"{len(rows)} rows, dangling: {wrong[:10]}")
code, versions = s3get(env2, "/", "?versions&prefix=latest.txt")
check(code == 200 and versions.count(b"<Version>") >= 15, f"object history survived ({versions.count(b'<Version>')} versions of one key)", f"versions: {code} {versions[:200]}")
check(sql(su2, "SELECT v FROM in_postgres") == "42" and sql(su2, "SELECT nextval('s')") == "701", "the postgres database and its sequence survived", "the postgres database was not restored")
check(sql(su2, "SELECT rolpassword IS NOT NULL FROM pg_authid WHERE rolname='reporter'") == "t", "role passwords survived", "the role password was lost")
with urllib.request.urlopen(f"http://{env2['KAKT_OCI_REGISTRY']}/v2/packs/demo/blobs/{digest}") as resp:
    check(resp.read() == b"release artefact", "the published OCI artefact survived", "the OCI artefact differs")
check(git("ls-remote", git_url(env2)) == refs and "refs/tags/v1" in refs, "every Git branch and tag is as it was at the backup", f"refs differ: {git('ls-remote', git_url(env2))[:400]}")
git("clone", "-q", "-b", "feature", git_url(env2), WORK / "shop2")
git("fsck", "--full", cwd=WORK / "shop2")
check((WORK / "shop2/before.bin").read_bytes() == (WORK / "shop/before.bin").read_bytes() and not (WORK / "shop2/after.bin").exists(),
      "a commit pushed before the backup survived, one pushed after did not", "the restored branch has the wrong content")
check([p["title"] for p in github(env2, "/pulls")] == ["before the backup"], "a pull request opened just before the backup survived", f"pull requests: {github(env2, '/pulls')}")
check([x["name"] for x in github(env2, "/releases")] == ["Release before the backup"], "a release made just before the backup survived", f"releases: {github(env2, '/releases')}")
runs = github(env2, f"/commits/{CHECKED}/check-runs")["check_runs"]
check([(c["name"], c["conclusion"]) for c in runs] == [("business", "success")], "a check result recorded just before the backup survived", f"check runs: {runs}")
check(gitea_git(env2, "ls-remote", "REMOTE") == gitea_refs and "refs/tags/v1" in gitea_refs, "Gitea's branches and tags are as they were at the backup", "Gitea's refs differ")
check([p["title"] for p in gitea(env2, path="/pulls")] == ["before the backup"], "Gitea's pull request survived", f"Gitea pull requests: {gitea(env2, path='/pulls')}")
gitea_git(env2, "push", "-q", "REMOTE", "HEAD:refs/heads/feature", cwd=WORK / "shop")
ok("the restored Gitea accepts pushes")
kc2 = ["kubectl", "--kubeconfig", env2["KAKT_KUBECONFIG"], "-n", "tenant-backup"]
check(run(*kc2, "get", "configmap", "kept", "-o", "jsonpath={.data.v}").stdout == "42", "Kubernetes objects survived", "the ConfigMap was lost")
check(metric("restored") == "42", "metrics history survived, including a sample sent just before the backup", f"metric: {metric('restored')}")
check(not (WORK / "relaunched").exists(), "app pods captured while running are not relaunched on their own", "a captured app pod was relaunched outside the app's start")
ks = [Path(e["KAKT_S3_CREDENTIALS_FILE"]).read_text() for e in (env, env2)]
check(ks[0] != ks[1], "S3 keys were regenerated", "S3 keys were carried over")
n = len(rows)
check(wait_beat("restored", n + 5)["n"] >= n + 5, "the application runs and writes on the restored state", f"restored writer: {beat('restored')}")

# --- a restore interrupted during publication is repaired by the next start
must(kakt("down", "--name", "restored"), "down restored")
live = STATE / "data/restored"
live.rename(STATE / "data/restored.prev.1")
(STATE / "data/restored.restore-staging.1").mkdir()
up("restored")
env3 = env_of("restored")
check(int(sql(env3["KAKT_POSTGRES_MAIN_URL"], "SELECT count(*) FROM files")) >= n and not list((STATE / "data").glob("restored.*")),
      "`up` after an interrupted restore brings the previous state back", "`up` after an interrupted restore lost the state")
check(metric("restored") == "42", "metrics history also survives a restart", f"metric after restart: {metric('restored')}")
print("DONE")
