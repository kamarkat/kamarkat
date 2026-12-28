#!/usr/bin/env python3
"""ADR-119 amendment 2026-12-25 §3a, driven by 119-secret-encryption.sh.

Emits OK/BAD lines; DONE when it reaches the end.
"""
import os
import secrets
import stat
import subprocess
import sys
from pathlib import Path

WORK, KAKT = Path(sys.argv[1]), sys.argv[2]
STATE = Path(os.environ["KAKT_EMU_STATE_DIR"]) / "data/vault"
CFG = WORK / "emu.yaml"
MARKER = "kaktplain" + secrets.token_hex(12)


def check(cond, good, wrong):
    print(f"OK\t{good}" if cond else f"BAD\t{wrong}", flush=True)


def run(*args, env=None):
    return subprocess.run([str(a) for a in args], capture_output=True, text=True, timeout=300, env={**os.environ, **(env or {})})


def must(r, what):
    if r.returncode:
        raise SystemExit(f"BAD\t{what}: {(r.stderr or r.stdout).strip()[:1500]}")
    return r.stdout.strip()


def kakt(*args):
    return run(KAKT, "emu", *args)


def up():
    must(kakt("up", "--name", "vault", "--config", CFG), "starting vault")
    env = {}
    for l in must(kakt("env", "--name", "vault"), "env").splitlines():
        if l.startswith("export ") and "=" in l:
            k, v = l[7:].split("=", 1)
            env[k] = v.strip("'\"")
    return env


def etcd_holds(text):
    """Whether any file of the instance's etcd data holds text in the clear."""
    needle = text.encode()
    for f in (STATE / "etcd").rglob("*"):
        if f.is_file() and needle in f.read_bytes():
            return True
    return False


CFG.write_text("""name: vault
namespace: tenant-vault
tenantId: local_tenant
appId: vaultapp
capabilities: {observability: false, platformMcp: false, openfga: false}
mode: source
""")

E = up()
kc = ["kubectl", "--kubeconfig", E["KAKT_KUBECONFIG"], "-n", "tenant-vault"]
must(run(*kc, "create", "secret", "generic", "marker", f"--from-literal=value={MARKER}"), "creating the Secret")
got = must(run(*kc, "get", "secret", "marker", "-o", "go-template={{.data.value | base64decode}}"), "reading the Secret")
check(got == MARKER, "the Secret reads back through the API", f"the Secret read back {got!r}")

key = STATE / "apiserver-encryption.yaml"
check(key.is_file() and stat.S_IMODE(key.stat().st_mode) == 0o600, "the instance's key is in a 0600 file beside etcd", f"key file: exists={key.is_file()}")
check("secretbox" in key.read_text() if key.is_file() else False, "Secrets are encrypted with secretbox", "the configuration names no secretbox provider")

must(kakt("down", "--name", "vault"), "down")
check(not etcd_holds(MARKER), "etcd's files hold no Secret value in the clear", "the Secret's value is in etcd's files in the clear")

E = up()
kc = ["kubectl", "--kubeconfig", E["KAKT_KUBECONFIG"], "-n", "tenant-vault"]
got = must(run(*kc, "get", "secret", "marker", "-o", "go-template={{.data.value | base64decode}}"), "reading the Secret after a restart")
check(got == MARKER, "the Secret still reads after a restart: the key is durable", f"after restart the Secret read {got!r}")
must(kakt("down", "--name", "vault"), "down")
print("DONE", flush=True)
