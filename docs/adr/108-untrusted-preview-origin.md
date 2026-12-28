# ADR-108: Session previews are served from a separate registrable domain, admitted by a platform handoff

**Date:** 2026-10-20
**Status:** Proposed. The contract below is agreed with the product team (2026-10-20)
and implemented (see "Implementation"). The decision is taken on 2026-11-06, after the
browser proof in "Acceptance criteria", which needs the preview domain to exist.
**Relates to:** ADR-050 (tenant authentication at the gateway), ADR-052 (sandbox
compute and S3 workspaces), ADR-053 (platform-provisioned OAuth clients), ADR-088
(per-application gateway), ADR-106 (sandbox containment baseline), ADR-107 (sandbox
isolation runtime)

## Context

An application can show a live preview of code running in a session's sandbox,
embedded in its own UI. That code is untrusted. Serving it under the application's
registrable domain would let it read or set the application's cookies and act
same-site against the application.

So previews need their own registrable domain and one host per preview. They also
need access control per preview, not just per tenant.

Running the tenant gateway's OIDC login on the preview host doesn't work. Verified
at the deployed gateway version:

- **No `Partitioned` attribute.** The gateway's session cookie can't carry it, so
  inside a cross-site iframe it is an unpartitioned third-party cookie.
- **One fixed redirect URI per login policy.** Hosts per preview would mean a login
  policy and an issuer registration per preview, and the gateway can't hand a
  completed login to another host.
- **No `prompt` control.** Silent completion can't be guaranteed, and an issuer
  login page inside a frame may refuse to render.

The gateway does support external authorisation per request, and that is what this
ADR builds on.

## Decision

### 1. Hosts

Each preview is served at `<previewHost>.<preview-domain>`. The preview domain is a
registrable domain that holds nothing but previews. TLS uses one wildcard
certificate per environment, obtained by DNS-01. The platform assigns the host;
product doesn't choose it.

### 2. The preview record

Product declares a preview as a namespaced resource in its tenant namespace:

```yaml
apiVersion: compute.nutgraf.in/v1alpha1
kind: PreviewAccess
metadata:
  name: <previewId>            # product's id; unique per namespace
  ownerReferences: [...]       # optional, see "Lifetime" below
spec:
  jobRef: <EphemeralJob name>  # the sandbox served; MUTABLE (re-point keeps the host)
  port: <app server port>      # HTTP and WebSocket
  ownerSubject: <issuer sub>   # issuer subject IDs, not emails or usernames
  sharedWith: [<issuer sub>, ...]
  embeddableBy: [<appId>, ...] # optional: further apps of this tenant that may embed it (§3b)
  expiresAt: <RFC 3339>        # required when there is no ownerReference
status:
  host: <previewHost>.<preview-domain>   # fixed for the record's whole life
  conditions: [Ready]
```

- **Lifetime.** The host belongs to the record, not to the job. Product picks one
  of two forms:
  - an ownerReference to the session's EphemeralJob, so deleting that job deletes
    the record and its host;
  - no ownerReference: product deletes the record when the session ends, and
    `expiresAt` is required. Admission refuses the record without it, so a
    forgotten record can't outlive its bound.

  To keep a preview's host when the sandbox is recreated as a new EphemeralJob,
  use the second form and patch `jobRef`. Cookies stay valid across a re-point,
  because they are bound to the preview and host, not to the job. While `jobRef`
  names a job that isn't Running, requests are refused with `unavailable` (§6).
- **Cardinality.** At most one record per (`jobRef`, `port`). A create, or a
  `jobRef`/`port` patch, that would make a second one is refused at admission with
  `409 Conflict`, reason `PreviewTargetInUse`, naming the existing record.
  Admission can race, so the controller also enforces this: of two records on one
  target, the newer never becomes Ready (`Ready=False`, reason
  `PreviewTargetInUse`) and serves nothing.

- **Identity.** The application's SDK creates, patches and deletes the record with
  its own service account. The universal-tenant chart grants create, get, patch
  and delete on PreviewAccess in that namespace only.
- **Tenant binding.** The tenant is the record's namespace. Admission refuses a
  `jobRef` that isn't in the same namespace.
