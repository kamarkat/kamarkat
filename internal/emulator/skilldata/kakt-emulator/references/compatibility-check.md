# Repository Compatibility Check (`kakt emu check-project`)

Use this procedure when asked: *"Will this repo / service / workflow work with `kakt emu`?"*

## Step 1 — Run the static scanner

Run `kakt emu check-project <dir>` against the target repository root:

```bash
kakt emu check-project /path/to/repo
```

It prints a JSON array of `CompatibilityFinding` objects (`{feature, status, note, file}`), skipping `.git`, `node_modules`, `dist`, `bin`, `vendor`, and `reference-projects`.

## Step 2 — Audit beyond static markers

Inspect the repository directly for runtime assumptions that the static scanner cannot prove alone:

1. **Image references vs `imageMap`:** Every `EphemeralJob` must use an `@sha256:` pinned image and have a matching entry in `kamarkat-emu.yaml` `imageMap` so the Process Workload Runner can execute it on the host.
2. **Writable host paths:** Any sandbox command assuming container root paths (e.g. writing directly to `/workspace`, `/app`, or fixed container paths) must honor configurable workspace/temp directory env vars on the host OS.
3. **Network egress, pod-local sidecars & non-HTTP traffic:**
   - `CiliumNetworkPolicy` and `allowedEgressHosts` are enforced only through `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`. Raw TCP/UDP sockets to blocked targets are neither proxied nor intercepted like kernel eBPF.
   - `PodRunner` exports proxy env vars without `NO_PROXY`, so env-aware HTTP/WebSocket clients inside a pod (`httpx`, `websockets`, `fetch`/proxy agents) route pod-local `127.0.0.1` calls through `PodProxy`. Pod-internal callers should disable proxy env inheritance (`trust_env=False` / `proxy=None`) for pod-local loopback calls.
   - Because Process Workload Runner pods share the host loopback namespace, fixed container ports (such as computer `:4100` or app dev servers) collide (`EADDRINUSE`) across concurrent sessions unless the runtime honors per-pod env overrides (`COMPUTER_APP_PORT`, `APP_SERVER_PORT`, or `imageMap.<ref>.localPortEnvs`). Each pod's own `PodProxy` automatically allowlists that pod's allocated local ports (while still blocking `internal: true` app ports, host databases, undeclared `*.svc.cluster.local` targets, and other pods' ports).
4. **Disabled or partial capabilities:**
   - `capabilities.credits: true` must be set if the repo calls Formance ledger endpoints or tests `force=true` overdraft protection.
   - `capabilities.billing: true` must be set for Lago customer routes; PDF Gotenberg rendering still returns `501`.
   - `capabilities.postgres: true` supervises a pinned native PostgreSQL 18.7 binary without Docker (`kakt emu fetch postgres`); supplying `postgresUrl` overrides it and validates reachability hard on startup.
   - `capabilities.openfga: true` launches an in-process OpenFGA 1.14.x server (`KAKT_OPENFGA_API_URL`, `KAKT_OPENFGA_API_TOKEN`) and in-memory datastore; consumer apps still create their own store and authorization model on startup.
   - `capabilities.lakehouse: true` runs real `versitygw v1.11.0`, `Lakekeeper 0.15.1` (with its own Postgres-backed second OpenFGA), `Trino 484` + OPA bridge, `OLake v1.2.2` (built from pinned commit source, non-SNAPSHOT jar), and two PostgreSQL 18 logical replication databases (`wal_level=logical` on both) via pinned CNPG 1.30.1 `Publication`/`Subscription` CRDs. Pass `--config kamarkat-emu.yaml` (or place `kamarkat-emu.yaml` in the scanned directory) so `check-project` executes the **exact same prerequisite checks** as `kakt emu up` (Java 25 + Java 17, `wal_level=logical`, `CREATEDB`, `REPLICATION`, SHA-256 verified downloads).
   - `RuntimeClass: sandboxed` (gVisor) runs as host OS processes without kernel isolation.
5. **Dotenv / config precedence:** Confirm the app does not let a committed or local `.env` shadow `KAKT_EMU_URL`, `KUBECONFIG`, `KAKT_GATEWAY_URL`, `NODE_EXTRA_CA_CERTS`, or `SSL_CERT_FILE`.

## Step 3 — Verdict rules

Be conservative and evidence-based:

- Report **exact status per detected feature**: `supported` vs `partial` vs gaps found in Step 2 (with file paths).
- Never claim **"probably works"**, **"mostly works"**, or invent test coverage that was not run.
- Treat any `partial` finding whose missing behavior the repo depends on (e.g., Gotenberg PDF generation returning `501`, gVisor isolation enforcement in tests, raw non-HTTP L4 firewall tests) as a **gap / WILL NOT WORK as-is**, explaining the exact precondition or workaround.
- If the repo passes static checks AND you want behavioral proof, run `kakt emu run -c kamarkat-emu.yaml -- <test-cmd>` and verify `GET $KAKT_EMU_URL/__emu/census` reports `"clean": true`.
