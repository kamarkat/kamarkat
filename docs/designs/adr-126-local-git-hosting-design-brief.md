# Brief: Git hosting as a platform capability, with local Gitea as the emulator's default

**For:** the Kamarkat and Waypoint implementers
**Date:** 2026-12-25
**Status:** design for approval. No implementation, migration or E2E change until the document set below is
approved together.
**Governing records:** Kamarkat ADR-126 (new), ADR-119 amendment 2026-12-25, ADR-125 §6a, ADR-108 (amendments
2026-12-25), ADR-106 §4a, ADR-094 (amendment 2026-12-25); Waypoint ADR-082 §13, ADR-071 §2c and §4b, ADR-069 §5a, ADR-083 §5a, ADR-074 §4b and
§5a, ADR-072 §1a, ADR-039 §12–§13, ADR-033 (amendment 2026-12-25), ADR-050 §9. Waypoint's half:
`waypoint/docs/designs/082-repository-hosts-and-local-gitea.md`.

## Ruling

Git hosting is one platform capability. GitHub and Gitea are interchangeable repository hosts; Gitea is the
emulator's default and GitHub is chosen explicitly. Repository access is decided by the application's own
OpenFGA authorizer, credentials are mediated by the dedicated git proxy and never reach a workload, release
artifacts are received from the platform OCI registry by digest and admitted by the platform's artefact trust,
and a project's app invokes its actions through its existing application gateway.

## Replaces

- **`waypoint/services/agent-sdk/v2/briefs/business-repo-tokens.md`:** repository tokens as the carrier of
  entitlement (`agentSelector`). Tokens stay; entitlement moves to the application's authorizer.
- **`waypoint/services/agent-sdk/v2/briefs/git-proxy-access.md`:** "caller entitlement is requested from
  Kamarkat". It is now the Check on the application's authorizer (ADR-126 §2). The one endpoint, the shared
  reachability policy and the token declarations stand.
- **The GitHub Release asset and the `release` webhook** as how Waypoint receives a release (ADR-069 §5): the
  OCI registry by digest, reported by a `waypoint/release` commit status.
- **The GitHub stand-in's execution of workflow steps as unrestricted host shells:** a Job-mode EphemeralJob
  per job.
- **Earlier proposals not adopted:** injecting a repository credential into a view's egress, copying the app
  commit through object storage, entitlement lists on credentials, a new app action gateway, a new runner
  containment, a cosign key pair for releases, ADR-103 public routes for actions (they serve `GET` share links
  only), forwarding an app host's admitted subject to the application (it would hand untrusted code the
  builder's authority, against ADR-108), and signing customers in with the tenant's staff organisation.

## What already exists and is reused

| Capability | Record | Used for |
|---|---|---|
| Gitea 28.5.0 (`capabilities.gitea`) | ADR-119 addendum | The default repository host: pull requests, protection, deploy tokens, Actions, signed webhooks |
| GitHub stand-in and GitHub App tokens | ADR-119 addendum; waypoint ADR-082 §3 | The explicit `github` host |
| The git proxy and `GitHubRepoToken` | `internal/platform/gitproxy`; waypoint ADR-082 §3 | Credential mediation, kept narrow |
| The application's OpenFGA authorizer | ADR-121; waypoint ADR-074 §3 | The single authority for repository and action access |
| Substrate egress credential injection | Substrate egress guide | The caller's identity token to the proxy (`actorJwt`) |
| kagent identity and ate-api Actor JWTs | ADR-124; Substrate | Verified, immutable workload identity |
| OpenBao and ESO (clusters); Kubernetes Secrets | ADR-117, ADR-030, ADR-100, ADR-105 | Credential generation, delivery and rotation |
| Platform OCI registry | ADR-119; ADR-123 | Release artifacts, by digest |
| Artefact trust and signer | ADR-123 §4a | Release signing, provenance and admission |
| EphemeralJob (Job mode), containment, isolation runtime | ADR-052, ADR-106, ADR-107 | One contained job per Actions job |
| Per-application agentgateway | ADR-050, ADR-088 | The app-action route, admitting app hosts cross-origin |
| Preview hosts and preview-access service | ADR-108 | Preview and published app hosts |
| Platform identity provider (Zitadel), access tokens, subject mapping | ADR-060, ADR-094, ADR-095, ADR-057 | Staff and machine callers only: a business's customers are the application's own users (ADR-094 amendment) |
| Identity project per application, access tokens | ADR-094, ADR-095, ADR-110 | A project app's signed-in users |
| Signed local webhook delivery | ADR-119 addendum | Host webhooks to the SDK |
| Coordinated backup | ADR-125 | Git and OCI in one recovery point |
| The writer's release notices | waypoint ADR-071 §2 | Run outcomes waking the session |