- **Revocation** is a patch to `sharedWith` or a delete. With the
  ownerReference form, deleting the EphemeralJob deletes the record.

### 3. Getting a code

The application's UI calls an endpoint on its own host. The endpoint sits behind
the existing gateway login (ADR-050), so product implements no auth:

```
POST https://<app host>/_platform/preview-access/v1/codes
Content-Type: application/json
{"previewId": "<previewId>"}

200 {"handoffUrl": "https://<host>/_handoff?code=<code>",
     "codeExpiresInSeconds": 10,
     "cookieMaxAgeSeconds": 28800}
403 {"previewAccess": "denied"}     caller is not the owner or in sharedWith
404 {"previewAccess": "not-found"}
```

- The preview-access service reads the caller's `sub` and organisation from the
  session credential the gateway forwards. It validates that credential against
  the same issuer and keys as the application's backend.
- It requires `Content-Type: application/json` and a same-origin `Origin`.
- The code is 256 bits of randomness, single-use, expires 10 seconds after issue,
  and is bound to one host, one subject and one preview.

### 3a. Reading a preview's state

The preview host is the untrusted app's own origin, so a message posted from it is
a hint and never an instruction. The canvas acts on this endpoint, which is behind
the same gateway login as §3:

```
GET https://<app host>/_platform/preview-access/v1/previews/<previewId>

200 {"previewId": "...", "state": "active|expired|denied|revoked|ended|unavailable",
     "host": "<host>", "cookieExpiresAt": "<RFC 3339>" | null}
```

- `state` is for the caller's subject:
  - `active`: the caller is admitted and their cookie is valid;
  - `expired`: the caller is admitted but their cookie has lapsed or was never
    set, so get a new code;
  - `denied`: the caller isn't the owner and isn't in `sharedWith`;
  - `revoked`: they were removed from `sharedWith` after redeeming;
  - `ended`: the record is gone;
  - `unavailable`: the record is valid but `jobRef` isn't Running.
- `cookieExpiresAt` is the expiry of the newest cookie redeemed for this subject
  and preview.
- A record that doesn't exist in the caller's tenant is `ended`. The endpoint
  never says whether it exists in another tenant.

### 3b. Embedding by another application of the tenant (2026-10-22)

A record lives in the namespace of the application whose SDK runs the session.
A sibling application of the same tenant can embed it when the record names
that application:

```yaml
spec:
  embeddableBy: [oranger]      # ADR-088 app ids: each application namespace's app-id label
```

- **Shape.** A set of at most 16 app ids, each a DNS label. Omitted means only
  the record's own application may embed it.
- **Scope.** The tenant is the record namespace's `tenant-id` label (ADR-088). A
  listed app id resolves to the namespace with that `tenant-id` and that
  `app-id`. A record can never be embedded by another tenant's application. An
  app id with no namespace in the tenant embeds nothing.
- **Finding the record.** The §3 and §3a endpoints look `previewId` up in the
  caller's own namespace, and among the records of its tenant that name the
  caller's app in `embeddableBy`. The caller's application is its gateway's
  namespace, never a value in the request.
- **Who may open it does not change.** `ownerSubject` and `sharedWith` decide,
  exactly as for the record's own application. The code, handoff and cookie
  carry the embedding application's origin, so its refusal pages post to it.
- **Admission.** A record is refused when:
  - `embeddableBy` names the record's own application (422);
  - `embeddableBy` is set outside an application namespace (422);
  - another record already answers its name for its own application or for any
    application it names (`409 Conflict`, reason `PreviewNameInUse`, naming that
    record). Each application that may embed a record must find exactly one
    record under each name.
- **Races.** Admission can race. If two records answer one name for one
  application, §3 and §3a refuse that name with `409` and an error body rather
  than pick one.

### 4. Redemption and the cookie

The UI sets the iframe `src` to `handoffUrl`. The preview host routes `/_handoff` to
the preview-access service, which:

- redeems the code;
- sets `__Host-zo-preview=<signed value>; Secure; HttpOnly; SameSite=None;
  Partitioned; Path=/; Max-Age=28800`. The signed value holds preview, host,
  subject and expiry. Max-Age never exceeds `expiresAt`;
- responds with `303` to `/`, so the code leaves the URL.

