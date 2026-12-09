# ADR-123: An application runs its analytics models on the platform

**Date:** 2026-12-08
**Status:** Accepted as design (2026-12-08), revision 7. Stage 1, `kakt emu` (§9), is implemented. Stage 2, managed clusters, is being implemented.
- Revision 1 was rejected at design review on 2026-12-08. The review approved the architecture and ownership boundaries, including the new controller, and required four corrections:
  - a production-stable dbt;
  - Cube's production cache and queue;
  - workload-bound identity;
  - an artefact trust boundary.
- Revision 2 makes those corrections (§6, §7, §7a, §4a) and the review's three observations (§3, §6, §2). It doesn't reopen the approved decisions.
- Revision 3 (2026-12-08, the platform owner's decision) sets the placement (§1a):
  - dbt and Cube run as one shared stack per managed cluster in `platform-analytics`, isolated per application inside it, not as a stack per application;
  - nothing runs per environment or on the hub;
  - no dedicated per-application stack is offered.
- Revision 4 (2026-12-08) answers the review of revision 3, which approved the placement, the shared stack and the controller, and required seven corrections. It also closes three gaps Waypoint raised:
  - **Review:** Cube Store storage and its failure contract (§7); orchestrator keying for aggregate limits (§7); the `raw.append` privilege boundary (§3); the cluster's tenant boundary and environment scope (§1a); one ServiceAccount per workload and bounded revocation (§7a).
  - **Waypoint:** retiring a model set during a build (§4); the scope convention (§3, §7a); builder identity for repositories created at runtime (§4a).
- Revision 5 (2026-12-08) makes the four corrections and the topology qualification the review of revision 4 asked for:
  - the Cube Store ownership row (Ownership);
  - recovery from permanent volume loss (§7);
  - what per-application limits do and don't isolate (§8);
  - structured source-repository matching (§4a);
  - Cube Store as a deliberately minimal, capacity-bounded topology (§7).
- Revision 6 (2026-12-09, the platform owner's decision) answers Waypoint's requests from building against Stage 1:
  - source repositories in any organisation on a declared host (§4a);
  - both build bounds and the retention boundary in the dbt project, and the landing id from `raw.append` (§3, §6);
  - retention that a build can rely on (§3, §6);
  - results cached until the build changes (§7);
  - the signing call on clusters (§4a);
  - an artefact format an independent builder reproduces byte for byte (§4);
  - scoped joins (§4a);
  - the retention ceiling (§3);
  - tenant ids that aren't DNS labels, and names for long ids (§2).
- Revision 7 (2026-12-09, the platform owner's decision) scopes what runs where (§1, §1a, §2, §5, §7): the box permits the capability, each managed cluster opts in, and within an opted-in cluster each component runs only while something uses it.
**Amends:** ADR-118 (the analytics database is not the lakehouse's; its projection cluster is renamed), ADR-119 (`kakt emu` gains the capability), ADR-120 (an analytics database is not a declared database and has three roles)
**Relates to:** ADR-066 (selectable capabilities), ADR-078 (observability), ADR-112 (each platform application owns its PostgreSQL cluster), ADR-117 (OpenBao), ADR-121 (an application's own authorizer); Waypoint ADR-077 (business analytics)
**Requested by:** Waypoint, in `.agents/spec/analytics/analytics-capability-request.md` and `analytics-delivery-request.md`

## Context

- **Waypoint needs business analytics for each customer business:** metrics, entities, cohorts, funnels and retention over that business's own events. It feeds Builder charts, agents and experiment evidence. Waypoint generates the models from its business ontology; it asks the platform to run them, without interpreting them.
- **The widely adopted open-source pair** is dbt Core for transformation and Cube Core for semantic serving. The platform runs neither today.
- **The only analytical database in the design is the lakehouse's.** ADR-118 places a projection cluster, `analytics-cnpg`, on each managed cluster, only while the lakehouse is enabled. The lakehouse is deferred, and analytics must run before it. Analytics cannot depend on it.
- **The two databases differ in kind.** The lakehouse projection is rebuildable from the source, so it runs as one instance with no backup, and a multi-instance cluster would need failover slots verified (ADR-118 §5). Analytics raw facts are the system of record for what an application landed. They need backups and the platform's replica ladder.
- **What the vendored references establish** (read at the source, `waypoint/feature-references/observable-agentic-infra/`):
  - **dbt, repository `dbt-core` at `ff5041710`:**
    - `main` is dbt v2.0, a Rust rewrite. Its source is Apache-2.0, but the `dbt` distribution is under a dbt product licence; only `dbt-oss` is open source (`docs/roadmap/2026-12-once-and-future-dbt.md`).
    - v2's Postgres adapter is not mature: Postgres is scheduled after Spark, ClickHouse and Fabric (same document).
    - The Python v1 line is on `1.latest`.
    - v1.12 is the generally available, actively supported release; upstream's version policy supports it to 15 July 2027.
    - v1.13 is announced but not yet released ("In the next six months, we will release dbt v1.13", same document). It will be the last v1 release, under long-term support.
  - **Cube Core 1.8.37 (`cube` at `0873bd29db`), Apache-2.0 and MIT:**
    - every hook this design relies on exists in `packages/cubejs-server-core/src/core/types.ts`: `checkAuth`, `queryRewrite`, `contextToAppId`, `contextToOrchestratorId`, `repositoryFactory`, `scheduledRefreshContexts`;
    - the SQL API and the Postgres-wire API listen only when a port is set (`CUBEJS_SQL_PORT`, `CUBEJS_PG_SQL_PORT`, `packages/cubejs-backend-shared/src/env.ts`);
    - development mode, and the Playground with it, is opt-in (`CUBEJS_DEV_MODE`);
    - Cube Core has no MCP endpoint;
    - Cube's production topology is, at minimum, API instances, a refresh worker, a Cube Store router and Cube Store workers on shared storage (`docs-mintlify/cube-core/deployment.mdx`);
    - Cube Store (Apache-2.0, `rust/cubestore`) is both the cache and queue store (its cachestore) and the pre-aggregation store;
    - the in-memory cache and queue (`cacheAndQueueDriver: 'memory'`) is per process. It is lost on restart and shared by nothing.

## Decision

**An application that needs analytics declares `capabilities.analytics`. The platform gives it its own analytics database on a dedicated analytics cluster, runs the dbt project and Cube models the application publishes, and serves only the exact artefact digest the application names. The analytics capability is independent of the lakehouse.**

### 1. The capability

- **Three scopes decide what runs:**

  | Scope | Set by | Effect |
  |---|---|---|
  | Box | `capabilities.analytics.enabled` in the box's management values, off by default (ADR-066) | Permission only. Nothing runs on any cluster because of it. An application declaring analytics on a box that doesn't select it fails to render. |
  | Managed cluster | `spec.analytics.enabled` on that cluster's `SpokePool`, false by default, carried to the cluster's ArgoCD entry as the label `analytics: enabled` | The shared stack (§1a) is installed on that cluster only, and only while the box also selects the capability. An application declaring analytics that is placed on a cluster without it fails to render, naming the cluster. A cluster that should stay light never carries it. |
  | Resource | The cluster's own state | Within an opted-in cluster, `analytics-cnpg` and the controller run; the Cube API instances and Cube Store run only while the cluster has at least one model set, and dbt runs only as a Job during a build (§5, §7). |

  The cluster flag is explicit, not derived from what is placed there, so the hub checks it when it renders an application and nothing computes demand per cluster.
- **An application declares it** in its own values: the ingestion workload, the calling workloads, the raw retention period and resource limits. A declaration naming an unknown workload fails to render.
- **Turning it off** follows ADR-118 §10's states: Enabled, Retained while any application's analytics database remains, Disabled. Nothing is deleted while data remains.

### 1a. Placement: one shared stack per managed cluster

- **Everything that touches an application's data runs on the managed cluster where that data lives.** ADR-082 deploys an environment's application to every cluster serving the environment, as a separate instance with its own data on each. Each instance lands its facts on its own cluster, so its analytics run there too.
- **Not per environment.** A stack per environment would move one cluster's facts to another, or through the hub. That couples the clusters' failures and puts tenant data on a path the platform keeps off the hub (ADR-078 add.10). It is the same split as observability: the stores on every cluster, the reader in one place. Here the reader is the application itself, which already runs on each cluster.
- **Not on the hub.** The hub holds only the control plane: credentials (hub-operator, OpenBao), the box's trust root and the capability state.
- **One shared stack per managed cluster,** in the platform namespace `platform-analytics`:

  | Component | Scope |
  |---|---|
  | `analytics-cnpg` | one per cluster; a database per application |
  | `analytics-controller` | one per cluster |
  | dbt builds | Jobs in `platform-analytics`, one ServiceAccount per application |
  | Cube stack (§7) | one per cluster, serving every declaring application on it |

  The stack is isolated per application by credentials, models, caches, limits and network (§7, §7a), as the lakehouse isolates applications in its shared Trino (ADR-118). No application's namespace holds the dbt or Cube credential.
- **A managed cluster is one tenant's and one environment's.**
  - Every cluster belongs to exactly one tenant, and a box to one customer (ADR-078 add.2 §1, ADR-065), so everything sharing a cluster's stack is one customer's.
  - Every cluster declares exactly one `environmentSlug` (ADR-082), so an application has at most one instance on a cluster, and `<tenantId>-<appId>-analytics` is unique on it.
  - A change to either assumption reopens this placement.
- **What this means across clusters:** an application's analytics cover the data on the cluster where it ran. An application whose subject (a Waypoint business, for instance) stays on one cluster, as its operational data already does, sees all of that subject. An analytics view across clusters is not offered. If one is ever needed, it is the lakehouse's to provide (a catalog on the hub, a Warehouse per cluster), not a Cube spanning clusters.

### 2. The analytics cluster and database

- **`analytics-cnpg` belongs to this capability.**
  - It is a CNPG cluster on each managed cluster that opts in (§1), present while the box also selects `capabilities.analytics`.
  - It is a platform application cluster in ADR-112's sense: owner roles separate from login roles, a pooler, backups to the cluster's object store, the 1/2/3 replica ladder by environment, metrics and a NetworkPolicy.
- **The lakehouse keeps its own cluster.** ADR-118's projection cluster is renamed `lakehouse-projection-cnpg`. It stays single-instance, rebuildable and unbacked. Adopting the lakehouse later never touches analytics data.
- **Each declaring application gets one database,** `<tenantId>-<appId>-analytics`, with three login roles:

| Role | Permissions | Held by |
|---|---|---|
| `tenant_<t>_<a>_ingest` | `EXECUTE` on `raw.append` only. No direct insert, update, delete or read | The one declared ingestion workload |
| `tenant_<t>_<a>_dbt` | Read `raw`; create and own each model set's schemas | The platform's dbt runs for this application |
| `tenant_<t>_<a>_cube` | Read only the serving schemas of Ready model sets | This application's Cube |

- **Names.** On a managed cluster, tenant and application ids are DNS labels (they form the namespace, ADR-088), and the names above use them as they are. An id the emulator accepts that isn't a DNS label (its own `local_tenant`) contributes a label instead: lowercased, each run of other characters made `-`, and the first 8 hex digits of the id's SHA-256 appended. The label is stable and unique per id.
- **Length.** A name that fits PostgreSQL's 63-byte limit is used whole. A longer pair of ids is cut to fit and gets the first 12 hex digits of the SHA-256 of both ids, so the names stay unique and stable, and every id the platform accepts can declare analytics. Waypoint's 26-character ULID application ids need this on clusters too.
- **Separation:**
  - `CONNECT` is revoked from `PUBLIC`, as in ADR-120;
  - no role reaches another application's database;
  - Cube never holds the ingest or dbt credentials.
- **Credentials:** each password is generated by hub-operator at the application's OpenBao scope (ADR-117). ESO delivers each only to its holder:
  - the ingest password to the application's namespace, for its one ingestion workload;
  - the dbt and Cube passwords to `platform-analytics` only, never to the application's namespace.
- **Shared compute, stated.** One database per application isolates access, not compute: every application on a managed cluster shares `analytics-cnpg`'s CPU, memory, I/O and connections. The boundary against a noisy neighbour is:
  - a connection limit and a `statement_timeout` on each role, from the declaration within platform ceilings;
  - one dbt build at a time per application;
  - an alert per application on connections, long-running statements and database size, and one per cluster on capacity.

  An application that needs dedicated compute is a later decision (its own cluster), not a setting.
- **Not an ADR-120 database.** It isn't declared in `databases[]` and isn't on `shared-cnpg`. ADR-120's one-role rule applies to declared databases, not to this one.

### 3. The raw schema is the platform's

- **The platform creates and owns `raw`.** The application doesn't migrate it.
  - **`raw.facts`:**
    - key, content digest, type, occurred-at, the payload as JSON;
    - **`scope`**, a non-empty value the application sets on every fact and the platform doesn't interpret (for Waypoint, the project), indexed with `ingested_xid`;
    - `ingested_xid`, set by the platform to the writing transaction's id.
  - **`raw.key_registry`:** unpartitioned, primary key on the application's event identity, with the content digest.
  - **`raw.append`:** the only write path. It writes the registry row and the fact row in one transaction.
    - **It is `SECURITY DEFINER`, owned by a dedicated non-login role,** `tenant_<t>_<a>_raw_owner`. That role holds only `INSERT` on the two tables, and `SELECT` on the registry to compare digests.
    - Its `search_path` is fixed to `raw, pg_catalog, pg_temp`, with `pg_temp` last. Every object it references is schema-qualified, and no role but the owner can create in `raw`.
    - `EXECUTE` is revoked from `PUBLIC` and granted only to the ingest role.
    - It returns the landing transaction's id (`xid8`), comparable with a build's watermark (§6).
    - Repeating a key with the same digest lands nothing and returns the id the fact originally landed with.
    - Repeating it with a different digest fails, with the key named.
- **Partitioning and retention are the platform's.**
  - `raw.facts` is partitioned by ingestion day, and the platform creates partitions ahead.
  - It drops whole partitions older than the declared retention, and nothing else.
  - **The retention boundary:** the transaction that drops partitions records the boundary it applied. Every fact that landed before the boundary has been dropped, and no fact at or after it ever is. The boundary only moves forward.
  - **Retention never runs during a build.** Retention and an application's builds hold the same advisory lock in its analytics database, so a build never sees a fact dropped while it runs (§6).
  - **Ceiling:** `retentionDays` and `idempotencyHorizonDays` are at most 800 (two years plus lateness, one partition per ingestion day).
- **The idempotency horizon is declared, and is at least the retention.**
  - The application declares how long a producer may replay a key: its idempotency horizon.
  - A registry row is kept until both its fact's partition has been dropped and the horizon has passed. Registry rows may outlive their facts; a fact never outlives its registry row.
  - A key replayed within the horizon is recognised; after it, a replay is a new fact.
  - The horizon is part of the platform's guarantee and is stated to the producer; a replay window longer than the horizon is the producer's error.
- **Generic.** The schema carries no meaning. Any application lands facts the same way.

### 4. The artefact and the model set

- **The artefact:**
  - an immutable OCI artefact, addressed by digest, containing one dbt project, one or more Cube models, and a manifest naming each model's id and digest and the dbt project's digest;
  - the platform validates it against the contract before anything runs; a mismatch is a named contract violation.
- **`AnalyticsModelSet`,** in the application's namespace, one per artefact. Its spec holds:
  - the artefact digest;
  - the refresh schedule, between 5 minutes and 24 hours;
  - the models to serve;
  - a build-request field, so an activation can ask for an immediate build.
- **Its status:**
  - Ready only when the dbt build and every declared Cube model are ready;
  - readiness per model id;
  - each failure named: contract violation, failed model, failed test (named), Cube load error, or digest mismatch.
  - Every failure is hard; nothing partial is served.
- **Several at once.** Each model set builds into its own schemas, `ms_<digest prefix>`, and never shares a physical object with another.
- **The format is published, so an independent builder reproduces the digest byte for byte.** The consumer contract (`kakt emu install-skill`, `references/analytics.md`) states every rule; the shared package's packer is its reference implementation.
  - **Layout:**
    - `analytics.json`, written by the builder;
    - `dbt/`;
    - `cube/`;
    - an optional `app/`, the application's own files, which are inside the digest and never read by the platform.
  - **The layer:** an uncompressed USTAR tar with fixed header bytes and sorted entries. It isn't compressed because compressed output differs between implementations.
  - **The manifest:** exact OCI manifest bytes with an empty config.
  - **Platform-injected files:** the platform injects the `kamarkat` dbt source and the schema naming at build. A project may ship its own copy, so it parses offline, and the platform's replaces it.
- **Deleting it** is ordered by a finalizer:
  1. Cube stops serving its digest, and it leaves the registry;
  2. no new build starts for it;
  3. a running build is cancelled: its Job is deleted and its database sessions are terminated;
  4. its schemas are dropped once no build session remains;
  5. the finalizer is removed.

  A delete never races a build: the schemas are never dropped under one.

### 4a. Artefact trust and admission

A digest establishes what an artefact is, not who built it. The platform runs an artefact's SQL with a database credential, and loads its models into a process that holds one. So an artefact is admitted only when all of the following hold:

1. **A trusted builder signed it. The builder is trusted, not each source repository.**
   - Each application declares, in the box's repository, the **builders** allowed to publish its artefacts. Builders are a short, fixed list that doesn't grow with the application's customers:
     - **a CI workflow:** the certificate issuer and exact workflow identity, verified by Sigstore keyless signing; or
     - **a builder workload in the box:** its namespace and ServiceAccount. It signs through a per-application signing key in OpenBao's transit engine, which it authenticates to with its own ServiceAccount token. The key never leaves OpenBao, and only that workload may use it. The controller verifies with the key's public half.
   - Each application also declares the **source repositories** its builders may build from, as a structured rule: a Git host and an organisation path. Repositories created at runtime under that organisation need no declaration.
   - **Or a Git host in any organisation** (`anyOrganisation: true`), where the builder alone is the trust anchor. It serves an application whose repositories are created in its customers' own organisations. The builder must then rebuild the artefact from a release the application has verified, rather than trust the source's CI. Every other check still applies.
   - **The signing call is the same everywhere.** The builder workload sends `POST /v1/sign` with its own projected token (audience `analytics-signing`), naming an artefact already in the registry and its source.
     - The platform authenticates the token, refuses an undeclared builder, and signs the provenance with the builder's identity taken from the token, never from the request.
     - It then publishes the attestation beside the artefact.
     - On clusters the signing key is the application's OpenBao transit key; `kakt emu` uses a per-instance key.
   - **Matching is by path segment, never by string prefix:**
     - the provenance's repository URI is normalised first: scheme `https`, host lowercased and without port or user information, no trailing slash or `.git`, and no empty, `.` or `..` segment and no percent-encoding (any of those is refused rather than repaired);
     - it matches only if its host equals the declared host, and its leading path segments equal the declared organisation path, segment for segment, followed by at least one more segment;
     - so `acme` authorises `git.example/acme/shop` and `git.example/acme/team/shop`, and never `git.example/acme-untrusted/shop`.
   - `kakt local` and `kakt emu` use the builder-workload form, since they have no external OIDC issuer.
2. **It carries build provenance.**
   - An in-toto build-provenance attestation, signed by the same builder, names the source repository and commit and the builder.
   - Its subject digest must equal the artefact digest.
   - Its source repository must match the declared prefix.
3. **Its contents are confined to what the platform can bound:**
   - **Cube models:** YAML only. JavaScript model files execute in Cube's process, so they are refused.
   - **Every cube exposes a dimension named `scope`, and it stays public.** A model with a cube that lacks one is refused (§7a).
   - **Every join equates the two cubes' scopes:** `{CUBE}.scope = {other}.scope AND (<condition>)`. The scope filter (§7a) applies to the cubes a query names; this keeps a cube that a join passes through, but the query doesn't name, in the same scope. `meta`, and `public: false` on a cube only joins reach, are allowed.
   - **dbt:**
     - no Python models;
     - packages vendored in the artefact and pinned by its lock file;
     - the build runs with no network except `analytics-cnpg`, so `dbt deps` cannot fetch anything.
   - **SQL, macros and hooks** run only as the dbt role, whose permissions (§2) bound what they can do.
4. **The contract** (§4) is then validated.

Failure at any step is a named admission failure, and nothing from the artefact runs. Signatures and attestations are verified again when an artefact is re-fetched.

### 5. The reconciler: a new controller on managed clusters

- **A model set needs a reconciler with five jobs:**
  - fetch and verify an OCI artefact;
  - run dbt as Jobs;
  - swap builds in the database;
  - tell Cube which digests to serve;
  - report status per model.

  A Crossplane composition can't report per-model status, and hub-operator reconciles only hub resources. **This is a new controller, `analytics-controller`, in a platform namespace on each managed cluster that opts in (§1).** The design review approved it (2026-12-08).
- **One implementation.** Its logic lives in one shared package, run by the controller on clusters and in-process by `kakt emu`, as the lakehouse reconciler is (ADR-118, ADR-119).
- **It also owns the raw schema's partitions and retention** (§3).
- **It decides which serving components run.** It scales the Cube API instances and Cube Store from zero when the cluster's first model set appears, and back to zero when its last one is retired. ArgoCD ignores their replica counts.

### 6. Builds and the ingestion watermark

- **dbt Core 1.12.x with the `dbt-postgres` release its compatibility matrix pairs with it,** pinned, in a platform image for both architectures.
- **Each build is a Job in `platform-analytics`:**
  - it runs under the application's own dbt ServiceAccount, with only that application's dbt credential;
  - its network reaches only `analytics-cnpg`;
  - its resource limits come from the application's declaration, within platform ceilings;
  - one build at a time per application.
  - Moving to 1.13 waits until it is generally available. dbt v2 waits until `dbt-oss` supports Postgres.
- **The watermark is the transaction-id bound:**
  - each build opens by reading `pg_snapshot_xmin(pg_current_snapshot())` as its watermark W;
  - it includes exactly the facts with `ingested_xid < W`;
  - a fact whose transaction was not resolved when the build began is in the next build;
  - the watermark is exact in transaction order. It concerns ingestion only; event-time closure is the application's.
- **The build's bounds reach its models.**
  - The dbt project reads the two watermarks as variables, `kamarkat_watermark` and `kamarkat_previous_watermark` (null on the first build), and the two retention boundaries, `kamarkat_retention_boundary` and `kamarkat_previous_retention_boundary` (null until a drop).
  - It reads facts through the platform's `kamarkat` source:
    - `facts` holds those below W;
    - `facts_since_last_build` holds those at or above the previous W.
  - Facts dropped since the previous build are exactly those that landed between the two retention boundaries.
  - All four values equal what `_build` records.
  - A build holds the retention lock from reading its bounds until its swap commits (§3).
- **Correcting earlier results is the model provider's.** The watermark says which facts a build read. When a late but permitted fact arrives, revising entities and aggregates computed earlier is the job of the application's models (Waypoint ADR-077), not the platform's.
- **Builds are swapped, never edited in place.**
  - dbt builds into the model set's next schema, starting from a copy of the current one for incremental models, and runs every test there.
  - On success, one transaction makes it current and writes the build record into it. `_build` holds the build id, the watermark and the previous watermark, the retention boundary and the previous boundary, and finished-at.
  - A failed build leaves the current one serving and is reported.
- **Tying a result to its build.**
  - The platform's Cube configuration adds a `watermark` member to every served cube, read from `_build` in the same statement as the data.
  - The application requests it with each query, and the result names the watermark it read.
  - A build completing mid-query can't mix two builds within one statement.

### 7. Serving with Cube

- **Cube Core 1.8.37, one shared stack per managed cluster,** in `platform-analytics`, serving every declaring application on that cluster. Its configuration file is the platform's; no application supplies code to it.
- **The stack is Cube's production topology:**

  | Component | Instances | Role |
  |---|---|---|
  | API instances | the 1/2/3 ladder by environment | Serve queries |
  | Refresh worker | 0 | Not run: the platform schedules no refresh contexts, and API instances check refresh keys per query. It returns with pre-aggregations |
  | Cube Store router | 1 | The cache and queue store for every API instance and the refresh worker; routes to workers |
  | Cube Store workers | at least 1 | Execution; pre-aggregation storage once they are decided |

  - **Storage:** the router and its worker run as containers of one pod, on one node, sharing one persistent volume as Cube Store's storage path.
    - Cube supports a local path when all Cube Store nodes are on one machine. A single filesystem gives the strong consistency Cube Store requires.
    - S3-compatible stores in general don't guarantee that consistency; Cube names only AWS S3, GCS and Azure Blob. So no object store is used.
    - The volume is the cluster's block storage class (ADR-122's `local-path` on `kakt local`). It holds the metastore and the cache and queue, so a restarted pod recovers its state.
    - Enabling pre-aggregations later reopens this storage choice.
  - **Cube Store's state is disposable.** It holds the metastore and the cache and queue, all derived; no business data lives there, and with pre-aggregations excluded there is nothing authoritative.
    - It is not backed up.
    - After the volume is permanently lost, the platform starts Cube Store on a new, empty volume. Cube rebuilds its runtime state, and queries and refreshes resume against the authoritative analytics databases.
    - What is lost is cache warmth and in-flight queued queries, which callers retry.
  - **The cache and queue are Cube Store's** (`cacheAndQueueDriver: cubestore`), shared by every instance of the stack and surviving an API instance's restart.
  - **Results are cached until the build changes.**
    - The platform sets each served cube's refresh key to its serving build's watermark. A refresh key declared by a model is refused.
    - Cube 1.8 revalidates refresh keys in the background, so a query just after a swap may still be answered from the previous build.
    - Its `watermark` member names that build, and the new build is served within seconds.
    - An application decides whether a result includes a fact by comparing the watermark with the fact's landing id, never by time.
  - **Failure contract, stated without HA:**
    - open-source Cube Store replicates no node, and any node being down is a complete Cube Store outage (Cube's production guidance);
    - so if the Cube Store pod, its router, its worker or its volume is unavailable, **all analytics serving on that managed cluster is unavailable** until it returns;
    - callers get an error and retry, and nothing is served from a partial state;
    - the API instances' replicas don't change this. The platform claims no Cube Store high availability.
  - **A deliberately minimal, capacity-bounded topology.**
    - One router and one worker is less than Cube's production guidance, which recommends at least two workers and larger resources. It is chosen because pre-aggregations are excluded and a single failure domain is accepted.
    - It isn't a generally scalable Cube Store configuration. Its resource ceilings are set per environment, and its saturation is alerted.
    - Adding workers is a capacity decision for later, which still gives no high availability.
- **The per-application registry.**
  - The controller assembles it from each application's declaration and its Ready model sets: the application's namespace, its calling workloads, its database's Cube credential, the digests it may be served, and its limits.
  - Cube reads it, and a change needs no restart.
- **Isolation per application inside the shared stack:**
  - **Models:** `repositoryFactory` is keyed by application and digest, and serves only that application's Ready digests.
  - **Database:** `driverFactory` connects with the application's own Cube role, so its queries can't read another application's database.
  - **Compiled models:** `contextToAppId` is the application and the model digest. Each release's models compile once, and are shared by that application's scopes, never by another application or digest.
  - **Workload budget:** `contextToOrchestratorId` is the application alone. Each application has one orchestrator, so its query concurrency, queue and connection pool are one budget across all its scopes and digests. An application can't gain budget by using more scopes or digests.
  - **Scope:** separated by the authenticated context and `queryRewrite` (§7a), not by the orchestrator. The scope filter is part of the generated SQL, so the query cache key, which is derived from that SQL, differs by scope.
  - **Limits:** each application's orchestrator has its own concurrency and timeout, and per-application alerts.
  - **No application code in the process:** models are YAML only (§4a).
  - **Residual risk, accepted as the lakehouse accepts it for Trino:** a compromised Cube process on a cluster exposes the Cube credentials of that cluster's applications, all one customer's.
- **Exactly the requested digest:**
  - a fetch sidecar materialises each Ready model set's Cube files at a path named by its digest;
  - `repositoryFactory` returns Cube's file repository for the application and digest in the security context, and no other;
  - an unknown digest is refused.
- **No pre-aggregations in this ADR.** The stack already runs Cube Store, so enabling them later adds no component. Enabling them is a later decision, which must route `scheduledRefreshContexts` and pre-aggregation storage through the same scope and digest keys.
- **Surfaces off:** no SQL or Postgres-wire port, no development mode, no Playground. Cube has no route. Only the declared calling workloads of declaring applications reach its HTTP port, by network policy.

### 7a. Workload identity and the security context

- **Cube authenticates the calling workload, not a shared key.** There is no application-wide signing key.
- **The credential:** each request carries the caller's own projected ServiceAccount token, with audience `analytics-cube` and a lifetime of at most 10 minutes. The kubelet issues it; no workload holds a credential another can use.
- **One ServiceAccount per declared calling workload.** The platform gives each its own; no two workloads share one, so the ServiceAccount identifies the workload.
- **The check:** Cube's `checkAuth` verifies the token offline against the cluster's service-account issuer keys:
  - issuer, signature, audience `analytics-cube` and expiry;
  - the namespace and ServiceAccount, against the per-application registry;
  - the presence of the pod-bound claims Kubernetes issues.

  Anything else is refused.
- **Revocation is bounded, not immediate.** Offline verification doesn't learn that the bound pod has been deleted. Such a token stays acceptable until it expires, at most 10 minutes. This bounded window is accepted in exchange for not calling the API server on every query, and recorded as such.
- **The application comes from the token, never from the request.** The token's namespace and ServiceAccount identify the application. The security context can name a scope and a digest of that application only; a digest of another application is refused.
- **The context:**
  - the security context (scope and model digest) travels in the same request, and is accepted only with a valid workload token;
  - `queryRewrite` adds an equality filter on `<cube>.scope` for **every cube the query references**: in its measures, dimensions, filters, segments and time dimensions. A referenced cube without `scope` fails the query (admission already refuses such a model, §4a);
  - every query is recorded with the workload identity that made it.
- **What it binds:**
  - the context is bound to the authenticated workload that sent it;
  - a declared workload may be limited, in the declaration, to particular model sets;
  - a workload that isn't declared, or a token for another audience, another namespace or an expired one, is refused (fail closed).
- **What it doesn't bind:** whether a tenant or project is one the workload's caller may see is the application's authorization (Waypoint ADR-074), made before it calls Cube. The platform guarantees that only the declared workload can assert a context, and that the context it asserts is applied.
### 8. Operation

- **Pins:** dbt Core, `dbt-postgres` and Cube Core, open-source editions only, by digest, in the component inventory.
- **Resources: logical limits per application, compute limits per shared stack.**
  - **Per application:**
    - query concurrency, queue budget and query timeout (its Cube orchestrator);
    - its database connection budget and `statement_timeout` (its roles, §2);
    - its dbt Jobs' CPU and memory (each build is its own pod).
  - **Per shared stack:** CPU and memory of the Cube API instances, the refresh worker and the Cube Store pod; Cube Store's volume and I/O; and `analytics-cnpg`'s compute. Kubernetes enforces these per container and pod. It cannot enforce them per application inside a shared process.
  - **So an application's expensive queries still compete for the shared stack's CPU, memory and I/O within its logical limits.** The design promises logical isolation, not dedicated compute.
- **Observability:** dbt run and test results, model-set status and Cube health are exposed as metrics and logs through ADR-078.
- **Upgrades:** the platform's, without changing the artefact contract.

### 9. `kakt emu` first, with stated differences

- **The emulator runs the same pinned dbt and Cube,** the same platform Cube configuration, and the same reconciler package. It also creates the same `raw` schema, roles and contract checks.
- **Where it differs, which Waypoint must not test against:**
  - a single Postgres instance, with no replicas or backups;
  - no resource-limit enforcement;
  - network isolation by the emulator's own policy guard, not Cilium;
  - artefacts from the emulator's local registry, signed with the emulator's own key (§4a);
  - Postgres with trust authentication: role passwords are issued and used, but not enforced;
  - a platform clock the emulator can move forward, for landing time and retention, so retention is testable without waiting days. On clusters it is the database's clock;
  - one Cube API instance, and one Cube Store router and worker on local storage;
  - throughput and scale.

  Refresh bounds, the watermark, contract checks, failures and the security context are identical.

### Alternatives considered

- **Share `analytics-cnpg` with the lakehouse.** Rejected: rebuildable projections and authoritative facts need different durability, and the single-instance constraint of logical slots would bind analytics.
- **Analytics databases on `shared-cnpg` as ADR-120 databases.** Rejected: heavy transformation load beside every application's OLTP, and one role per database can't express ingest, transform and serve.
- **dbt v2.** Rejected for now: its Postgres adapter isn't mature, and the default distribution isn't open source. To be revisited when `dbt-oss` supports Postgres.
- **dbt 1.13.** Rejected until generally available: a production platform doesn't run a pre-release engine.
- **In-memory cache and queue.** Rejected: per process, lost on restart, and not a production topology.
- **One signing key per application, held by its calling workloads.** Rejected: every holder can assert any context, and Cube can't tell which workload did.
- **A platform signing service minting security contexts.** Not chosen: it would add a component on every request path. Workload identity binds the context to its sender without one.
- **A Cube stack per application** (revision 2). Superseded: four components per application, including a stateful Cube Store each, for isolation the shared stack provides by configuration. Not offered as an option.
- **Cube Store on the cluster's object store.** Rejected: S3 compatibility doesn't establish the strong consistency Cube Store requires.
- **An orchestrator per scope or digest.** Rejected: each would carry its own concurrency budget, so an application's limit would grow with its scopes.
- **TokenReview on every query.** Not chosen: it puts the API server on every query's path, to shorten a 10-minute window.
- **A stack per environment, or on the hub.** Rejected: it would move tenant data between clusters or through the hub (§1a).
- **A Crossplane composition instead of a controller.** Rejected: no per-model status, and no artefact verification or build orchestration.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Capability selection | The box's management values | Box owner | ArgoCD | All below | Day-1+ |
| A managed cluster's opt-in | `spec.analytics.enabled` on its `SpokePool` (the box's repository) | Box owner | Crossplane, Cluster API, capi2argo (label propagation); ArgoCD | The analytics ApplicationSet, universal-tenant | Day-1+ |
| Application declaration | The application's values | Application | ArgoCD (universal-tenant) | The analytics controller, Crossplane | Day-1+ |
| `analytics-cnpg` | Git (managed-cluster catalogue) | Platform | CNPG | Analytics databases | Day-1+ |
| Analytics database, roles, `raw` schema, partitions | `analytics-cnpg` | Platform | Crossplane (database, roles); analytics controller (schema, partitions, retention) | Ingestion workload, dbt, Cube | Day-1+ |
| Role passwords | OpenBao, the application's scope | Platform | hub-operator (generation), ESO (delivery) | Their holders | Day-1+ |
| Per-application artefact signing key (builder-workload form) | OpenBao transit engine, the application's scope | Platform | hub-operator (key and policy) | The declared builder workload (sign); the analytics controller (verify) | Day-1+ |
| Allowed builders, source-repository prefixes and the box's trust root | The box's repository; the box signing key in OpenBao where keyless signing is unavailable | Box owner, Platform | ArgoCD; hub-operator (the key) | Analytics controller | Day-1+ |
| Cube Store state (metastore, cache and queue; derived, disposable, not backed up) | A PersistentVolumeClaim in `platform-analytics`, on the cluster's block storage class | Platform (the claim's lifecycle, and its replacement after loss) | Kubernetes (the volume); Cube Store (its contents) | The cluster's Cube stack | Day-1+ |
| Artefacts | The application's OCI registry | Application | Application CI | Analytics controller | Day-1+ |
| `AnalyticsModelSet` | Kubernetes API, the application's namespace | Application | Analytics controller | Cube, the application | Day-1+ |
| Model-set schemas and builds | The application's analytics database | Platform | Analytics controller (dbt Jobs) | Cube | Day-1+ |
| Cube stack and its configuration, `platform-analytics` | Git (managed-cluster catalogue, gated by the capability) | Platform | ArgoCD | The declared calling workloads | Day-1+ |
| Cube's per-application registry | `platform-analytics` | Platform | Analytics controller | Cube | Day-1+ |
| Business meaning of models | The application | Application | Application | Its users | Day-1+ |

## Consequences

### Positive

- Applications get governed analytics without running dbt or Cube themselves, and without the lakehouse.
- Exactly one digest is served per query, and every result names the build it read.
- The raw schema, roles and partitions are generic, so any application can use them.

### Negative

- A new controller on every managed cluster that selects the capability.
- Each build copies the current schema before building, which costs storage and time in proportion to the data. Acceptable at the expected scale, and measured before it isn't.
- One Cube stack per opted-in managed cluster (API instances and one Cube Store pod with its volume) while it has at least one model set, whatever the number of applications.
- Any Cube Store failure makes the cluster's analytics serving unavailable until it recovers.
- Offline token checks leave a revocation window of up to 10 minutes.
- Applications on a cluster share the Cube process and Cube Store; their isolation is the platform's configuration, not separate processes.
- An application's analytics cover only its data on one cluster.
- No pre-aggregations until they are decided, so heavy queries run against Postgres.
- Applications must sign their artefacts and publish provenance from their CI; an unsigned artefact never runs.
- Applications share `analytics-cnpg`'s compute; the limits in §2 bound, but don't remove, a noisy neighbour.
- One more backed-up CNPG cluster per opted-in managed cluster.
- A cluster's operator must opt it in before an application placed there can declare analytics.

## Impact

- **ADR-118:** its projection cluster is renamed `lakehouse-projection-cnpg`, and `analytics-cnpg` is this capability's. Applied on the `adr118` branch when it resumes.
- **ADR-119:** `kakt emu` gains `capabilities.analytics` (§9).
- **ADR-120:** analytics databases are outside `databases[]`, and have three roles.
- **ADR-078:** dbt, model-set and Cube health are observed like any platform service.
- **The managed-cluster catalogue** (`analytics-cnpg`, `platform-analytics`, the controller and the Cube stack, gated by the box capability and the cluster's opt-in), **the SpokePool XRD and compositions** (`spec.analytics.enabled` and the cluster label), **universal-tenant** (the declaration and the ingest credential), **hub-operator** (credentials), **the component inventory and `kakt emu`.**

## References

- ADR-066, ADR-078, ADR-112, ADR-117, ADR-118, ADR-119, ADR-120, ADR-121
- Waypoint ADR-077
- dbt v2 and v1 support: `dbt-core/docs/roadmap/2026-06-announcing-v2.md`, `2026-12-once-and-future-dbt.md`
- Cube Core configuration: `cube/packages/cubejs-server-core/src/core/types.ts`, `OptsHandler.ts`; `cube/packages/cubejs-backend-shared/src/env.ts`