Considered and not used: agentgateway as the git data plane, agentgateway in front of the proxy, Substrate
injection alone, credentials in workloads (Warp's model), agent-vault, a product-served Check in the git path,
and Gitea's own registry. ADR-126 records why.

## Design

### 1. Repository hosts (ADR-126 §1; waypoint ADR-082 §13, ADR-083 §5a)

- A project's repositories share one host, chosen at creation and recorded with each repository. The emulator
  default is `gitea`.
- `BusinessReleaseProvider` (ADR-083 §5) gains its `gitea` implementation. Host types stay inside the provider.
- An operation the host cannot perform fails naming it; nothing falls back. Moving hosts is an explicit
  migration.
- Multi-file commits are git pushes through the proxy, never a host's tree API.

### 2. Repository access (ADR-126 §2; waypoint ADR-074 §4b)

- The proxy resolves repository and operation from the git path, verifies the caller's platform identity, and
  runs one OpenFGA Check on the application's authorizer, as a caller the application declares (ADR-121).
- The model gains `repository` (`reader`, `writer`) and `view` (a computer view by Actor UID). Access is
  explicit: the SDK writes ADR-082 §3's table per pack and per view; membership grants nothing.
- Higher-consistency reads, pinned model, no cached decision, fail closed.

### 3. Repository credentials (ADR-126 §3)

- One credential per repository and permission: GitHub App installation tokens, or Gitea deploy tokens. No bot
  users. Credentials carry no entitlement.
- The SDK's API operations use a separate machine identity, never held by a workload or the proxy.
- Delivery is a Kubernetes Secret the proxy reads on use: generated into OpenBao and delivered by ESO in
  clusters; generated by kakt in the emulator, whose API server encrypts Secrets at rest with a per-instance key.
- Gitea 28.5.0 rotation is create, switch, delete. Revocation is a delete, effective at once.

### 4. Pull requests and checks (ADR-119 amendment §2–§3; waypoint ADR-071 §2c)

- Protection on `main`: required checks (the release workflow's check and `waypoint/release-impact`) on the
  exact head commit, and outdated-branch blocking. A base change makes the pull request ineligible until updated
  and passing again. This is the merge-safety contract at Gitea 28.5.0, not a synthetic merge test.
- Deploy is proposed only when the host reports the pull request mergeable under that protection.
- Each Actions job runs as one Job-mode EphemeralJob with a pinned runner for that job, under ADR-106 and
  ADR-107; actions are pinned and offline. The stand-in's jobs run the same way.
- Run outcomes reach the writer's session as today's release notices, from verified webhooks, once per
  repository, check, head commit and outcome.

### 5. Release artifacts (waypoint ADR-069 §5a)

- Build, push to the platform OCI registry, sign and attest through ADR-123 §4a's signer, report the digest as
  a `waypoint/release` commit status, record by digest, admit and activate by digest. A tag is never the
  identity.
- The signer runs whenever the registry runs, not only with analytics.

### 6. Backup and restore (ADR-125 §6a)

- Gitea and the OCI registry are separate components of one recovery point: Gitea suspended for its copy; OCI
  blobs before manifests.
- Restore order: OCI blobs, OCI manifests, Gitea, PostgreSQL, services. After restore: digest checks, every
  recorded release resolves, `git fsck`; credentials issued again before the proxy serves.
- Runner workspaces and build caches are excluded.

### 7. App hosts and a business's customers (ADR-108, ADR-094 amendments)

- **Preview host of a view Actor** (built in the working tree): a record targets the view Actor's app port
  (`actorRef`); the preview-access service reaches it through the router.
- **Linked renderer Actor** (built): reaches only its view's app port by the view's linked name; the view reaches
  its renderer; no credentials (ADR-106 §4a). Emulator: linked-Actor routing in the egress proxy, a private port
  space per Actor, a short runtime directory per Actor.
- **Published host:** a record targets a static export (`staticRef`), may be `access: public`, keeps its host
  across republishing.
- **The app calls its application cross-origin** (ADR-108's untrusted origin): the application's declared route
  admits exactly its app hosts with CORS and no credentials mode; the platform forwards nothing from an app host
  and never presents a preview owner's identity.
- **A business's customers are the application's own users** (ADR-094 amendment): the platform's identity
  provider holds staff and machine callers only. The application keeps its customers, signs them in and verifies
  their tokens itself; its app route is declared `auth: none` with `appHosts`. Nothing to build in the platform or
  in kakt's identity provider (ADR-119 §3d).

## In the set

- **Waypoint ADR-072 §1a:** `waypoint.Actor` requires `appAccess` (`none`, `public`, `signedIn`), which ADR-074
  §5a's reconciliation reads.
- **The runner:** `gitea-runner` 6.2.1, ephemeral, host label inside the EphemeralJob (ADR-126 §4, ADR-119 §3).
  Its run against Gitea 28.5.0 is the first delivery step's validation.

## Platform journey completeness

What the platform half makes pass in the business-release journey and the App Builder's part of it (the full
table is in the Waypoint brief). Status: **design**, **built** (working tree, to validate), **fix**.

| Journey need | Platform piece | Status |
|---|---|---|
| Git on a local host with merges gated by checks | Gitea default, deploy tokens, protection, runner jobs (ADR-126, ADR-119) | design |
| Views and packs reach only their repositories | the proxy's Check on the application's authorizer (ADR-126 §2) | design |
| Releases signed and admitted by digest | ADR-123 signer standing alone (ADR-119 §3b) | design |
| Recovery of git and releases together | ADR-125 §6a | design |
| The App Builder's page shown in its view | preview host on the view Actor, linked renderer, private ports, runtime directory | built |
| The coder's live browser check | Chrome's profile not writable in an emulator Actor: trace where Chrome writes (its user-data and crash directories) and give it the Actor's own writable location, as the runtime directory did for sockets | fix |
| A page doing business, and customers on a published app | cross-origin admission of app hosts, published records (ADR-108) | design |
| A business's signed-up customers sign in | the application's own customer identity (ADR-094 amendment); the app route `auth: none` + `appHosts` (ADR-108) | design |

## Delivery, once approved

1. **Kamarkat, emulator first:**
   1. API server encryption at rest; the standalone signer.
   2. The proxy's Check on the application's authorizer, Actor identity, and the removal of entitlement from
      credentials.
   3. Gitea credentials: deploy tokens and the machine identity, created on demand.
   4. `gitea-runner` 6.2.1 fetched by its signed checksums and proved against Gitea 28.5.0; a Job-mode
      EphemeralJob per Actions job; the stand-in moved onto it.
   5. Gitea as the default host; ADR-125 §6a backup and restore.
   6. Validate the built app-host pieces (view preview, linked renderer, private ports); fix Chrome's profile
      location for emulator Actors.
   7. Published records and cross-origin admission of app hosts (ADR-108 amendment).
2. **Kamarkat, clusters:** credentials generated into OpenBao with ESO delivery; the proxy's caller declaration
   under ADR-121; the app-host pieces in the preview-access service, including its object storage for exports.
3. **Waypoint:** its brief's order of work.
4. **The E2E run** on a new project provisioned on Gitea, until every row of the Waypoint brief's journey table
   passes.

## Validations

Each acceptance criterion in the governing records is proved by a validation module beside its code
(`scripts/validate` or `v2/validate`), run against the emulator, never by new unit tests. The set covers:

- the proxy's refusals: other project, unentitled view, forged token, authorizer down;
- credential revocation and rotation;
- an outdated or failing pull request that cannot merge;
- job containment and cleanup;
- plaintext-free `etcd`;
- release admission refusing altered, unsigned or mismatched artifacts;
- a restore with releases resolving by digest;
- visitor and app-user invocation boundaries from app hosts, with no owner identity and no cookies crossing;
- a view's preview host and linked renderer, and a published host serving an export publicly;
- a customer token refused on platform routes and a platform token refused as a customer's (ADR-094 amendment);
- the coder's browser starting in an emulator Actor.

## Not in this brief

- Migrating existing GitHub stand-in projects to Gitea: an explicit migration run per project, after delivery.
- Gitea 29's test-merge workflows: the protection contract above is complete at 28.5.0.