**The service sets the cookie.** The gateway sets no cookie on the preview host.

### 5. Every request is checked

The platform's public gateway routes every preview host to the preview-access
service, and only there. The service checks each request and then proxies it to
the session's sandbox. Checking and proxying happen in the same process, so there
is no route to a preview that skips the check. That covers document loads, assets
and the dev-server WebSocket upgrade, which is an HTTP request. The service:

- verifies the cookie's signature, host and expiry;
- checks the subject against the record's current owner and `sharedWith`;
- denies when the record is absent.

The service holds every record in memory, fed by a watch. A decision is a local
lookup, and nothing is cached in the gateway or in the decision. Revocation takes
effect when the watch delivers the change; the bound is measured in the acceptance
criteria and must be under 2 seconds. If the check can't be made (service
unreachable or timed out), the request is denied.

Before the request reaches the sandbox, the service strips the `__Host-zo-preview`
cookie. The preview's own code never sees it. On the way back, the service removes
any `X-Preview-Access` header and any `Set-Cookie` for that name the sandbox sends.

This replaced the first draft's "the gateway calls the service per request". The
gateway in front of preview hosts is the shared :443 Cilium Gateway, which has no
external-authorisation hook, and each tenant's agentgateway can't route to a
sandbox chosen per request. Product's interface is unchanged.

### 6. Refusals

Every refusal carries `X-Preview-Access: <state>`, where state is one of `expired`,
`denied`, `revoked`, `ended` or `unavailable`. `unavailable` is answered with `503`. The sandbox's app can't set that header: the gateway
removes it from upstream responses. Using a header makes a refusal distinguishable
from an app error.

| Request | Response |
|---------|----------|
| Document (`Sec-Fetch-Dest: iframe` or `document`) | `401` (`expired`) or `403` (others), a platform page that posts `{type: "zero-ops.preview-access", state, previewId}` to the parent, targeted only at the origins of the applications that may embed it: its own and those in `embeddableBy` (§3b). A browser delivers it only to the actual parent. A refusal reached through a code or cookie posts to that embedder alone |
| Asset or fetch | same status, body `{"previewAccess": "<state>"}` |
| WebSocket upgrade | same status. The browser exposes only a failed connection, so the canvas learns the state when the dev server's client reloads the document |

- **Trust.** The posted message is a hint only. The preview's own code can post an
  identical message from the same origin. On any message, or on a failed load, the
  canvas reads §3a and acts on that answer alone.
- **Getting a new code.** Only when §3a says `expired` does the canvas request a
  new code and reload the iframe. On `denied`, `revoked` or `ended` it does not.
  On `unavailable` it waits for the session and reads §3a again.
- **Proactive refresh.** `cookieMaxAgeSeconds` in the code response lets the canvas
  refresh before expiry.

### 7. A browser that refuses the embedded cookie

If the browser proof shows a supported browser refusing the partitioned cookie in
the embed, then **in that browser the preview opens outside the canvas**, as a
top-level window (`window.open(handoffUrl)`). There its cookie is first-party.

A cookie set during that top-level visit is still third-party when the same host is
embedded later, so the top-level window does not restore embedding. A canvas mode that
embeds the live app is not available in that browser. Nothing else changes: the
record, the code, the state endpoint, the checks and the refusals are the same.

Restoring the embed through the Storage Access API is evaluated in the browser
proof, not promised. That would mean a top-level visit, then a user gesture in the
iframe, then `requestStorageAccess()`, then a redemption that sets an unpartitioned
cookie. It becomes part of this ADR, per browser, only where the proof shows it
working end to end.

### 8. Audit

The preview-access service logs one line per issued code, per redemption and per
denied request, and one sampled line per allowed decision:

- time;
- tenant and namespace;
- preview id;
- subject;
- host;
- request kind;
- decision and state.

The logs go to the platform's log pipeline.

### 9. Network

The preview path reaches only `spec.port` on the record's sandbox. For each Ready
record, the service renders `<record>-preview`, a CiliumNetworkPolicy in the tenant
namespace that admits the preview-access pods to that sandbox pod on that port.
Nothing else gets through ADR-106's sandbox ingress deny. The policy is owned by
the record, so deleting the record deletes it.

