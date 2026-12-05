# Request to the Kamarkat platform team: `kakt emu` runs any consumer's apps, and knows no consumer

**From:** Waypoint (a Kamarkat consumer).
**Concerns:** ADR-119, *Local Platform Emulator in Agent Sandbox Mode*. This asks for an amendment.
**Date:** 2026-12-05.

## The problem

ADR-119 makes `kakt emu` "the standard Dockerless local integration runtime for Kamarkat consumer repositories". Today it falls short of that in two ways.

### 1. The emulator is coupled to one consumer, Waypoint

| Where | What |
|---|---|
| `internal/emulator/config.go:30–31` | `upstreamBff` and `agentServeUrl`: Waypoint's topology (a BFF and an `agent-serve`) as manifest fields |
| `internal/emulator/gateway.go:31, 41, 63, 77–81`; `emulator.go:103` | The gateway forwards `/api/*` to one hard-wired upstream, `UpstreamBFF` |
| `internal/emulator/emulator.go:289`; `podrunner.go:47, 846–856` | `rewriteClusterLocal` sends `*-sdk-sandbox.*.svc.cluster.local` to a hard-coded `http://127.0.0.1:3009` (Waypoint's SDK sandbox port), and **every other** `*.svc.cluster.local:` address to `agentServeUrl` |
| `internal/emulator/instance.go:236, 249` | The emulator exports `WAYPOINT_ENV=emulated` and `WAYPOINT_ID_TOKEN_AUDIENCE=local-bff` |
| `internal/emulator/gateway.go:279` | A comment points to `waypoint-sdk` source |
| ADR-119, Consequences | Prescribes `WAYPOINT_ENV=emulated` as the consumer contract |

A second consumer can't use the emulator without code changes in Kamarkat. That contradicts ADR-066's layering, under which a consumer is never part of the platform.

### 2. A consumer can't declare its own apps, so each one writes its own launcher

- The manifest (`config.go`) has no way to declare the consumer's services.
  - `imageMap` serves only the pods that `EphemeralJob` creates.
  - ADR-119 §4 says the Platform Service Supervisor runs "platform services that a capability declares (not tenant workloads)".
- So Waypoint keeps a 690-line launcher, `waypoint/packages/deploy/stack/dev-emu.ts`, that does platform work outside the emulator:

  | `dev-emu.ts` | What it does | Why it belongs in the emulator |
  |---|---|---|
  | `writeResolvedEmuConfig` (lines ~168–211) | Rewrites `kamarkat-emu.yaml` with regexes: `${WAYPOINT_ROOT}`, `${COMPUTER_DIR_*}`, ports, `upstreamBff`, `agentServeUrl`, `appOrigin`, `tenantId`, `appId`, and egress hosts | The manifest has no variables or port references |
  | `pickPort` (line ~104) | Picks a different port when the first is busy | Port allocation is the emulator's job (its skill already says "let `kakt emu` resolve open ports") |
  | `spawnService` (line ~262), `main` (lines ~570–660) | Starts `agent-serve`, the SDK and the BFF (`tsx src/index.ts`) and the frontend (`vite`) as host processes, outside the emulator | These run outside the emulator's identity, admission, egress policy and lifecycle, unlike any Kamarkat workload |
  | `ensurePostgres` (lines ~227–243) | Starts Postgres with `docker compose` | Docker inside a "Dockerless" runtime |
  | `startGithubWebhookForwarder` (line ~335) | Relays GitHub webhooks from an event-stream proxy into the app | Delivering external webhooks locally is a platform concern (ADR-119 already routes `/v1/webhooks/*`) |
  | `waitForHttp`, and continuing when `agent-serve` is unhealthy (line ~577) | Its own readiness checks, including one that carries on after a failure | Readiness and failure are the emulator's to own, and they must fail hard |

**The consequence we hit:** the environment Waypoint tests in *is* the developer's working tree. Acceptance can't run against a pinned build while development continues in the same checkout, so unrelated work in progress leaks into acceptance runs.

## What we ask for

### R1. No consumer names in Kamarkat

- Remove `upstreamBff`, `agentServeUrl` and every `WAYPOINT_*` export from the emulator, its manifest schema and ADR-119. Routing comes from R3.
- Remove `rewriteClusterLocal`'s hard-coded port and its catch-all.
- The emulator exports only platform-named bindings (`KAKT_*`: gateway URL, OIDC issuer and JWKS, the token audience it mints, control URL, kubeconfig, CA bundle, capability endpoints).
- A consumer maps those bindings to its own variable names in its manifest (R2).

### R2. Consumers declare their apps

`kamarkat-emu.yaml` gains an `apps` section. Each app declares:

| Field | Meaning |
|---|---|
| `name` | Unique within the manifest |
| `artifact` | `release`: a pinned image digest or package version, resolved through `imageMap`. `source`: a working-directory command, for development. Each app declares both. |
| `ports` | Named ports, allocated by the emulator. Other declarations refer to them by name, never by a fixed number. |
| `env` | Values bound from platform bindings (R1), from other apps' ports and URLs, and from manifest `secrets` |
| `readiness` | An HTTP or TCP check, with a timeout |
| `dependsOn` | Start order |
| `identity` | The ServiceAccount or workload identity the app runs as |

**How the emulator runs them:**
- It runs each app through the Process Workload Runner as a **tenant workload in the consumer's namespace**: the same identity, admission, egress policy, logs and leak census as any Kamarkat workload, and the same as a pod `EphemeralJob` starts.
- The whole manifest runs in one **mode**:
  - `--mode release`: every app runs its pinned artifact. Used for acceptance.
  - `--mode source`: every app runs from the working tree. Used for development.
  - The mode is part of the canonical hash that decides whether a warm instance can be reused.
- **Hard failure, everywhere:**
  - an app that fails readiness stops the instance, with that app's logs;
  - a busy declared port that the emulator can't allocate is an error;
  - an unresolved reference in the manifest is an error, never an empty string.

  No "continuing" after a failure.

### R3. Routing and service names, declared

- A `routes` section maps gateway paths to apps: `/api/*` to an app's named port, with the token-injection rules ADR-119 already applies.
- In-cluster service names resolve from Kubernetes `Service` objects to the declared app or platform-service endpoints. This replaces `rewriteClusterLocal`.
- An address that matches no declared service is refused, never redirected to a default.

### R4. Manifest variables

- The manifest references are typed: `${app.<name>.port.<port>}`, `${app.<name>.url}`, `${binding.<KAKT_NAME>}`, `${secret.<group>.<key>}`, and `${repo}`, the directory holding the manifest.
- The emulator resolves them itself.
- An unknown reference fails `kakt emu up` and names the reference.
- Consumers stop rewriting the manifest with regexes.

### R5. Postgres without Docker

- ADR-119 makes the consumer's Postgres servers the consumer's (`postgresUrl`). Either:
  - (a) the emulator provides a declared, supervised Postgres for consumers that ask for one (pinned, as the lakehouse services are, ADR-119 §4); or
  - (b) ADR-119 states that the consumer supplies a reachable server and the emulator fails `up` when it can't reach it.
- Please decide which. Today Waypoint uses `docker compose`, contradicting "Dockerless".

### R6. Delivering external webhooks locally

A declared way to deliver an external provider's webhooks (GitHub first) into a local app, through the gateway's `/v1/webhooks/*` route. It should be signed and verified exactly as in a cluster, without a consumer-side relay. If this is out of scope for the emulator, say where it belongs.

### R7. Proof it's generic

Ship a minimal **sample consumer**: two apps, one route, and one capability, in a repository other than Waypoint. It runs under `kakt emu` in both modes with no change to emulator code. This is ADR-119's conformance check that no consumer is special.

## What Waypoint will do once these land

- Replace `dev-emu.ts`'s orchestration with `apps`, `routes` and variables in `waypoint/kamarkat-emu.yaml`. `dev:emu` becomes `kakt emu up --config kamarkat-emu.yaml --mode <mode>`.
- Map `KAKT_*` bindings to Waypoint's own variables, and drop its reliance on `WAYPOINT_*` coming from the platform.
- Keep Waypoint-only steps in Waypoint: database migrations and seed data, and staging pack computer directories. Each becomes an app's build or start command, not launcher code.
- Run acceptance in `release` mode, so the working tree never leaks into an acceptance run.

## Not in this request

- Production cluster behaviour. Nothing here changes hub or spoke clusters.
- Building consumer artifacts. Consumers build and pin their own.

## Acceptance

Run by the Kamarkat team, then confirmed by Waypoint:

1. **No consumer names remain.**
   - `grep -rni waypoint` in `internal/emulator/`, `cmd/kakt/` and ADR-119 returns nothing.
   - The manifest schema has no consumer-specific fields.
2. **The sample consumer (R7)** starts in both modes with no emulator change.
   - Its apps run as tenant workloads (identity, egress policy, logs, leak census).
   - Its route works through the gateway with real OIDC.
3. **Failures are hard:**
   - an app that fails readiness stops `up` and names the app;
   - an unknown manifest reference fails `up` and names it;
   - an undeclared in-cluster address is refused.
4. **Release mode isolates from the working tree.** With an instance up in `release` mode, editing the consumer's working tree changes nothing that is running.
5. **Waypoint migrated.** Waypoint's `dev:emu` runs on the new manifest. The existing Waypoint live flows pass in `release` mode: the governed release, and the Builder with business-builders sessions and their computers. `dev-emu.ts` no longer starts services, picks ports, rewrites the manifest or calls Docker.

## Questions for the platform team

1. Should apps share the `imageMap` mechanism, or have their own artifact resolution?
2. R5: does the emulator supervise Postgres, or does the consumer supply it?
3. R6: does webhook delivery belong in the emulator, or somewhere else?
4. Is ADR-119 amended, or superseded by a new ADR, for consumer apps?
