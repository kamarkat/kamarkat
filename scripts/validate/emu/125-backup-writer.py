#!/usr/bin/env python3
"""The workload 125-backup.py backs up while it runs.

Each tick writes one S3 object, then one row naming it in database main, then the
same row in database second. A recovery point is coherent only if every row has
its object, so a capture that skews the stores shows up as a dangling row.
"""
import hashlib
import json
import os
import subprocess
import sys
import time

beat, psql = sys.argv[1], sys.argv[2]
with open(beat + ".env", "w") as f:
    f.writelines(f"{k}={v}\n" for k, v in os.environ.items() if k.startswith(("OTEL_", "OBSERVABILITY_")))
s3, ca = os.environ["S3"], os.environ["CA"]
creds = dict(l.split(" = ") for l in open(os.environ["CREDS"]).read().splitlines() if " = " in l)
user = f"{creds['aws_access_key_id']}:{creds['aws_secret_access_key']}"


def put(key, body):
    subprocess.run(["curl", "-sSf", "--cacert", ca, "--aws-sigv4", "aws:amz:us-east-1:s3", "-u", user,
                    "-X", "PUT", "--data-binary", "@-", f"{s3}/files/{key}"], input=body, check=True, capture_output=True)


def sql(url, q):
    r = subprocess.run([psql, "-XAtq", "-v", "ON_ERROR_STOP=1", url, "-c", q], capture_output=True, text=True)
    if r.returncode:
        raise SystemExit(r.stderr)
    return r.stdout.strip()


urls = [os.environ["PGMAIN"], os.environ["PGSECOND"]]
for u in urls:
    sql(u, "CREATE TABLE IF NOT EXISTS files (n bigint PRIMARY KEY, sha text NOT NULL)")
n = int(sql(urls[1], "SELECT coalesce(max(n), 0) FROM files"))
for u in urls:
    sql(u, f"DELETE FROM files WHERE n > {n}")
while True:
    n += 1
    body = f"object {n} ".encode() * 2000
    sha = hashlib.sha256(body).hexdigest()
    put(f"obj/{n}.txt", body)
    put("latest.txt", body)
    for u in urls:
        sql(u, f"INSERT INTO files VALUES ({n}, '{sha}')")
    with open(beat + ".tmp", "w") as f:
        json.dump({"pid": os.getpid(), "n": n, "t": time.time()}, f)
    os.replace(beat + ".tmp", beat)