## Acceptance criteria

1. Embedded in the application's UI, in current Chrome, Safari and Firefox, and in
   Chrome with third-party cookies blocked: the first navigation, asset requests
   and the dev-server WebSocket upgrade succeed for the owner.
2. A shared subject is admitted. Any other subject, in the same tenant or another,
   is refused with `denied`.
3. A replayed code, a code older than 10 seconds, and a code redeemed on another
   host are each refused.
4. Removing a subject from `sharedWith`, or deleting the session, refuses that
   subject's next request. The measured bound is under 2 seconds.
5. An expired cookie produces `401` with `X-Preview-Access: expired` on a document,
   on an asset, and on a WebSocket upgrade.
6. The sandbox never receives `__Host-zo-preview`. A response from the sandbox can't
   carry `X-Preview-Access`.
7. If criterion 1 fails in a supported browser, the proof shows the top-level
   window working in that browser. It also records whether the Storage Access API
   path restores the embed there (§7).
8. A message posted by the preview's own code, shaped like a refusal message, causes
   no code fetch or reload. Only §3a's answer does.
9. Re-pointing `jobRef` keeps `status.host`, and an existing cookie keeps working.
   While the target isn't Running, requests get `503 unavailable`.
10. A second record on the same (`jobRef`, `port`) is refused with
    `409 PreviewTargetInUse`. In a race, only one of the two records becomes Ready.
11. A record in one application's namespace that names a sibling app in
    `embeddableBy` is opened by its owner in that sibling's UI. The same record
    is `ended` (§3a) and `not-found` (§3) for an application it doesn't name,
    and for any application of another tenant.
12. A record whose name another record already answers, for an application that
    may embed both, is refused with `409 PreviewNameInUse`.

## Implementation

| Part | Where |
|------|-------|
| `PreviewAccess` API (compute.nutgraf.in/v1alpha1) | `operators/ephemeral-job-operator/api/v1alpha1/previewaccess_types.go`; CRD in `config/crd/bases` |
| Service (one binary, same image as the operator) | `cmd/preview-access`, `internal/previewaccess`: `server.go` (§3, §3a, §4–§6), `cookie.go` (§4), `jwt.go` (§3 identity), `state.go`, `reconciler.go` (§1, §2 status and cardinality, §9), `webhook.go` (§2 admission) |
| Deployment, RBAC, admission, its own ingress policy: a separate component from the operator (`config/default`), because it needs cert-manager and Cilium | `config/preview-access/` |
| Public listener `*.<previewDomain>`, wildcard certificate, route | `manifests/tenants/charts/platform-spoke-gateway` (`preview.domain`) |
| The app-side route, app origin, gateway label | universal-tenant `previewAccess.enabled`. The gateway's egress is not restricted; preview-access admits tenant gateways by label at its own ingress. A policy with an egress section would make the gateway default-deny egress (2026-10-21: it denied waypoint's DNS). |
| Per-environment issuer and preview domain | environment-manager `previewDomain`; `spoke-catalog/templated-fields.yaml` |

**How the caller is identified.** The service reads **which application** is calling
from the source address of the tenant gateway pod that made the call. Those pods are
labelled by the chart and are the only callers Cilium admits on that port. The
namespace never comes from a header or a path. **Who** is calling comes from the
session credential the gateway forwards: RS256, verified against the platform
issuer's keys.

**The signing key** is generated by the service on first start into the Secret
`platform-ops/preview-access-signing-key`. It is encrypted at rest (ADR-105) and
never leaves the cluster. Deleting the Secret rotates it, which sends every cookie
down the `expired` path.

**One addition to the code response:** a record that isn't Ready (another record
already holds its target) gets `503 {"previewAccess":"unavailable"}`.

**No preview domain is a hard failure, not a state.** Without `previewDomain`:

- the service refuses to start, naming the variable;
- PreviewAccess creates are refused at admission (`failurePolicy: Fail`);
- the preview listener is not rendered;
- `108-untrusted-preview-origin.sh` P2 fails.

No preview is ever served from a domain other than the declared one.

### Enabling previews in an environment

