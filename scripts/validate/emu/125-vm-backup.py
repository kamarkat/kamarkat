#!/usr/bin/env python3
"""ADR-125: `kakt vm backup` against an emulator laid out as in the Local VM.

The emulator runs as the guest's kakt-emu.service runs it, on <guest>/emu-data. A
stand-in `limactl` runs the guest commands here instead of over SSH; everything else is
the shipped path. k3s and the boot itself need a real VM: here its files are stand-ins.
Emits OK/BAD lines; DONE when it reaches the end.
"""
import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path

WORK, KAKT, WRITER = Path(sys.argv[1]), sys.argv[2], sys.argv[3]
GUEST, REPO, PW = WORK / "guest", WORK / "repo", WORK / "pw"
STATE = GUEST / "emu-data"
IMG = "example.invalid/writer@sha256:" + "0" * 64
PW.write_text("the-secret")
(WORK / "wrong").write_text("not-the-secret")
GUEST.mkdir()


def check(cond, good, wrong):
    print(f"OK\t{good}" if cond else f"BAD\t{wrong}", flush=True)
    return cond


def run(*a, env=None, timeout=300):
    return subprocess.run([str(x) for x in a], capture_output=True, text=True, timeout=timeout, env={**os.environ, **(env or {})})


def must(r, what):
    if r.returncode:
        raise SystemExit(f"BAD\t{what}: {(r.stderr or r.stdout).strip()[:1200]}")
    return r.stdout


TOOLS = json.loads(must(run(KAKT, "emu", "fetch", "backup"), "fetch backup"))
PSQL = TOOLS["pgClient"] + "/psql"

# limactl: `list` says running; `shell ... -- sudo <guest kakt> vm <cmd>` runs here; `stop` fails.
lima = WORK / "limactl"
lima.write_text(f"""#!/bin/bash
while [[ "$1" == --log-format ]]; do shift 2; done
case "$1" in
  list) echo '{{"name":"kakt-standin","status":"Running"}}' ;;
  shell) while [[ "$1" != -- ]]; do shift; done; shift 2
         [[ "$1" == systemctl ]] && exit 0
         shift; exec "{KAKT}" "$@" --data-dir "{GUEST}" ;;
  *) echo "stand-in cannot $1" >&2; exit 1 ;;
esac
""")
lima.chmod(0o755)
VM = {"KAKT_LIMACTL_PATH": str(lima)}


def vm_backup(*a, pw=PW):
    return run(KAKT, "vm", "backup", a[0], "--name", "standin", "--lima-home", WORK / "lh", "--repo", REPO, "--password-file", pw, *a[1:], env=VM)


def guest(flag):
    return run(KAKT, "vm", "guest-restore", flag, "--data-dir", GUEST, "--node-password", WORK / "node-password")


def snapshots():
    r = run(TOOLS["restic"], "-r", REPO, "--password-file", PW, "snapshots", "--json")
    return json.loads(must(r, "snapshots"))


CFG = WORK / "emu.yaml"
CFG.write_text(f"""name: standin
namespace: tenant-backup
tenantId: local_tenant
appId: backupapp
mode: source
capabilities: {{observability: false, platformMcp: false, s3: true, openfga: true, ociRegistry: true, github: true}}
s3: {{buckets: [files]}}
databases: [{{key: main}}, {{key: second}}]
imageMap:
  "{IMG}": {{command: ["sh", "-c", "exit 1"]}}
apps:
  - name: writer
    artifact:
      release: {IMG}
      source: {{command: ["{sys.executable}", "{WRITER}", "{WORK}/beat", "{PSQL}"]}}
    env:
      S3: "${{binding.KAKT_S3_ENDPOINT}}"
      CA: "${{binding.KAKT_CA_BUNDLE}}"
      CREDS: "${{binding.KAKT_S3_CREDENTIALS_FILE}}"
      PGMAIN: "${{binding.KAKT_POSTGRES_MAIN_URL}}"
      PGSECOND: "${{binding.KAKT_POSTGRES_SECOND_URL}}"
""")
serve = None


def beat():
    p = WORK / "beat"
    return json.loads(p.read_text()) if p.exists() else {"n": 0, "pid": 0}


def start():
    global serve
    (WORK / "beat").unlink(missing_ok=True)
    log = open(WORK / "serve.log", "w")
    serve = subprocess.Popen([KAKT, "emu", "serve", "--name", "standin", "--config", CFG, "--state-dir", STATE], stdout=log, stderr=log, start_new_session=True)
    end = time.time() + 120
    while beat()["n"] < 3:
        if serve.poll() is not None or time.time() > end:
            raise SystemExit("BAD\tthe emulator did not start: " + (WORK / "serve.log").read_text()[-1500:])
        time.sleep(0.3)


def stop():
    serve.send_signal(signal.SIGTERM)
    serve.wait(60)


def env_of():
    out = {}
    for l in must(run(KAKT, "emu", "env", "--name", "standin"), "env").splitlines():
        if l.startswith("export ") and "=" in l:
            k, v = l[7:].split("=", 1)
            out[k] = v.strip("'\"")
    return out


def sql(q):
    return must(run(PSQL, "-XAtq", "-v", "ON_ERROR_STOP=1", env_of()["KAKT_POSTGRES_MAIN_URL"], "-c", q), q).strip()


