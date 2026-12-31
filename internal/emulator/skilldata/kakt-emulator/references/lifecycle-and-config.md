# Lifecycle and Configuration (`kakt emu`)

## CLI commands

| Command | Behavior |
|---|---|
| `kakt emu run [-c kamarkat-emu.yaml] [--mode release\|source] [--port NAME=PORT]... [--strict-census] -- <cmd...>` | Starts a throwaway isolated emulator on `:0` control ports, launches declared `apps[]`, exports `KAKT_*` env, runs `<cmd>`, and destroys state on exit. |
| `kakt emu up [-c kamarkat-emu.yaml] [--mode release\|source] [--strict-fresh] [-n name \| --worktree] [--fresh] [--port NAME=PORT]...` | Starts (resuming retained state unless `--fresh` is passed), reuses, or incrementally live-applies compatible changes to a warm background daemon; warns on stale release builds (`--strict-fresh` fails on stale). |
| `kakt emu ensure [-c kamarkat-emu.yaml] [--mode release\|source] [--strict-fresh] [-n name \| --worktree] [--fresh] [--restore] -- <cmd...>` | Attaches to, starts/resumes, or live-applies an isolated background daemon, optionally restores a snapshot, and runs `<cmd>` with exported env. |
| `kakt emu app restart <app> [-n name \| --worktree]` | Restarts one declared `apps[]` service cleanly on its existing ports/routes while keeping all other apps, sandboxes, databases, GitHub, and analytics state running. |
| `kakt emu app mode <app> <release\|source> [-n name \| --worktree]` | Moves one declared `apps[]` service between `release` and `source` live without restarting other apps, moving ports, or losing state. |
| `kakt emu mode <release\|source> [-n name \| --worktree]` | Switches all declared apps (and instance default mode) between `release` and `source` live without losing platform state or ports. |
| `kakt emu logs <app> [-f\|--follow] [-n lines] [--path] [--name inst]` | Reads or follows persistent stdout/stderr logs for a declared app (`<stateDir>/logs/apps/<app>.log`, preserved across restarts). |
| `kakt emu urls [--json] [-n name \| --worktree]` | Prints current gateway, control, OIDC, GitHub, preview, app, and database URLs for a running instance (stable across `down`/`up` on the same `stateDir`). |
| `kakt emu db list\|tables\|query\|shell [--key k] [-n name \| --worktree]` | Runs built-in read-only PostgreSQL inspection (`pgx.ReadOnly` transaction, no external `psql` required) against declared `databases[]`. |
| `kakt emu github status\|sync\|access ...` | Compares emulated GitHub `HEAD` commits vs local checkouts (`status`), syncs a local commit (`sync`), and inspects/grants/revokes App repo ACLs (`access list\|grant\|revoke`). |
| `kakt emu sandbox recycle <sandbox-or-session> [--namespace ns] [--pod-only] [-n name \| --worktree]` | Stops a session sandbox (`<name>` or `sandbox-<name>`) preserving its durable `workspaces/<ns>/<appId>/<workspaceId>/` directory so the next wake loads fresh packs/skills; `--pod-only` deletes only the Pod so `EphemeralJobReconciler` replaces it immediately in-place. |
| `kakt emu apply [-c kamarkat-emu.yaml] [-n name \| --worktree]` | Applies changed `apps[]`, `secrets`, `callers[]`/`backendDependencies`, `github`, `routes[]`, `webhooks[]`, `allowedEgressHosts`, `imageMap`, and newly added `databases[]` in-place, restarting only affected apps (`409` if an immutable field like `capabilities.*` changed). |
| `kakt emu snapshot save\|restore\|list [snap-name] [-n name \| --worktree]` | Saves, restores, or lists full on-disk snapshots under `<stateDir>/snapshots/<name>/` (PostgreSQL `PGDATA`, GitHub stand-in, Analytics, Gateway `S3`/`Credits`/`Billing`, `OpenFGA`, and sandbox workspaces). |
| `kakt emu env [-n name \| --worktree]` | Prints POSIX shell `export KEY=VALUE` statements (`eval "$(kakt emu env)"`). |
| `kakt emu status` | Reports all running emulator instances, PIDs, endpoints, mode, and resolved ports. |
| `kakt emu down [-n name \| --worktree] [--all] [--purge]` | Stops one instance (or all) cleanly, **retaining** databases, GitHub stand-in, analytics, and workspaces on disk by default; pass `--purge` only to delete `<stateDir>`. |
| `kakt emu purge [-n name \| --worktree] [--all] [--force]` | Explicitly deletes retained `<stateDir>` state for stopped (or `--force` stopped) instances. |
| `kakt emu find-port [preferred]` | Finds an open TCP port starting from `preferred`, logging `"info port X is already in use. trying Y instead"` when busy. |
| `kakt emu fetch <lakehouse \| postgres \| observability \| analytics> [--offline-dir dir]` | Downloads, SHA-256 verifies, and unpacks/builds pinned runtime artifacts (`postgres` 18.7.0 native binaries, the full ADR-118 `lakehouse` stack, `observability`: VictoriaMetrics and vmauth v1.152.0, or `analytics`: dbt 1.12.8, Cube 1.8.37, Cube Store, Node 22 and CPython 3.12) into the shared cache outside instance `stateDir`. |
| `kakt emu analytics publish --dir d --repository r --source-uri u --commit c` | Inside a declared analytics builder workload: packs, pushes and signs an analytics artefact (see `references/analytics.md`). |
| `kakt emu webhook send <name> [-n inst] [--event ev] [--payload json]` | Emits an HMAC-signed webhook delivery using manifest secrets through AgentGateway's `/v1/webhooks/*` route. |
| `kakt emu token --caller <name> [--kind service\|user] [--target <app>]` | Mints an OIDC access token for a declared `callers[]` entry scoped to its target `backendDependencies` (add `--sub` / `--email` when `--kind user`). |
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
  github: false        # Set true with github: for local GitHub App/API, bare-git Actions runner, OCI release tar, and webhooks
  gitea: false         # Set true to run a real Gitea (run `kakt emu fetch gitea` once); see gitea:
  youtube: false       # Set true with youtube: for Google OAuth, YouTube upload/videos/playlists and the embedded player

