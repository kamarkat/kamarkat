# ADR-126: Git Hosting Is a Platform Capability: Repository Hosts, the Git Proxy and Repository Credentials

**Date:** 2026-12-25
**Status:** Proposed
**Relates to:** ADR-121 (an application declares its own authorizer), ADR-117 (OpenBao and ESO), ADR-030
(credential rotation), ADR-123 §4a (artefact trust), ADR-052 (EphemeralJob), ADR-119 (local emulator; its `capabilities.gitea` and `capabilities.github` addenda), ADR-125
(coordinated backup and restore), ADR-106 (sandbox containment), waypoint ADR-082 §3 (the product's git
contract), waypoint ADR-083 §5 (the product's release provider), waypoint ADR-069 §5 (the release artifact),
waypoint ADR-071 §2 (required checks)

## Context

- Workloads reach git only through Kamarkat's git proxy, which authenticates the calling workload by a platform
  identity and injects a per-repository credential it selects (waypoint ADR-082 §3). The proxy and its
  `GitHubRepoToken` resource exist in Kamarkat (`internal/platform/gitproxy`), but no Kamarkat ADR records them:
  the contract is defined only from the product side.
- The proxy resolves callers only as kagent Agents. ADR-082 §3 also entitles the project's computer views, which
  are Substrate Actors without an Agent, to read the app repository. Nothing implements that.
- Credentials are GitHub App installation tokens only. The emulator's GitHub stand-in is the only repository host
  a local instance offers for products; `capabilities.gitea` runs a real Gitea, off by default, with no runner.
- Gitea 28.5.0, the release `capabilities.gitea` pins, provides what a product's repository lifecycle needs:
  repositories and organisations, pull requests with reviews, branch protection with required status checks and
  outdated-branch blocking, per-repository deploy tokens for git over HTTP, signed webhooks including
  `workflow_run`, `workflow_job` and `status`, and Actions. The compatibility matrix below cites the source.

## Decision

Git hosting is one platform capability. GitHub and Gitea are interchangeable **repository hosts** that provide
it; products are written against the capability, not against a host.

### 1. Repository hosts

- **A repository has exactly one host**, recorded when it is provisioned and persisted with it. The host is
  never inferred per request, and never changes implicitly.
- **Hosts:** `gitea` and `github`. In the emulator, `gitea` is the default for new repositories; `github` (the
  stand-in, or remote GitHub) is chosen explicitly. In a cluster, the host is the tenant's configuration.
- **No fallback.** An operation a repository's host cannot perform fails with the host and the operation named.
  It is never retried on another host.
- **Moving a repository between hosts** is an explicit migration operation: repository content, branches, tags
  and protection, then its credentials, then its webhooks, then the recorded host. Nothing migrates on its own.

### 2. The git proxy

- **One endpoint** per environment. Workloads use only it; no workload reaches a repository host's git directly.
- **Caller identity** is a platform-minted token the workload never chooses: a kagent Agent's identity
  (`ResolveAgentIdentity`), or a Substrate Actor's JWT verified against the platform's actor issuer and keys.
  The egress gateway injects it in place of the workload's placeholder (Substrate egress credential injection,
  `actorJwt`). The principal is the verified, immutable identity: the Agent's namespace and name with its
  project and pack labels, or the Actor's UID; never a name the caller supplies. A token the proxy cannot
  verify fails closed.
- **Authorization is the application's own authorizer's** (ADR-121). For each request the proxy resolves the
  repository from the path and the operation (`read` for upload-pack, `write` for receive-pack), and runs one
  OpenFGA `Check` on the repository's application's authorizer instance, as a caller the application declares
  for it (ADR-121 §1): `Check(<subject>, reader|writer, repository:<owner>/<name>)`. This ADR fixes the contract
  the application's model provides:
  - the type `repository`, keyed `<owner>/<name>` on its host, with the relations `reader` and `writer`;
  - the platform's subject types, named by the verified identity and never by the product's labels:
    `kagent_agent:<namespace>/<agent>` for an Agent, `ate_actor:<atespace>/<uid>` for an Actor;
  - the store and model to check, which the application names on each repository credential it declares
    (`authorizer: {storeId, modelId}`) and updates when it pins a new model.
  The application remains the only writer of its relationships; the proxy only checks.
  - The Check reads with OpenFGA's higher consistency and the model id the application pins, so a removed
    relationship refuses the next request.
  - The proxy keeps no repository ACL, role table or entitlement list, and caches no decision.
  - An application without a declared authorizer, a proxy it does not declare as a caller, an error, a timeout
    or an unknown model is a refusal.
- **Permission:** an allowed `read` uses the repository's read credential, an allowed `write` its write
  credential.
- **Injection:** the proxy injects the selected credential on the way to the host and removes the caller's
  identity token. No credential appears in a workload-visible URL, log line, error or git output.

### 3. Repository credentials

