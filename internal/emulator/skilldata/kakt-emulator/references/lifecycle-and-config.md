# Lifecycle and Configuration (`kakt emu`)

## CLI commands

| Command | Behavior |
|---|---|
| `kakt emu run [-c kamarkat-emu.yaml] [--mode release\|source] [--port NAME=PORT]... [--strict-census] -- <cmd...>` | Starts an ephemeral isolated emulator on `:0` control ports, launches declared `apps[]`, exports `KAKT_*` env, runs `<cmd>`, and destroys state on exit. |
| `kakt emu up [-c kamarkat-emu.yaml] [--mode release\|source] [-n name \| --worktree] [--port NAME=PORT]...` | Starts or reuses a warm background daemon matching config + mode canonical hash (auto-scoped per linked git worktree when `--name` is omitted). |
| `kakt emu ensure [-c kamarkat-emu.yaml] [--mode release\|source] [-n name \| --worktree] [--restore] -- <cmd...>` | Attaches to or starts an isolated background daemon, optionally restores snapshot state, and runs `<cmd>` with exported env. |
| `kakt emu env [-n name \| --worktree]` | Prints POSIX shell `export KEY=VALUE` statements (`eval "$(kakt emu env)"`). |
| `kakt emu status` | Reports all running emulator instances, PIDs, endpoints, mode, and resolved ports. |
| `kakt emu down [-n name \| --worktree] [--all]` | Stops one instance (or all instances) and removes its state directory. |
| `kakt emu find-port [preferred]` | Finds an open TCP port starting from `preferred`, logging `"info port X is already in use. trying Y instead"` when busy. |
| `kakt emu fetch <lakehouse \| postgres \| observability \| analytics> [--offline-dir dir]` | Downloads, SHA-256 verifies, and unpacks/builds pinned runtime artifacts (`postgres` 18.7.0 native binaries, the full ADR-118 `lakehouse` stack, `observability`: VictoriaMetrics and vmauth v1.152.0, or `analytics`: dbt 1.12.8, Cube 1.8.37, Cube Store, Node 22 and CPython 3.12) into the shared cache outside instance `stateDir`. |
| `kakt emu analytics publish --dir d --repository r --source-uri u --commit c` | Inside a declared analytics builder workload: packs, pushes and signs an analytics artefact (see `references/analytics.md`). |
| `kakt emu webhook send <name> [-n inst] [--event ev] [--payload json]` | Emits an HMAC-signed webhook delivery using manifest secrets through AgentGateway's `/v1/webhooks/*` route. |
| `kakt emu check-project [dir] [--config file]` | Scans a repository and prints JSON compatibility findings (`supported`, `partial`, or `unsupported` prerequisites). |
| `kakt install-skill kakt-emulator [dir]` | Installs this `.agents/skills/kakt-emulator/` skill bundle into `dir` (defaults to current working directory). |
| `kakt emu install-skill [dir]` | Alias for `kakt install-skill kakt-emulator [dir]`. |

## `kamarkat-emu.yaml` schema

All omitted fields fall back to `DefaultConfig()`:

