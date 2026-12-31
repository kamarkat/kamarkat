# ADR-127: A published app's server routes and its database, in `kakt emu` and `kakt vm`

**Date:** 2026-12-30
**Status:** Proposed
**Amends:** ADR-108 (Untrusted Preview Origin: published apps), ADR-120 (A tenant application declares its databases)
**Relates to:** ADR-119 (Local Emulator), ADR-124 (Local Emulator Linux VM), ADR-093 (The app must not own its
tables), Waypoint ADR-050 §8 (view Actors), Waypoint ADR-091 (full-stack apps), Waypoint ADR-092 (deployed whole from
one immutable release)

## Context

- A product publishes an app's pages on a **published host** (ADR-108 amendment 2026-12-25): a `PreviewAccess` record
  with `spec.staticRef`, `access: public`. The preview service serves the export for GET and HEAD. A public record is
  allowed only with `staticRef`.
- Waypoint's apps are full stack (Waypoint ADR-091): their pages call their own server on the same origin
  (`/graphql`, `/api/auth/*`), where the app's people sign in with the app's own Better Auth. On a published host today
  every such call answers with the export's `index.html`, and a deep link (`/sign-up`) comes back as
  `application/octet-stream`.
- On kagent, a product runs a workload as a Substrate Actor it creates through ate-api, reached through
  `atenet-router` (Waypoint ADR-050 §8; ADR-108 amendment 2026-12-25, `actorRef`). Waypoint runs each app's server that
  way (Waypoint ADR-092).
- A tenant application declares its databases statically, as keys (ADR-120). A business's app needs its own database
  when its first release deploys, one per business and app, created at runtime. Nothing provides that.
- An application never owns its tables' administration (ADR-093): the platform creates databases and roles.

## Decision

**A published app keeps its static pages exactly as published today. The platform adds two supported capabilities,
the same in `kakt emu` and `kakt vm`: its published host routes the app's server paths to the app's server Actor, and a
tenant application gets an isolated database for each of its sub-applications at runtime.**

### 1. A published host routes declared server paths to an Actor

A `staticRef` record may name its app's server: `spec.server` = an `actorRef` (atespace, name), its `port`, and the
path prefixes the server answers (`paths`, for example `/graphql`, `/api/`). A request whose path is under one of them
is proxied, every method and WebSocket, to that Actor through `atenet-router`; every other request is the static
export's, as today. A record with `spec.server` may be `access: public`.

- **The host stays the same** when `spec.server` or `spec.staticRef` is re-pointed, so a Deploy switches both at once
  by one update of the record.
- **Isolation of a public server:** its Actor has no platform identity and no credential but what its product binds
  into it; its egress is its `EgressPolicy` (for Waypoint: its database and its app route), everything else refused;
  its ingress comes only from the preview service through the router, on its port.
- **State:** the record is Ready only when its export is readable and its server Actor exists and answers on its
  port; otherwise its server paths answer `503 unavailable` and the record's `status` says why. `status` names the
  Actor and the export prefix it serves, so the product verifies which release its host serves.

### 2. A static export's app routes are served as pages

A path with no extension that falls back to the export's `index.html` is served as `text/html`, the type of the
document served.

### 3. A tenant application's sub-application databases, at runtime

A tenant application asks the platform for a database for one of its sub-applications (Waypoint: one per business
and app), by key, at runtime. The platform creates it once with its owning role and credentials, isolated from every
other database, following ADR-120's derived names with the sub-application in them, and returns its connection to the
application only. The same key returns the same database: a request is idempotent, and the database outlives every
server that uses it. The application never receives administrative rights. In `kakt emu` and `kakt vm` the
emulator's supervised PostgreSQL serves it (ADR-119); production follows ADR-120's provisioning.

### 4. One implementation for both targets

The preview service, its routing and the database capability are the same in `kakt emu` and `kakt vm`: the emulator
runs identically on the host and inside the VM, which differ only in how Actors run.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Published record with `spec.server` | Tenant namespace (Kubernetes API) | The product (Waypoint's Deploy) | `PreviewAccess` reconciler | The app's people | Day-1+ |
| A sub-application's database, role and credentials | Supervised PostgreSQL (emulator) / ADR-120 provisioning | Kamarkat | Kamarkat | The product, for its sub-application's server | Day-1+ |
| The server Actor | Substrate | The product | — | The preview service | Day-1+ |

See ADR-039 for the ownership model.

## Consequences

### Positive

- A full-stack app is served from its published host, pages and server on one origin, with no change to how its
  pages are published.
- A product gets isolated databases for its sub-applications without administering a database.

### Negative

- Published hosts serve public live workloads: their isolation rests on §1's limits, which must hold in both targets.

## Impact

- Amends ADR-108: `spec.server` on a `staticRef` record, public with it; static app routes served as pages.
- Amends ADR-120: runtime databases for a tenant application's sub-applications.
- `kakt local` and remote boxes are not decided here.
