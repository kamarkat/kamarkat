---
name: kakt-emulator
description: >
  Run, connect to, troubleshoot, and verify repo compatibility against the local
  Kamarkat Emulator (kakt emu) in Agent Sandbox Mode (envtest kube-apiserver,
  real Kamarkat Go controllers, userspace Cilium HTTP/CONNECT guard, OIDC RS256,
  AgentGateway, Formance/Lago, and Process Workload Runner without Docker/Kind/k3d).
  Use when booting or stopping kakt emu, writing kamarkat-emu.yaml, wiring KUBECONFIG
  or TLS certs (NODE_EXTRA_CA_CERTS / SSL_CERT_FILE), debugging EphemeralJob,
  PreviewAccess, ValidatingAdmissionPolicy, 403/409/501 responses, or running a
  compatibility check ("will this repo work on kakt emu?").
  Do NOT use for full Kind/k3d cluster-parity VM setups or production hub/spoke deploys.
version: 3
---

# Kamarkat Emulator (`kakt emu`) — Agent Sandbox Mode

Pre-built local platform control plane and sandbox runtime running in a single
host OS process with `envtest` (`kube-apiserver` + `etcd`), Kamarkat's real
Go controllers/webhooks, OIDC/AgentGateway, Formance/Lago capability mocks,
in-process OpenFGA 1.14, optional ADR-118 Iceberg lakehouse platform services
(`versitygw`, `Lakekeeper 0.15.1` + dedicated OpenFGA, `Trino 484` + OPA bridge,
`OLake 1.2.2`, CNPG 1.30.1 two-PG18 logical replication), agent-vault,
S3/workspace-sync, and the Process Workload Runner.

## Pre-flight checks

Before starting an instance or editing config, inspect current state without mutating global shell config:

1. Check binary & running instance: `command -v kakt` and `kakt emu status` (or `kakt emu status --name <name>`).
2. Check if already running in the current environment: `env | grep -E '^(KAKT_EMU_|AGENT_GATEWAY_URL|KUBECONFIG)'`.
3. Check for `kamarkat-emu.yaml` in the repo root (or `--config <path>`).

## Route by intent

Read only the reference needed for the current task:

| User intent | Read first |
|---|---|
| Run throwaway per-change envs (`kakt emu run`), isolate parallel git worktrees (`--worktree`), or reserve conflict-free open ports | [references/ephemeral-and-worktree-isolation.md](references/ephemeral-and-worktree-isolation.md) |
| Install, start, stop, snapshot/restore, configure `kamarkat-emu.yaml` or `imageMap` | [references/lifecycle-and-config.md](references/lifecycle-and-config.md) |
| Copy or adapt a complete minimal multi-app consumer `kamarkat-emu.yaml` (`release` & `source` modes, routing, webhooks) | [references/sample-consumer.md](references/sample-consumer.md) |
| Check host CPU, RAM, disk, cache, and JVM sizing for agent sandboxes | [references/resource-requirements.md](references/resource-requirements.md) |
| Connect app/tests, set `KUBECONFIG`, OIDC tokens, TLS (`ca.crt` vs `ca-bundle.crt`), isolated runs | [references/connect.md](references/connect.md) |
| Answer "will this repo/workflow work with `kakt emu`?" via `check-project` & rubric | [references/compatibility-check.md](references/compatibility-check.md) |
| Debug `ValidatingAdmissionPolicy`, `403`, `409`, `501`, TLS errors, sidecar sync, `/__emu/*` events/logs/faults | [references/troubleshooting.md](references/troubleshooting.md) |

## Rules

- **Isolate per git worktree or test run.** Use `kakt emu run -- <cmd>` for single-shot isolated runs, or `kakt emu up` / `ensure` with `--worktree` (auto-enabled in linked git worktrees) or distinct `--name <branch>` so parallel agents never share state or kill each other's emulator.
- **Let `kakt emu` resolve open ports instead of hardcoding.** Declare app/agent ports with `ports:` in `kamarkat-emu.yaml`, `--port NAME=3000`, or `kakt emu find-port 3000`; busy ports automatically step upward (`info port 3000 is already in use. trying 3001 instead`) alongside `:0`-bound control-plane endpoints.

