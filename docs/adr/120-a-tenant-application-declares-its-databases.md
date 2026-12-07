# ADR-120: A tenant application declares its databases

**Date:** 2026-12-07
**Status:** Accepted (implementation pending)
**Amends:** ADR-014 (tenant database layout), ADR-118 (the source database is named by key), ADR-088 (the database name and its pin), ADR-090 (the role name and its length budget), ADR-099 (one database per application), ADR-119 (`capabilities.postgres`)
**Relates to:** ADR-074 (Waypoint: OpenFGA per application)

## Context

- **Tenant databases live in `shared-cnpg`.** Every tenant application's database on a managed cluster is a `Database` in the managed cluster's `shared-cnpg` (ADR-014, ADR-099). It is reached through a CNPG `Pooler`. Its role is created by the managed cluster's `TenantDatabase` composition, and its password is held in OpenBao at the application's scope (ADR-117).
- **An application gets exactly one database.** The claim carries a single `database.name`. The hub composition renders one `TenantDatabase` and one `Pooler` for it.
  - The name is derived as `<tenantId>-<appId>-db` (ADR-088). An application that predates ADR-088 pins `database.name` to its old name.
  - An application that declares no database still receives one, because the chart derives the name whenever it is absent.
- **The pooler's settings are declared outside the database:**
  - Its capacity is a top-level `pooler.maxConnections`.
  - Its default is written in three places with two values: 5 in the hub XRD, 25 in the chart and in the composition.
  - `pooler.poolMode` admits one value, `transaction`.
- **`dbOwnerRoleName` is carried but never used.** It goes from the chart through both XRDs, and its role-length rule still counts it. No resource in the `TenantDatabase` composition reads it: ADR-099 returned to one role that owns its database.
- **An application now needs a second database.** Waypoint's per-application OpenFGA (ADR-074) needs a store of its own, under a role the application's main workload does not hold. The platform cannot provide it.
- **The live data behind the only pin is gone.** The only pinned name, Waypoint's `tenant-waypoint-db`, protected data on the persistent test box. That box was deleted on 2026-12-03, and no remaining box carries the name.
- **A database's credential is delivered twice.** The `TenantDatabase` composition writes one Secret addressing `shared-cnpg` directly and a second, `<appId>-<key>-pooler-app`, addressing the pooler, both carrying the same password. Applications need both endpoints: migrations and session-level features (advisory locks, `LISTEN`) need a direct session, which a transaction-mode pooler does not give, and application traffic goes through the pooler.
- **`CONNECT` is granted to every role.** PostgreSQL grants `CONNECT` to `PUBLIC` on every new database, and the `TenantDatabase` composition does not revoke it. Any tenant role can therefore open a session on any other tenant's database on the managed cluster. It can read nothing there without further grants, but separation by database relies on `CONNECT` grants (ADR-118 §5).

## Decision

**A tenant application declares every database it needs as an entry in one list, `databases`. Each entry is a key chosen by the application. The platform derives every name from the key, and provisions each database with its own role, pooler, credential and OpenBao field. There is no other way to declare a database.**

### 1. The declaration

- **Each entry has a key and, optionally, a pooler capacity.**
  - The key is lowercase letters, digits and hyphens, and unique within the application.
  - The capacity is the only setting an application tunes. Its default is declared once, in the hub XRD.
- **An application that declares no databases receives none.**
- **The old fields are removed, not deprecated:** `database`, `database.name`, the top-level `pooler`, `pooler.poolMode` and `dbOwnerRoleName`. A declaration that carries any of them fails rendering with an error naming its replacement.

### 2. What the platform derives per entry

| Resource | Name |
|---|---|
| Database in `shared-cnpg` | `<tenantId>-<appId>-<key>-db` |
| Login role, the database's owner | `tenant_<tenantId>_<appId>_<key>_user` |
| Pooler, always provisioned, transaction mode | `<tenantId>-<appId>-<key>-pooler` |
| Credential Secret in the application's namespace, the only one for the database | `tenant-<appId>-<key>-db-credentials` |
| Password in OpenBao, at the application's scope | field `<key>-db-password` |
| Replication role, only for the database an application names as its lakehouse source (ADR-118 §5) | `tenant_<tenantId>_<appId>_<key>_sub` |

- **One Secret carries both endpoints.** Its connection fields (host, port, user, password, database, TLS mode) address `shared-cnpg` directly, for migrations and session-level work. Its `url` addresses the database's pooler, for application traffic. No second Secret is delivered for the pooler.

- **Names are derived once.** The chart composes each name beside `scopeId`, and the XRDs carry it as a field. A CEL rule rejects any value that disagrees with its components, so no composition re-derives a name (ADR-090).
- **The length budget follows the longest generated name.** With the key in the role name, the fixed parts of `_user` cost 14 bytes, so the tenant id, application id and key together are bounded at 49 bytes. Both XRDs carry the bound. The lakehouse's generated roles (`_sub` here; `_cdc` and `_proj` on ADR-118's `analytics-cnpg`) are no longer than `_user` and do not change it; a longer generated suffix moves the bound.
- **One role per database.** A workload receives only the credentials of the databases its application's charts map to it. OpenFGA's role cannot open the application's main database, and the main role cannot open OpenFGA's.

