#!/usr/bin/env python3
"""ADR-119, driven by 119-gitea.sh.

Emits OK/BAD lines; DONE when it reaches the end.
"""
import json
import os
import stat
import subprocess
import sys
from pathlib import Path

WORK, KAKT = Path(sys.argv[1]), sys.argv[2]
STATE = Path(os.environ["KAKT_EMU_STATE_DIR"]) / "data/forge"
SSH = Path.home() / ".ssh/authorized_keys"
ssh_before = SSH.read_bytes() if SSH.exists() else None


def check(cond, good, wrong):
    print(f"OK\t{good}" if cond else f"BAD\t{wrong}", flush=True)


def run(*args, env=None):
    return subprocess.run([str(a) for a in args], capture_output=True, text=True, timeout=300, env={**os.environ, **(env or {})})


def must(r, what):
    if r.returncode:
        raise SystemExit(f"BAD\t{what}: {(r.stderr or r.stdout).strip()[:1500]}")
    return r.stdout.strip()


def git(*args, cwd=None):
    return run("git", *(["-C", cwd] if cwd else []), "-c", "user.name=v", "-c", "user.email=v@example.invalid", *args)


seed = WORK / "seed"
must(git("init", "-qb", "trunk", seed), "init")
(seed / "README").write_text("seeded\n")
must(git("add", ".", cwd=seed), "add")
must(git("commit", "-qm", "seed", cwd=seed), "commit")
SEEDED = must(git("rev-parse", "HEAD", cwd=seed), "rev-parse")
CFG = WORK / "emu.yaml"


def config(extra_repo="", substrate="", token_ref="WRITER"):
    CFG.write_text(f"""name: forge
namespace: tenant-gitea
tenantId: local_tenant
appId: giteaapp
{substrate}
capabilities: {{observability: false, platformMcp: false, openfga: true, gitea: true}}
gitea:
  users: [{{name: writer}}, {{name: outsider}}]
  orgs: [{{name: acme, owners: [writer]}}]
  repositories:
    - {{owner: acme, repo: shop, defaultBranch: main, sourceRepo: {seed}, ref: trunk}}
{extra_repo}
  tokens:
    - {{name: writer, user: writer, scopes: ["write:repository"], secretName: forge, secretKey: token}}
    - {{name: reader, user: writer, scopes: ["read:repository"]}}
    - {{name: outsider, user: outsider, scopes: ["write:repository"]}}
apps:
  - name: app
    artifact:
      release: "example.invalid/app@sha256:{'0' * 64}"
      source: {{command: ["sh", "-c", "env > {WORK}/app.env; exec sleep 86400"]}}
    env: {{TOKEN_FILE: "${{binding.KAKT_GITEA_TOKEN_{token_ref}_FILE}}", GITEA: "${{binding.KAKT_GITEA_URL}}"}}
mode: source
""")


def kakt(*args, env=None):
    return run(KAKT, "emu", *args, env=env)


def up():
    must(kakt("up", "--name", "forge", "--config", CFG), "starting forge")
    env = {}
    for l in must(kakt("env", "--name", "forge"), "env").splitlines():
        if l.startswith("export ") and "=" in l:
            k, v = l[7:].split("=", 1)
            env[k] = v.strip("'\"")
    return env


def token(name):
    return Path(E[f"KAKT_GITEA_TOKEN_{name.upper()}_FILE"]).read_text().strip()


def http(user, path, *args):
    """Status and body of an API call as a declared token, or as the administrator."""
    auth = ["-u", Path(E["KAKT_GITEA_ADMIN_FILE"]).read_text().strip()] if user == "admin" else ["-H", f"Authorization: token {token(user)}"] if user else []
    r = must(run("curl", "-sS", "-w", "\n%{http_code}", "--cacert", E["KAKT_CA_BUNDLE"], *auth, "-H", "Content-Type: application/json", *args, E["KAKT_GITEA_URL"] + "/api/v1" + path), path)
    body, code = r.rsplit("\n", 1) if "\n" in r else ("", r)
    return int(code), body


def push(user, ref, repo="acme/shop"):
    url = E["KAKT_GITEA_URL"].replace("https://", f"https://x:{token(user)}@") + f"/{repo}.git"
    return git("-c", f"http.sslCAInfo={E['KAKT_CA_BUNDLE']}", "push", "-q", url, ref, cwd=seed)


def branches(repo="shop"):
    return {b["name"]: b["commit"]["id"] for b in json.loads(http("writer", f"/repos/acme/{repo}/branches")[1])}


def processes():
    return must(run("sh", "-c", f"ps -axo command | grep -F '{STATE}' | grep -v grep || true"), "ps")