- **Verify readiness and identity before running tests.** Confirm `GET $KAKT_EMU_URL/__emu/health` returns `200`, `kubectl get ns` succeeds with the instance `KUBECONFIG`, and OIDC token minting works before debugging downstream app errors.
- **Scope environment per run.** Prefer `kakt emu run -- <cmd>`, `kakt emu ensure`, or a subshell `( eval "$(kakt emu env --name <name>)" && ... )` rather than mutating `~/.zshrc` or overwriting project `.env` files permanently.
- **Never disable TLS verification.** Never set `NODE_TLS_REJECT_UNAUTHORIZED=0`, `PYTHONHTTPSVERIFY=0`, `verify=False`, or `curl -k`. Use `NODE_EXTRA_CA_CERTS` (`ca.crt`), `SSL_CERT_FILE` (`ca-bundle.crt`), and (for JVMs/lakehouse) `TRINO_TRUSTSTORE_PATH` (`cacerts.p12`).
- **Pre-fetch pinned lakehouse runtimes when using `capabilities.lakehouse: true`.** Run `kakt emu fetch lakehouse` (cached outside instance `stateDir` and verified by SHA-256) and supply both Java 25 (Trino 484) and Java 17 (OLake 1.2.2) plus two PostgreSQL 18 servers.
- **Pre-fetch analytics when using `capabilities.analytics: true`.** Run `kakt emu fetch postgres` and `kakt emu fetch analytics` (pinned dbt 1.12.8, Cube 1.8.37 and their runtimes). Declaring, landing facts, publishing signed artefacts, model sets and querying are in `references/analytics.md`.
- **Pre-fetch observability when an app declares `telemetry`.** Run `kakt emu fetch observability` (pinned VictoriaMetrics and vmauth v1.152.0); `kakt emu up` fails fast when they aren't cached. Stored label names come from the store's own OTLP translation, so confirm them on a cluster before writing dashboards against them.
- **Keep `@sha256:` image digests intact.** Admission rejects unpinned `:latest` tags on `EphemeralJob`; map pinned images to host commands via `imageMap` in `kamarkat-emu.yaml`.
- **Inspect control endpoints before guessing.** Query `GET $KAKT_EMU_URL/__emu/events` for admission/network denials, `GET $KAKT_EMU_URL/__emu/logs/<ns>/<pod>` for sandbox logs, and `GET $KAKT_EMU_URL/__emu/census` + `POST $KAKT_EMU_URL/__emu/reset` between test runs.
- **No arbitrary `NO_PROXY` for loopback sidecars; bind per-pod ports and bypass proxy for pod-local calls.** `PodRunner` injects `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` with no `NO_PROXY` so shared host services on `127.0.0.1` (internal app ports, databases) remain guarded under ADR-106. For in-pod subprocesses/sidecars (such as a session computer or dev app server), pass `trust_env=False` / `proxy=None` on pod-local loopback HTTP/WebSocket clients AND honor per-pod allocated port env vars (`COMPUTER_APP_PORT`, `APP_SERVER_PORT`, or `imageMap.<ref>.localPortEnvs`) so concurrent pods do not collide on fixed ports like `:4100` (each pod's own `PodProxy` allowlists only that pod's allocated loopback ports).
- **Treat `501 Not Implemented` accurately.** HTTP `501` on billing, credits, or gateway routes means a capability is disabled in `kamarkat-emu.yaml` or an operation (e.g. Gotenberg PDF rendering) is intentionally unimplemented — do not retry as a transient error or misdiagnose as auth failure.

## Security

- Emulator servers bind to `127.0.0.1` loopback by default (`http://127.0.0.1:<port>` control plane, TLS per-instance self-signed PKI for gateway/vault/webhooks).
- Never commit generated state (`~/.kamarkat/emulator/<name>/`), ephemeral kubeconfigs, private signing keys, or `KAKT_IDENTITY_TOKEN_FILE` contents to git.
- Do not bypass `NetworkPolicyGuard` or admission webhooks; fix the `CiliumNetworkPolicy`, `allowedEgressHosts`, or `ServiceAccount` manifest instead.

## Limits by design

- **Ephemeral state:** `envtest` Kubernetes objects, S3 objects, workspace-sync snapshots, and Formance/Lago balances live in memory for the daemon lifetime (`snapshot`/`restore` work across `ensure --restore`, not across cold reboots after `/__emu/snapshot` state is removed).
- **Host-process sandboxing (no gVisor/cgroups):** The Process Workload Runner executes `imageMap` commands as local OS child processes without `RuntimeClass: sandboxed` kernel isolation or Linux cgroup enforcement.
- **HTTP-layer network policy only:** `CiliumNetworkPolicy` enforcement runs through `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY` (`NetworkPolicyGuard`). Direct non-HTTP L4 sockets bypass the proxy, while env-aware clients targeting pod-local loopback ports traverse `PodProxy` (which blocks `127.0.0.1` except that pod's own allocated local ports) unless configured with `trust_env=False` / `proxy=None`.
- **Subset of billing routes:** Gotenberg PDF rendering and unimplemented gateway/billing provider routes return `501` (OpenFGA is supported in-process via `capabilities.openfga: true`).