# Consumer apps managed as tenant workloads via PodRunner (`kakt emu up --mode release|source`)
# Supports typed variables: ${repo}, ${binding.<KAKT_NAME>}, ${app.<name>.port.<port>},
# ${app.<name>.url}, ${app.<name>.{oidcProjectId,oidcOrgId,oidcClientId,allowedAzp,serviceClientId,serviceClientSecret,audienceScopes}},
# ${caller.<name>.{appId,serviceClientId,serviceClientSecret,userClientId,userClientSecret,audienceScopes}},
# and ${secret.<group>.<key>} (unknown references fail `up` hard)
apps:
  - name: api
    appId: consumer-api        # Optional OIDC project identifier (defaults to name)
    identity: api-sa
    backendDependencies: []    # Target app names whose OIDC audience scopes this app may request
    mode: source # Optional per-app override ("release" | "source")
    artifact:
      release: ghcr.io/example/api@sha256:0000...0000
      source:
        command: ["sh", "-c", "exec node src/server.js"]
        workdir: "${repo}"
      # Optional explicit paths for release staleness detection (auto-inferred when omitted)
      artifactPaths: ["${repo}/dist/bundle.js"]
      sourcePaths: ["${repo}/src"]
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

# Non-hosted callers (test suites, external services) minted via `kakt emu token` / OAuth2
callers:
  - name: partner-hook
    appId: partner-system
    backendDependencies: [api]

# Optional local GitHub stand-in when capabilities.github: true
github:
  appId: "4242"
  slug: local-gh-app
  clientId: Iv1.localclient
  clientSecret: "${secret.app-secrets.GH_CLIENT_SECRET}"
  privateKey: "${secret.app-secrets.GH_PRIVATE_KEY}"
  webhookSecret: "${secret.app-secrets.WEBHOOK_SECRET}"
  webhookName: github
  callbackUrl: "${app.api.url}/settings/connections/github/callback"
  sourceHost: github.local   # https://github.local/<org>/<repo> trusted by capabilities.analytics
  tokenTtlSeconds: 3600    # Optional default installation token TTL (seconds); expired tokens fail auth
  apps:                    # Optional secondary GitHub Apps (distinct App IDs for per-branch allowedApps)
    - appId: "4243"
      slug: local-session-app
  orgs:
    - login: local-org
      installationId: 1001
      allowedApps: ["4242", "4243"]
  repositories:              # Seeded bare repos on startup/apply with optional local checkout + App ACL
    - owner: local-org
      repo: example-repo
      installationId: 1001
      defaultBranch: main
      sourceRepo: "${repo}"  # Optional local git checkout seeded at ref (default HEAD)
      ref: HEAD
      allowedApps: ["4242", "4243"]
      protectedBranches:
        - pattern: main
          allowForcePush: false
          pushPermissions: write
          allowedApps: ["4242"] # Restricts direct/branch writes to listed App IDs
  tokens:                  # Managed renewable tokens (0600 KAKT_GITHUB_TOKEN_<NAME>_FILE + optional K8s Secret)
    - name: writer
      appId: "4242"
      installationId: 1001
      permissions: { contents: write, pull_requests: write }
      secretName: git-writer
      secretKey: token
    - name: session
      appId: "4243"
      installationId: 1001
      permissions: { contents: write }
      secretName: git-session
      secretKey: token
  packageOverrides:          # Maps npm/npx package specs inside .github/workflows to local scripts
    "@example/cli": "${repo}/packages/cli/bin/cli.cjs"