- **One credential per repository and permission** (`read` or `write`). It authorizes that repository alone at
  the host. A credential carries no entitlement: who may use it is the Authorizer's decision (§2).
- **Per host:**
  - `github`: a GitHub App installation token restricted to the repository and to `contents: read|write`.
  - `gitea`: a **deploy token** of the repository (`models/deploykey`, `KeyTypeToken`), in read or write mode.
    There is no bot user per repository.
- **API machine identity is separate from git transport.** Repository operations over the host's API
  (provisioning, pull requests, reviews, statuses, branch protection, webhooks) use a scoped machine identity of
  the product's installation: the GitHub App, or a Gitea machine account's access token scoped to the
  repository category. It is held only by the product's control plane (the SDK), never by a workload, and
  never by the git proxy for transport.
- **Lifecycle (Kamarkat owns it; the product declares it):**
  - **Create** with the repository, from the product's declaration.
  - **Rotate:** `github` tokens are re-minted before expiry. `gitea` deploy tokens are rotated by creating the
    replacement, switching the proxy's secret to it, then deleting the old one (Gitea 28.5.0 offers
    regeneration only in its web UI).
  - **Revoke** by deleting the credential. The proxy refuses the next request for which no credential matches,
    and the host refuses the deleted token at once.
  - **Delete** with the repository.
- **Custody and delivery:** the proxy reads each credential from a Kubernetes Secret in its namespace, its only
  delivery contract. No workload, Actor, application code or product agent receives one.
  - **Clusters:** the credential is generated into OpenBao and delivered by ESO (ADR-117); the Secret is only a
    delivery cache, encrypted at rest (ADR-100, ADR-105). Rotation follows ADR-030: the ExternalSecret refreshes,
    and the proxy reads the Secret on use, never caching a value.
  - **The emulator** runs neither OpenBao nor ESO (ADR-119). kakt generates the credential and writes the same
    Secret into the instance's API server, which encrypts Secrets at rest with a per-instance key (ADR-119
    amendment 2026-12-25).
  - The `GitHubRepoToken` controller writes its Secret directly today; in clusters it moves to generating into
    OpenBao with ESO delivery, as ADR-117 requires.

### 4. Gitea 28.5.0 compatibility matrix

Verified in the vendored source at tag `v28.5.0` (`waypoint/feature-references/git/gitea`).

| Capability | Gitea 28.5.0 | Source |
|---|---|---|
| Version identity | Upstream server `gitea version 28.5.0` (kakt-pinned binary); tags `v28.0.0`–`v28.5.0` | binary `--version`; repository tags |
| Required status checks | `EnableStatusCheck`, `StatusCheckContexts` | `models/git/protected_branch.go` |
| Outdated-branch blocking | `BlockOnOutdatedBranch` | `models/git/protected_branch.go` |
| Pull-request workflows test | the pull request's head commit (a test merge exists only after 28.5.0, #40112) | `services/actions/notifier_helper.go` |
| Per-repository git credential | deploy token, read or write, API create | `models/deploykey/deploykey_token.go`; `routers/api/v1/repo/key.go` |
| Deploy-token regeneration | web UI only | `routers/web/repo/setting/deploy_key.go` |
| Webhook events | `push`, `pull_request`, `status`, `release`, `workflow_run`, `workflow_job` | `modules/webhook/type.go` |
| Webhook signature | `X-Gitea-Signature` (HMAC-SHA256), with GitHub-compatible headers also sent | `services/webhook/deliver.go` |
| Container (OCI) registry | Gitea packages registry; not used: the platform OCI registry holds release artifacts | `services/packages` |
| Workflow directories | `.gitea/workflows` and `.github/workflows` by default, so an existing `.github/workflows` file runs unchanged | `modules/setting/actions.go` (`WorkflowDirs`) |
| Actions runner | **`gitea-runner` 6.2.1** (formerly `act_runner`, now `gitea.com/gitea/runner`; released 2026-12-16). Single-job registration `register --ephemeral`, whose credentials are revoked once the job is assigned; host execution by label (`<name>:host`), which runs steps as the runner's user without isolation, so it runs only inside the job's EphemeralJob (ADR-119 amendment §3). Stated minimum server: Gitea 1.26.2; Gitea 28.5.0 is not named by upstream. Binaries for darwin-arm64 and linux-amd64 with GPG-signed `checksums.txt`. **Pinned subject to the first delivery step:** kakt fetches it by the signed checksums and a validation runs a job against Gitea 28.5.0 before anything depends on it | upstream releases, README and CLI reference (not vendored) |

### 5. Traceability