def dangling():
    e = env_of()
    c = dict(l.split(" = ") for l in Path(e["KAKT_S3_CREDENTIALS_FILE"]).read_text().splitlines() if " = " in l)
    rows = [l.split("|") for l in sql("SELECT n, sha FROM files ORDER BY n").splitlines()]
    bad = []
    import hashlib
    for n, sha in rows:
        r = subprocess.run(["curl", "-sSf", "--cacert", e["KAKT_CA_BUNDLE"], "--aws-sigv4", "aws:amz:us-east-1:s3", "-u", f"{c['aws_access_key_id']}:{c['aws_secret_access_key']}", f"{e['KAKT_S3_ENDPOINT']}/files/obj/{n}.txt"], capture_output=True)
        if r.returncode or hashlib.sha256(r.stdout).hexdigest() != sha:
            bad.append(n)
    return len(rows), bad


try:
    start()
    sql("CREATE TABLE marker AS SELECT 'before backup' AS v")
    before = beat()
    t0 = time.time()
    r = vm_backup("export", "--tag", "validation")
    must(r, "vm backup export")
    check(json.loads(r.stdout)["snapshotId"] == snapshots()[0]["id"], f"`kakt vm backup export` streamed one snapshot in {time.time() - t0:.1f}s", r.stdout)
    n = beat()["n"]
    time.sleep(3)
    check(beat()["pid"] == before["pid"] and beat()["n"] > n, "the application kept its process and carried on writing", f"{before} {beat()}")
    members = must(run(TOOLS["restic"], "-r", REPO, "--password-file", PW, "dump", "latest", "--archive", "tar", "/", "--target", WORK / "outer.tar"), "dump") or ""
    inner = subprocess.run(f"tar -xOf '{WORK}/outer.tar' | tar -tf -", shell=True, capture_output=True, text=True).stdout.splitlines()
    leaks = [m for m in inner if m.startswith(("s3/secrets", "pki", "postgres", "logs", "github/tokens", "s3/data/.vgwlocks"))]
    check("backup-capture/pg/globals.sql" in inner and "s3/data/files/latest.txt" in inner and not leaks, "the archive holds the databases and objects, and no secrets or scratch", f"{len(inner)} members, leaked {leaks[:4]}")

    r = vm_backup("export", pw=WORK / "wrong")
    check(r.returncode != 0 and "BackupWrongPassword" in r.stderr, "a wrong recovery secret is refused by name", r.stderr[:300])
    broken = lima.read_text()
    lima.write_text(broken.replace(f'exec "{KAKT}" "$@" --data-dir "{GUEST}"', f'"{KAKT}" "$@" --data-dir "{GUEST}" | head -c 300000; exit 255'))
    r = vm_backup("export")
    check(r.returncode != 0 and len(snapshots()) == 1, "a connection lost part-way leaves no snapshot", f"rc={r.returncode} snapshots={len(snapshots())}")
    lima.write_text(broken)
    n = beat()["n"]
    time.sleep(3)
    check(beat()["pid"] == before["pid"] and beat()["n"] > n, "the application survives failed backups", f"{before} {beat()}")

    # Change the data after the backup, then restore while the emulator keeps running.
    sql("UPDATE marker SET v = 'after backup'")
    r = vm_backup("restore", pw=WORK / "wrong")
    check(r.returncode != 0 and not (GUEST / "restore").exists(), "a restore with a wrong secret stages nothing", r.stderr[:300])
    r = vm_backup("restore")
    check(r.returncode != 0 and "takes effect when the VM next starts" in r.stderr, "a restore whose VM cannot restart says it is staged", r.stderr[:500])
    check(sql("SELECT v FROM marker") == "after backup" and beat()["pid"] == before["pid"], "staging leaves the running data untouched", "the live data changed")
    stop()

    # The boot step, interrupted between its two renames, with stand-in k3s files.
    staged, server = GUEST / "restore/k3s", GUEST / "k3s/server"
    for d, mark in ((staged, "restored"), (server, "replaced")):
        (d / "db").mkdir(parents=True)
        (d / "db/state.db").write_text(mark)
    (staged / "node-password").write_text("restored-node")
    (GUEST / "k3s/agent").mkdir()
    (GUEST / "k3s/agent/client.crt").write_text("old")
    (server / "tls").mkdir()
    (GUEST / "restore/previous").mkdir()
    STATE.rename(GUEST / "restore/previous/emu-data")
    must(guest("--apply"), "apply after an interruption")
    must(guest("--apply"), "a second boot")
    check((server / "db/state.db").read_text() == "restored" and not (server / "tls").exists() and not (GUEST / "k3s/agent/client.crt").exists() and (WORK / "node-password").read_text() == "restored-node",
          "the interrupted swap completes, k3s files included, and a second boot changes nothing", "the k3s swap is wrong")
    check((GUEST / "restore/previous/emu-data").exists() and (GUEST / "restore/previous/k3s-server/db/state.db").read_text() == "replaced", "the replaced data is kept until the VM is ready", "the replaced data is gone")
    start()
    rows, bad = dangling()
    check(sql("SELECT v FROM marker") == "before backup", "the restored database is the one that was backed up", sql("SELECT v FROM marker"))
    check(rows >= before["n"] and not bad, f"all {rows} restored rows have their exact S3 object", f"{rows} rows, dangling {bad[:8]}")
    must(guest("--finish"), "finish")
    check(not (GUEST / "restore").exists(), "finishing deletes the replaced data", "restore/ is left")
finally:
    if serve and serve.poll() is None:
        stop()
print("DONE")