# --- refusals, before anything starts
config(substrate="substrate: k3s\nephemeralJobs: false\ngatewayPort: 18443\npreviewHostPort: 18444")
r = kakt("up", "--name", "forge", "--config", CFG)
check(r.returncode != 0 and "capabilities.gitea is not available on substrate k3s" in r.stderr, "k3s is refused by name", f"k3s: rc={r.returncode} {r.stderr[-300:]}")
config(token_ref="ABSENT")
r = kakt("up", "--name", "forge", "--config", CFG)
check(r.returncode != 0 and "KAKT_GITEA_TOKEN_ABSENT_FILE" in r.stderr, "a token that is not declared is refused", f"absent token: rc={r.returncode} {r.stderr[-300:]}")
config()
r = kakt("up", "--name", "forge", "--config", CFG, env={"KAKT_EMU_GITEA_CACHE": str(WORK / "empty")})
check(r.returncode != 0 and "kakt emu fetch gitea" in r.stderr, "an empty cache is refused with the command that fills it", f"no cache: rc={r.returncode} {r.stderr[-300:]}")

# --- declared state
E = up()
check(branches() == {"main": SEEDED}, "the declared repository holds the seeded commit on its default branch", f"branches: {branches()}")
app = dict(l.split("=", 1) for l in (WORK / "app.env").read_text().splitlines() if "=" in l)
check(app["TOKEN_FILE"] == E["KAKT_GITEA_TOKEN_WRITER_FILE"] and app["GITEA"] == E["KAKT_GITEA_URL"], "apps receive the address and their token's file", "the app's bindings differ")
kc = ["kubectl", "--kubeconfig", E["KAKT_KUBECONFIG"], "-n", "tenant-gitea"]
r = must(run(*kc, "get", "secret", "forge", "-o", "go-template={{.data.token | base64decode}}"), "secret")
check(r == token("writer"), "the token is in the declared Secret", "the Secret holds another token")

# --- who may do what
must(git("checkout", "-qb", "feature", cwd=seed), "checkout")
(seed / "video.bin").write_bytes(os.urandom(20 << 20))
must(git("add", ".", cwd=seed), "add")
must(git("commit", "-qm", "large", cwd=seed), "commit")
r = push("writer", "feature")
check(r.returncode == 0 and "feature" in branches(), "a 20 MB push is accepted", f"large push: {r.stderr[:300]}")
check(push("reader", "HEAD:refs/heads/no").returncode != 0, "a read-only token cannot push", "a read-only token pushed")
check(push("outsider", "HEAD:refs/heads/no").returncode != 0 and http("outsider", "/repos/acme/shop")[0] == 404, "an account outside the organisation cannot see the repository", "an outsider reached the repository")
check(http("", "/repos/acme/shop")[0] in (401, 403, 404), "nobody reads it without signing in", f"anonymous: {http('', '/repos/acme/shop')[0]}")
check(http("writer", "/repos/acme/shop/branch_protections", "-X", "POST", "-d", '{"rule_name":"main","enable_push":false}')[0] == 201 and push("writer", "HEAD:refs/heads/main").returncode != 0, "a protected branch refuses a direct push", "a protected branch took a push")

# --- secrets
modes = {p: stat.S_IMODE(p.stat().st_mode) for p in (STATE / "gitea/secrets").rglob("*") if p.is_file()}
check(modes and all(m == 0o600 for m in modes.values()), f"all {len(modes)} secret files are 0600", f"modes: {modes}")
password = Path(E["KAKT_GITEA_ADMIN_FILE"]).read_text().strip().split(":")[1]
logs = "".join(p.read_text(errors="replace") for p in [STATE / "logs/gitea.log", *Path(os.environ["KAKT_EMU_STATE_DIR"]).glob("logs/*.log")] if p.exists())
check(password not in logs + processes() and token("writer") not in logs + processes(), "neither password nor token is in a log or a command line", "a secret leaked")
tokens = json.loads(http("admin", "/users/kakt-admin/tokens")[1])
check(tokens == [], "no setup token is left on the administrator", f"left: {[t['name'] for t in tokens]}")

# --- state across snapshot, apply and restart
must(kakt("snapshot", "save", "before", "--name", "forge"), "snapshot save")
must(push("writer", "HEAD:refs/heads/later"), "push later")
must(kakt("snapshot", "restore", "before", "--name", "forge"), "snapshot restore")
check("later" not in branches() and "feature" in branches(), "a local snapshot restores branches as they were", f"after restore: {list(branches())}")
held = token("writer")
config(extra_repo="    - {owner: acme, repo: second, defaultBranch: main}")
must(kakt("apply", "--name", "forge", "--config", CFG), "apply")
check(http("writer", "/repos/acme/second")[0] == 200 and token("writer") == held, "a repository added live appears, and tokens stay valid", "apply lost something")
url = E["KAKT_GITEA_URL"]
must(kakt("down", "--name", "forge"), "down")
check(processes() == "", "no process is left after down", f"left running: {processes()[:300]}")
E = up()
check(E["KAKT_GITEA_URL"] == url and token("writer") == held and http("writer", "/repos/acme/shop")[0] == 200, "a restart keeps the address, the data and the tokens", "a restart changed the address or tokens")
check((SSH.read_bytes() if SSH.exists() else None) == ssh_before, "the person's ~/.ssh is untouched", "~/.ssh/authorized_keys changed")
print("DONE")