1. Buy the preview registrable domain, and **delegate it to the DNS account the
   platform writes to**: the one holding the hub domain's zone, which the ACME
   dns01 solver and external-dns use. Until it's delegated, no wildcard
   certificate can be issued and no `*.<previewDomain>` record can be published.
2. Release a bundle that carries the preview-domain plumbing:
   - the dns01 solver's `dnsZones` and external-dns's `args[2]`
     `--domain-filter` both follow `global.previewDomain`
     (`spoke-catalog/templated-fields.yaml`);
   - no per-box edit is needed.
3. Then set `previewDomain` for the environment manager (in the box's values).
   - The chart refuses a domain that equals, contains or sits inside the
     platform's own domain.
   - This step is what turns previews on: preview-access starts, and the
     listener, certificate and route render.
4. For each app: set `previewAccess.enabled: true`, and grant its SDK
   `previewaccesses` in `workloadRbac`.
5. The app's frontend allows the preview origin in its own
   Content-Security-Policy (`frame-src https://*.<previewDomain>`). Otherwise
   the browser blocks the embedded preview.

Dev's preview domain is `nutgraf.top` (2026-10-22).

## Local development mode (2026-10-22)

So that developers can verify code builds and the preview logic on a local Kind
stack, preview-access has a second mode, `--mode=local`. It's the user's
decision (2026-10-22) that local should skip the multi-domain setup. Origin
isolation, login and the preview cookie are verified in dev only.

| | `--mode=platform` (every real environment) | `--mode=local` (Kind only) |
|---|---|---|
| Preview host | `p…<previewDomain>`, HTTPS | `p….preview.localhost:<port>`, HTTP |
| Who is calling the app API | tenant-gateway pod address, plus a verified issuer token (§3) | a configured development subject, for one configured namespace; the application is whichever configured origin (`LOCAL_APP_ORIGINS`, one per local app) the request's `Origin` names, and a refusal page posts to each configured origin |
| Browser admission | single-use handoff, then `__Host-zo-preview` (§4) | none: a preview request is admitted when the record admits the development subject |
| Admission webhook | yes | no (no certificate). The reconciler still never makes a second record on one target Ready; the `expiresAt` rule isn't enforced. |
| Per-preview network policy | `--network-policy=cilium` | `--network-policy=none` |

Everything else is one implementation in both modes:
- the records, hosts and Ready ranking;
- the state machine and the refusal shapes;
- proxying, WebSocket included.

**Where the code differs:** the two points where they differ are interfaces in
`internal/previewaccess/mechanism.go`: `Identity` and `Session`.
- The platform implementations are in `platform.go`.
- Local mode's are in their own package, `internal/previewaccess/localmode`.
- Nothing in `internal/previewaccess` branches on the mode.

**Guards:**
- **Kind only.** Local mode refuses to start unless every node's `providerID`
  starts with `kind://` (`localmode.RequireKind`).
- **No defaults.** Both `--mode` and `--network-policy` are required and have no
  default.

The manifests and installer are under `scripts/local/` (see its README).

## Ownership

| Part | Owner |
|------|-------|
| Preview domain, wildcard certificate, preview gateway, preview-access service, PreviewAccess CRD and its RBAC, audit | Platform |
| Creating, updating and deleting PreviewAccess records; calling the code endpoint; reacting to refusals | Product |

## Consequences

- Product implements no auth on the preview path and holds no signing keys.
- The cookie-signing key lives in the platform secret store, per environment.
  Rotating it ends every preview cookie, which then follows the `expired` path.
- The preview-access service is on the request path of every preview. It fails
  closed: if it is down, previews are down; nothing else is affected.
- It runs as **one replica**, because handoff codes are single-use and held in
  memory. High availability needs a shared code store first.
- What it remembers in memory, which a restart loses:
  - who has redeemed what. After a restart, a revoked subject reads `denied`
    rather than `revoked`;
  - state reported as `active`, which reads `expired` until the next handoff.
    Both still stop or renew correctly.
- Buying the preview domain is a prerequisite.

## Amendment 2026-12-25: a preview can serve a Substrate Actor's port

A session on kagent serves its computer from a Substrate view Actor, not an
EphemeralJob (waypoint ADR-050 §8). Its previews use this ADR unchanged, with one
more kind of target.

- **The record names exactly one target:** `spec.jobRef` (an EphemeralJob, as
  above) or `spec.actorRef` (`atespace`, `name`: a Substrate Actor). Admission refuses
  a record with both or neither. `port` is the Actor's declared port the app serves.
- **Cardinality** is one record per (target, port), for either kind.
- **Lifetime.** An Actor is not a Kubernetes object, so the record takes the second
  form of §2: product deletes it with the session, and `expiresAt` is required.
- **Reaching it.** The preview-access service reaches an Actor through
  `atenet-router`, on the record's port, as an allowed router caller. The router
  resumes a suspended Actor on the request, so a preview request wakes it.
  Proxying, WebSocket included, is otherwise §5's.
- **State.** The target is unavailable (§6) when the Actor does not exist, or cannot
  be resumed. A suspended Actor is not unavailable: the next request resumes it.
- **Network.** Ingress to an Actor's port comes only through the router, which admits
  only its allowed callers, so §9's per-preview policy is the router's allowlist.
- **Local mode** is unchanged: the records, hosts, states and proxying are one
  implementation for both kinds of target.

## Amendment 2026-12-25 (Proposed): published apps, and an app calling its application cross-origin

A product's app runs on a preview host while it is built (above), and on a **published host** once the product
publishes it for its customers. On both, the app is untrusted code on its own registrable domain (Context), so it
never acts with any identity the browser holds for the application: it calls the application cross-origin with
only a credential issued to the app's own user.

- **A published record** targets a static export instead of a workload: `spec.staticRef` (an object-storage
  prefix the product's publish wrote), with exactly one of `jobRef`, `actorRef` and `staticRef`. Its host is fixed
  for the record's life, so republishing changes the prefix, never the host.
- **Access mode** `spec.access`: `owner` (the default: ownerSubject, sharedWith, embeddableBy, as above) or
  `public`. A `public` record admits every request without a handoff and sets no cookie; it is allowed only with
  `staticRef`, so a live workload is never public.
- **The app calls its application cross-origin.** An application may admit its own app hosts on a declared
  gateway route (ADR-088): the platform renders CORS on that route for exactly the hosts of the application's
  preview and published records, with no credentials mode (no cookies cross), and the route's own authentication
  (a bearer access token, ADR-095) or none for a route the application declares anonymous. The preview-access
  service forwards nothing from the app's host to the application, and no subject admitted to a preview host
  (its owner) is ever presented to the application by the platform.
- **Refusals** are §6's. A `public` record is never `denied`; it can be `ended` or `unavailable`.

**Acceptance criteria**
1. A published host serves the export at its root to an anonymous browser; republishing keeps the host.
2. `access: public` with a `jobRef` or `actorRef` is refused at admission.
3. The application's admitted route answers a request from its app host with CORS for that host only, and refuses
   a credentialed (cookie) request; another origin gets no CORS grant.
4. No request from an app host reaches the application carrying the preview owner's identity.

## Amendment 2026-12-25: the emulator's preview host is a loopback origin

The local emulator (ADR-119) runs platform mode: the handoff, the `__Host-zo-preview` cookie, the gateway's
caller check and the per-record admission are unchanged. Two things differ from a cluster.

- **The preview host serves HTTP on loopback**, at `http://p….preview.localhost:<port>`. Browsers treat
  every `*.localhost` origin as a secure context, so the Secure, Partitioned `__Host-` cookie holds, and the
  person's browser needs no trust in the instance's CA, which ADR-119 never installs in a host trust store.
  Each preview is still its own origin.
- **A preview link is built from a base**, `{host}` standing for the record's host, as local mode already
  does (`LOCAL_PREVIEW_BASE`): `https://{host}` on a cluster, `http://{host}:<port>` in the emulator. The
  base is required; a session without one does not start.
- **The gateway's caller is the instance's application namespace**, the one that declares the app origin,
  tenant and app (§3), not the platform namespace.

## References

- Plan: `docs/plans/adr-039-sandbox-platform-capabilities.md`
- Gateway source at the deployed tag: `http/oidc/session.rs:206-305`,
  `http/oidc/redirect.rs`, `http/oidc/mod.rs:131,243`, `http/ext_authz.rs`