### 3. Provisioning

- **One `TenantDatabase` per entry.** The universal-tenant chart renders one per-database object on the hub for each entry, and its composition creates one `TenantDatabase` on the managed cluster. The `AINativeSaaS` composition no longer renders a database or a pooler.
- **The pooler belongs to its database.** The `TenantDatabase` composition renders the database, its role, its pooler, its credential delivery and its CA delivery together, so none of them can exist without the others. Readiness is reported per database.
- **`CONNECT` is granted only to the database's own role, and revoked from `PUBLIC`.** A grant from a `sharedData` declaration adds the reader's role (§5). A database named as an application's lakehouse source also grants `CONNECT` to its replication role, and to no other database.
- **One password per database.** Hub-operator generates a password for each declared database at its OpenBao field. A database whose password is missing is reported as not ready; no credential is substituted.

### 4. No migration

- The pin introduced by ADR-088 is removed with the field it pinned. Waypoint declares its main database and its OpenFGA store as two keys, and receives derived names on a new box.
- A box that still carries a pinned database must have it renamed before this release reaches it. Renaming is a data operation, performed under a runbook, and never a side effect of rendering.

### 5. Shared data names a database

- A `sharedData` declaration (ADR-088) names the owner's database by its key. The reader is granted a role on that one database, and on no other database of the owner.
- **The reader's network access follows from what it reaches.** An application that holds no database of its own but reads a shared one receives egress to `shared-cnpg` from that grant. It no longer depends on having a database of its own.

### 6. The emulator takes the same declaration

`kakt emu` replaces `capabilities.postgres` with the same `databases` list (ADR-119). It provisions one database and one binding per key, so an application declares its databases once, for every environment.

### Alternatives considered

- **A second database field beside `database`.** Rejected: two fields declaring the same kind of resource, with different rules, is the confusion this ADR removes.
- **One CNPG cluster per tenant application.** Rejected: tenant applications share `shared-cnpg` on the managed cluster, and the requirement is several databases per application, not a cluster per application.
- **Several databases owned by one role.** Rejected: a workload that needs one store would hold the credential for all of them.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Database declaration (`databases`) | The box's GitOps repository (tenant values) | Tenant application | ArgoCD (universal-tenant chart) | Hub composition | Day-1+ |
| Per-database hub object | Hub Kubernetes API | Platform | Crossplane (hub) | `TenantDatabase` on the managed cluster | Day-1+ |
| Database, role, pooler, `CONNECT` grants | `shared-cnpg` | Platform | Crossplane `TenantDatabase` composition, CNPG, provider-sql | Tenant workloads | Day-1+ |
| Database password | OpenBao, the application's scope | Platform | Hub-operator (generation), ESO (delivery) | Tenant workloads | Day-1+ |

## Consequences

### Positive

- An application that needs several stores declares them, and each store is isolated by its own role.
- One declaration and one default replace two fields, three defaults and a field with one allowed value.
- No tenant role can connect to another tenant's database.
- An application with no database no longer receives one.

### Negative

- Applications that read the pooler's endpoint from `<appId>-<key>-pooler-app` read `url` from the credential Secret instead.
- Each extra database costs a pooler and a role on `shared-cnpg`, which count against its connection limit.
- A box that still carries a pinned database name needs a rename before upgrading.
- Every consumer of the old fields changes in one release: the chart, both XRDs, both compositions, hub-operator, the validation scripts, the workload charts that map credential Secrets, and the emulator.

## Impact

- **ADR-014:** the tenant database layout holds one database, role and pooler per declared key. The `_owner` role it lists no longer exists (ADR-099).
- **ADR-088:** the database name is `<tenantId>-<appId>-<key>-db`, and the `database.name` pin is withdrawn (§4). `sharedData` names the owner's database by key (§5).
- **ADR-090:** the role is `tenant_<tenantId>_<appId>_<key>_user`, and the length budget is 49 bytes across the tenant id, application id and key.
- **ADR-099:** a tenant receives an empty database it owns for each database it declares.
- **ADR-119:** `capabilities.postgres` is replaced by `databases`.
- **ADR-118:** an application's `capabilities.lakehouse` declaration names its source database by key. The publication, the replication role, its `CONNECT` grant and its `pg_hba` rule apply to that database only, and ADR-118 §5's scope rule relies on the `CONNECT` revocation in §3. The lakehouse's own databases are not tenant databases and are not declared here: Lakekeeper's and OpenFGA's metadata is in `lakekeeper-db` on the hub, and projections are on each spoke's `analytics-cnpg`.
- **Waypoint:** its values declare `databases` with keys for its main database and its OpenFGA store, and its `kamarkat-emu.yaml` follows ADR-119's change.

## References

- ADR-014: Platform-Owned Stateful Infrastructure
- ADR-039: Platform Ownership Model
- ADR-074 (Waypoint): OpenFGA per application
- ADR-088: The Tenant and the Application Are Different Axes
- ADR-090: The database role has one name
- ADR-099: The platform provisions a database, not a schema
- ADR-117: Self-Hosted Secret Management on OpenBao
- ADR-118: A Governed Iceberg Lakehouse: Catalog on the Hub, Data on Each Spoke
- ADR-119: Local Platform Emulator in Agent Sandbox Mode