# Optional local Gitea when capabilities.gitea: true. It is separate from github: above.
# What is declared is created when absent, on `up` and `apply`; nothing is ever deleted.
gitea:
  users: [{ name: builder }]             # Accounts your apps act as, through a token
  orgs: [{ name: acme, owners: [builder] }]
  repositories:
    - owner: acme
      repo: shop
      defaultBranch: main
      sourceRepo: "${repo}"              # Optional with ref: seeds a new repository
      ref: HEAD
  tokens:
    - name: builder                      # KAKT_GITEA_TOKEN_BUILDER_FILE
      user: builder
      scopes: ["write:repository"]       # Gitea's own scope names
      secretName: gitea-builder          # Optional with secretKey
      secretKey: token

# Optional YouTube stand-in when capabilities.youtube: true. It models only the operations listed in
# connect.md; its channels, grants, videos, playlists and upload sessions persist under <stateDir>/youtube
# and are part of backups.
youtube:
  projects:
    - name: studio               # KAKT_YOUTUBE_CLIENT_STUDIO_FILE; quota is per project
      dailyUploads: 100          # videos.insert's own allowance (default 100)
      dailyUnits: 10000          # every other operation (default 10000; playlist writes cost 50)
  accounts:
    - email: maya@example.com    # signs in on the consent page; has a channel
      channelTitle: Maya
    - email: nochannel@example.com
      noChannel: true            # uploads are refused with youtubeSignupRequired
  processingSeconds: 3           # a complete upload reports processing for this long

# Optional generic HTTP Bearer-checking stand-ins (exposed as KAKT_STANDIN_<NAME>_URL)
standIns:
  - name: tavily
    expectedKey: "${secret.app-secrets.TAVILY_API_KEY}"
  - name: runpod
    expectedKey: "${secret.app-secrets.RUNPOD_API_KEY}"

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
    command: ["sh", "-c", "exec python3 -m agent.server"]   # stands in for the image's entrypoint
    # Optional: in-image programs a container's own command may name, and the host program for each. A container
    # command naming one runs with its arguments; any other container command runs `command` above.
    commands:
      python3: /path/to/repo/agent/.venv/bin/python3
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

Use incremental lifecycle commands and disk snapshots between test suites instead of restarting from scratch:

- **Restart one app:** `kakt emu app restart <app>` (or `POST $KAKT_EMU_URL/__emu/apps/{name}/restart`) keeps ports, DBs, and other apps running.
- **Recycle one session sandbox:** `kakt emu sandbox recycle <sandbox-or-session>` stops its `EphemeralJob`/Pod while preserving `workspaces/<ns>/<appId>/<workspaceId>/` so the next message wakes fresh; pass `--pod-only` (`?podOnly=true`) if you want `EphemeralJobReconciler` to replace only the Pod in-place immediately without recreating the `EphemeralJob`.
- **Apply config changes:** `kakt emu apply [-c kamarkat-emu.yaml]` (or `kakt emu up` when config changed) live-applies compatible changes and restarts only affected apps.
- **Checkpoint / restore on disk:** `kakt emu snapshot save <name>` (`POST $KAKT_EMU_URL/__emu/snapshot?name=<name>`), `kakt emu snapshot list` (`GET $KAKT_EMU_URL/__emu/snapshot`), and `kakt emu snapshot restore <name>` (`POST $KAKT_EMU_URL/__emu/restore?name=<name>`, or `kakt emu ensure --restore`).
- **Stop vs purge:** `kakt emu down` retains `<stateDir>` so the next `kakt emu up` resumes Postgres, GitHub, analytics, Gateway, OpenFGA, and workspaces automatically. Pass `down --purge`, `purge`, or `up --fresh` when you want a fresh wipe.
- **Reset workloads:** `POST $KAKT_EMU_URL/__emu/reset` -> clears transient `EphemeralJob` / `PreviewAccess` test resources.
- **Verify zero leaks:** `GET $KAKT_EMU_URL/__emu/census` -> confirm `"clean": true` before finishing a test run.
