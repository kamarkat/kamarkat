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
3. **Network egress & non-HTTP traffic:** `CiliumNetworkPolicy` and `allowedEgressHosts` are enforced only through HTTP/HTTPS `HTTP_PROXY`/`HTTPS_PROXY`. Raw TCP/UDP sockets to blocked targets are neither proxied nor intercepted like kernel eBPF.
4. **Disabled or partial capabilities:**
   - `capabilities.credits: true` must be set if the repo calls Formance ledger endpoints or tests `force=true` overdraft protection.
   - `capabilities.billing: true` must be set for Lago customer routes; PDF Gotenberg rendering still returns `501`.
   - `capabilities.openfga: true` launches an in-process OpenFGA 1.14.x server with preshared token (`OPENFGA_API_URL`, `OPENFGA_API_TOKEN`) and in-memory datastore; consumer apps still create their own store and ADR-074 / Lakekeeper authorization model on startup.
   - `RuntimeClass: sandboxed` (gVisor) runs as host OS processes without kernel isolation.
5. **Dotenv / config precedence:** Confirm the app does not let a committed or local `.env` shadow `KAKT_EMU_URL`, `KUBECONFIG`, `AGENT_GATEWAY_URL`, `NODE_EXTRA_CA_CERTS`, or `SSL_CERT_FILE`.

## Step 3 — Verdict rules

Be conservative and evidence-based:

- Report **exact status per detected feature**: `supported` vs `partial` vs gaps found in Step 2 (with file paths).
- Never claim **"probably works"**, **"mostly works"**, or invent test coverage that was not run.
- Treat any `partial` finding whose missing behavior the repo depends on (e.g., Gotenberg PDF generation returning `501`, gVisor isolation enforcement in tests, raw non-HTTP L4 firewall tests) as a **gap / WILL NOT WORK as-is**, explaining the exact precondition or workaround.
- If the repo passes static checks AND you want behavioral proof, run `kakt emu run -c kamarkat-emu.yaml -- <test-cmd>` and verify `GET $KAKT_EMU_URL/__emu/census` reports `"clean": true`.