| Product requirement | Product contract | Platform contract |
|---|---|---|
| A project's repository lifecycle is one interface | waypoint ADR-083 §5 `BusinessReleaseProvider`, with `gitea` and `github` implementations | §1 repository hosts |
| Workloads reach git only through the proxy, by project and role | waypoint ADR-082 §3 | §2 git proxy |
| Computer views read the app repository | waypoint ADR-082 §3, ADR-074 §4b | §2 Actor identity, Check (ADR-121) |
| Repository access decisions have one authority | waypoint ADR-074 §3, §4b | §2 Check on the application's authorizer (ADR-121) |
| One credential per repository and permission | waypoint ADR-082 §3 | §3 credentials and lifecycle |
| A pull request merges only after its exact head passes the required checks and is current with its base | waypoint ADR-071 §2 | ADR-119 Gitea runner and protection; §4 matrix |
| A release is activated by an immutable artifact identity | waypoint ADR-069 §5, ADR-083 §3 | platform OCI registry (ADR-119 §3), ADR-125 |
| Git and release artifacts recover to one consistent point | — | ADR-125 amendment 2026-12-25 |

## Acceptance criteria

1. A repository provisioned on `gitea` records `gitea`; every later operation uses Gitea; an operation Gitea does
   not provide fails naming it.
2. An Agent the Authorizer allows fetches its repository through the proxy; an Agent of another project is
   refused, though a credential for the repository exists.
3. A view Actor the Authorizer allows to read fetches the app repository; its push is refused; an Actor it does
   not allow is refused; a forged or expired Actor token is refused.
4. With the Authorizer unreachable, every git request is refused. A relationship removed in the Authorizer refuses
   the next request.
5. No credential value appears in any workload's environment, files, git output or logs.
6. Deleting a credential makes the next fetch fail at once; rotating it keeps fetches working across the switch.
7. A product's API operations work with the machine identity, and the git proxy never holds that identity.

## Alternatives considered

Three responsibilities meet here and stay separate: application ingress and user authorization (agentgateway),
repository authorization and credential mediation (this git proxy), and workload identity and outbound
credential delivery (Substrate egress injection).

| Alternative | Decision | Reason |
|---|---|---|
| **Dedicated git proxy, Authorizer-checked** | **Selected** | A platform-scoped, repository-aware service: it resolves the repository from the git path, verifies the caller's platform identity, asks the tenant's Authorizer, selects the host-specific credential and forwards git smart HTTP (upload-pack, receive-pack, streamed packs). It already exists; it is kept narrow and never becomes a general API gateway. |
| agentgateway as the git data plane, with `ext_authz` and dynamic backend credentials | Viable, not selected | agentgateway can verify the JWT, call `ext_authz`, and inject a credential returned by it. The repository-aware logic would move into the `ext_authz` service unchanged, so nothing is removed; agentgateway instances are application-scoped (ADR-088) while git is platform-scoped, so it would need a new shared deployment; and git smart HTTP over it is unproven against both hosts. |
| agentgateway in front of the git proxy | Rejected | Another hop and another authentication boundary, duplicating the proxy's checks. |
| Substrate egress credential injection alone | Rejected | Injection is chosen by host; repositories on one host need different credentials and permissions (a writer pack uses two). It remains how the caller's identity token reaches the proxy (§2). |
| Repository credentials given to workloads (deploy tokens, App tokens) | Rejected | Breaks the credential-isolation contract: workloads would hold credentials. |
| agent-vault (ADR-052) | Excluded | Credential injection for v1 sandboxes; not the kagent and Substrate identity contract. |
| The proxy asking the product's API (EP-1270 `Check` served by the product) | Rejected | A product service in every git request's path; ADR-121 already gives the application's authorizer to its declared callers. |
| Short-lived repository tokens delivered into the workload (Warp's cloud agents) | Rejected | Warp mints a task-scoped token on proof of workload identity and writes it into the agent's git credentials, refreshing it. Waypoint's agents run generated code, and ADR-082 §3 keeps every credential out of workloads; the proxy injects it instead. |
| A repository ACL kept in the proxy, or entitlement labels on credentials | Rejected | A second authorization store beside the tenant's Authorizer (waypoint ADR-074 §3: one authority). |
| Gitea's own OCI package registry for release artifacts | Rejected | A second artifact authority beside the platform OCI registry, complicating release recovery (ADR-125). |

## Ownership

| Owner | What |
|---|---|
| Kamarkat | Repository hosts, the git proxy, caller identity, the Check on the application's authorizer, credential generation, delivery, rotation, revocation and custody |
| Product (Waypoint) | Declaring each repository's host and credentials; declaring the proxy as a caller of its authorizer (ADR-121); its model's `repository` type and the relationships in it (ADR-074 §4b); its API operations through its machine identity |

## Consequences

### Positive

- One git contract for every product and host; local development needs no external git service.
- Views gain the read access ADR-082 §3 grants them, without a credential reaching them.

### Negative

- The proxy verifies two kinds of caller identity.
- Gitea deploy-token rotation takes three steps at 28.5.0.

## References

- `internal/platform/gitproxy/proxy.go`
- `waypoint/feature-references/agent-substrate/substrate/docs/guides/egress-credential-injection.md`
- `waypoint/feature-references/git/gitea` at `v28.5.0`