```yaml
name: default                          # instance name (state dir: ~/.kamarkat/emulator/<name> or KAKT_EMU_STATE_DIR)
namespace: tenant-local-app            # tenant workload namespace (auto-labeled with app-id=<appId>)
platformNamespace: platform-ops        # platform control namespace
tenantId: local
appId: app
appOrigin: http://127.0.0.1:3002       # allowed CORS / origin for preview & gateway
previewDomain: preview.localhost
networkPolicy: cilium                  # userspace NetworkPolicyGuard mode

# Execution mode (release | source; release isolates acceptance from working-tree edits)
mode: release
idTokenAudience: kakt-gateway

# Optional external PostgreSQL override (fails hard on startup if unreachable);
# omit and enable capabilities.postgres: true for supervised Dockerless Postgres 18.7
# postgresUrl: postgres://user:pass@127.0.0.1:5432/app

# Hostnames reachable through the sandbox HTTP_PROXY in addition to CiliumNetworkPolicy rules
allowedEgressHosts:
  - api.openai.com
  - api.anthropic.com
  - generativelanguage.googleapis.com

# Preferred ports automatically resolved upward if busy and exported via `kakt emu env` / `run`
ports:
  APP_PORT: 8080
  UI_PORT: 3002

capabilities:
  credits: false       # Set true to enable Formance ledger mock + AgentGateway force=true CEL guard
  billing: false       # Set true to enable Lago customer API contract mock (Gotenberg PDF returns 501)
  openfga: false       # Set true to enable in-process OpenFGA 1.14.x API (`KAKT_OPENFGA_API_URL`)
  observability: true  # OTLP receiver endpoint; with an app declaring telemetry, a real store and query route (ADR-078 add.12)
  platformMcp: true    # /__emu/mcp endpoint
  postgres: false      # Set true to supervise pinned native PostgreSQL 18.7 without Docker (`KAKT_POSTGRES_URL`)
  lakehouse: false     # Set true to enable ADR-118 Iceberg lakehouse (requires two PG 18 DBs + JDK 25 & 17)
  analytics: false     # Set true with an analytics: declaration for ADR-123 analytics (dbt + Cube); see references/analytics.md

# Consumer apps managed as tenant workloads via PodRunner (`kakt emu up --mode release|source`)
# Supports typed variables: ${repo}, ${binding.<KAKT_NAME>}, ${app.<name>.port.<port>},
# ${app.<name>.url}, ${secret.<group>.<key>} (unknown references fail `up` hard)
apps:
  - name: api
    identity: api-sa
    artifact:
      release: ghcr.io/example/api@sha256:0000...0000
      source:
        command: ["sh", "-c", "exec node src/server.js"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8080
      - name: internal
        containerPort: 9090
        env: INTERNAL_PORT
        internal: true # Denied to sandbox pods under ADR-106
    env:
      DATABASE_URL: "${binding.KAKT_POSTGRES_URL}"
      GATEWAY_URL: "${binding.KAKT_GATEWAY_URL}"
    # Its own telemetry (ADR-078 addendum 12), as workload.telemetry on a cluster.
    # Needs capabilities.observability and `kakt emu fetch observability`.
    # otlp: OTEL_EXPORTER_OTLP_ENDPOINT/_PROTOCOL and OTEL_TRACES_EXPORTER=none
    # query: OBSERVABILITY_QUERY_URL and OBSERVABILITY_QUERY_TOKEN
    # Setting any of these in env is refused.
    telemetry:
      otlp: true
      query: true
    readiness:
      http:
        port: http
        path: /healthz
      timeoutSeconds: 20

# Declared AgentGateway routes (paths matching no declared route fail closed with 404)
routes:
  - path: /api/
    target:
      app: api
      port: http
    auth: inject # inject | verify | none

# Local signed webhook sources (`POST $KAKT_EMU_URL/__emu/webhooks/<name>` or `kakt emu webhook send`)
webhooks:
  - name: github
    path: /v1/webhooks/github
    secret: "${secret.app-secrets.WEBHOOK_SECRET}"

# Optional ADR-118 lakehouse configuration when capabilities.lakehouse: true
lakehouse:
  sourcePostgresUrl: postgres://user:pass@127.0.0.1:5432/postgres    # PG >= 18, wal_level=logical, CREATEDB+REPLICATION
  analyticsPostgresUrl: postgres://user:pass@127.0.0.1:5433/postgres # PG >= 18, CREATEDB+pg_create_subscription
  offlineCacheDir: /path/to/cache                                    # Optional shared artifact cache override
  javaHome25: /path/to/temurin-25                                    # Trino 484 JVM (separate from JDK 17)
  javaHome17: /path/to/temurin-17                                    # OLake 1.2.2 JVM (never forced onto Java 25)
  catalogs: [local_app]
  resolutionWindowMinutes: 1440
  artifactMirrors:
    olake-source: file:///path/to/olake-4a8fd2432e89a13d743d08a4934ba3d9ddd8a59a.tar.gz # checked against embedded SHA-256 pin only

# Maps @sha256:-pinned container images to local commands for EphemeralJob Process Workload Runner
imageMap:
  ghcr.io/example/agent@sha256:0000...0000:
    command: ["sh", "-c", "exec python3 -m agent.server"]
    workdir: /path/to/repo/agent
    env:
      MY_VAR: "value"
    # Optional per-pod dynamic port allocations (overriding static ports across concurrent pods)
    # Note: COMPUTER_APP_PORT (when AGENT_SDK_COMPUTER=1) and APP_SERVER_PORT (when set) are auto-allocated
    localPortEnvs: ["MY_SIDECAR_PORT"]
    # Optional static loopback port(s) allowlisted in this pod's PodProxy only (single-session images)
    localPorts: [4100]

# Secrets pre-populated in agent-vault / Kubernetes Secrets
secrets:
  app-agent-vault-secrets:
    OPENAI_API_KEY: "test-key"
```

## Snapshot, restore, and clean teardown

Use control endpoints between test suites instead of restarting the full `envtest` control plane:

- **Checkpoint state:** `POST $KAKT_EMU_URL/__emu/snapshot` -> returns a snapshot ID/payload.
- **Restore state:** `POST $KAKT_EMU_URL/__emu/restore` (or `kakt emu ensure --restore <snapshot>`).
- **Reset workloads:** `POST $KAKT_EMU_URL/__emu/reset` -> clears transient `EphemeralJob` / `PreviewAccess` test resources.
- **Verify zero leaks:** `GET $KAKT_EMU_URL/__emu/census` -> confirm `"clean": true` before finishing a test run.
