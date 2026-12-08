# Request to the Kamarkat platform team: a managed analytics capability (dbt Core and Cube Core)

**From:** Waypoint (a Kamarkat consumer).
**Concerns:**
- A new capability, `capabilities.analytics`.
- Its integration with ADR-118 (the lakehouse), ADR-119 (`kakt emu`) and ADR-120 (an application declares its databases).

The platform team owns the ADR and the design.
**Date:** 2026-12-08.
**Waypoint decision this serves:** Waypoint ADR-077, *Business Analytics Models Are Generated From Business Authorities and Run on Kamarkat's Analytics Capability*.

## The problem

Waypoint needs business analytics for each customer business: metrics, entities, cohorts, funnels and retention over that business's own events. These feed its Builder charts, its agents and its experiment evidence.

**Why Waypoint won't build it, and why the platform has nothing to offer today**

- **An engine of Waypoint's own was rejected** as a custom design: an event ledger, a metric compiler and entity computation.
- **The widely adopted pair** is dbt Core for transformation and Cube Core for semantic serving.
- **Running them is platform work,** and Kamarkat offers nothing for it today:

| Need | Why the platform can't meet it today |
|---|---|
| A separate analytics database, with distinct ingestion, transformation and serving roles | ADR-120 gives each declared database exactly one role |
| An analytics Postgres separate from `shared-cnpg` | ADR-118's `analytics-cnpg` exists only while `capabilities.lakehouse` is on |
| dbt runs: building, testing and refreshing | No platform runtime or lifecycle for dbt projects |
| A semantic layer with tenant-scoped serving | No platform runtime for Cube, and no workload-scoped access to one |
| The same thing locally | `kakt emu` (ADR-119) has no analytics services |

**What stays outside the platform**

- Waypoint owns the business meaning and generates the models.
- The platform runs them **without interpreting their meaning**: it understands the artefact contract, dependencies, lifecycle and execution status, not what "revenue" or "customer" means.
- Any other Kamarkat application could use the same capability for its own models.

## What we ask for

### A1. `capabilities.analytics`, selectable per application, off by default

- It provisions the managed analytics runtime for each application that declares it: dbt Core, Cube Core and the analytics database.
- **Keep the lakehouse a distinct capability.** ADR-118 has its own storage, catalog, table-format and ingestion responsibilities.
- Through Trino, the analytics capability may later consume the lakehouse as a query backend. ADR-118 integrates with this capability; it is not absorbed into it.

### A2. One analytics database per application, on `analytics-cnpg`, with three roles

- **`analytics-cnpg` runs whenever an application declares `capabilities.analytics`,** not only with the lakehouse.
- **Each declaring application gets one analytics database, with three application-scoped roles:**

  | Role | Permissions | Held by |
  |---|---|---|
  | Ingestion writer | Insert into the application's raw schema (the landing table and its key registry); no update or delete | The application's one declared ingestion workload |
  | dbt transformer | Read the raw schema; create and manage the generated transformation schemas | The platform's dbt runs for that application only |
  | Cube reader | Read only the published analytical schemas | The application's Cube serving only |

- **Separation:**
  - Raw and transformed data are in distinct schemas.
  - No role reaches another application's database.
  - Cube never holds the transformer's or the ingestion role's credentials.
  - Credentials are held in OpenBao at the application's scope (ADR-117) and delivered only to their holders.
- **Retention of the raw schema** is declared by the application and applied by the platform. Waypoint's compiler refuses metric windows that would outlive it.
- **Global idempotency, independent of partitioning.**
  - The raw schema holds an unpartitioned **key registry** beside the landing table. Its primary key is the application's event identity: for Waypoint, the project, `source` and `id`, with a content digest.
  - The ingestion workload writes the registry row and the landing row in one transaction.
  - The platform may partition the landing table by time for retention. When retention drops landing rows, it removes their registry rows too, never one without the other.

### A3. Models published as OCI artefacts and reconciled from a resource

**The artefact.** An immutable OCI artefact addressed by digest. It contains:
- one dbt project;
- one or more Cube semantic models;
- a manifest naming each semantic model's id and digest, and the dbt project digest.

**The model-set resource.** It is namespaced in the application's namespace. We propose the name `AnalyticsModelSet`; the name is the platform's to confirm, but the semantics below are required.
- **One resource per artefact.** It represents a release's entire analytics artefact, never a single logical model.
- It references the artefact digest, the refresh schedule and the semantic models to serve.
- It owns the dbt build and every Cube model in the artefact.

**The lifecycle:**
1. The application publishes the artefact.
2. The resource references its digest.
3. The platform validates the artefact's contract.
4. dbt builds the project. Every test must pass.
5. Cube loads the semantic models of exactly that digest. `repositoryFactory` serves the digest the resource selects, never a mutable directory or a moving branch.
6. The resource becomes **Ready** only when the dbt project and every declared Cube model are ready.

**Status and failure:**
- Status reports readiness for the dbt project and for each logical model, by model id.
- It names each failure: a contract violation, a failed model, a failed test or a Cube load error.
- Every failure is hard. Nothing partial is served.

**Removal.** Deleting the resource stops Cube from serving that digest and drops its generated schemas.

**Several at once.** An application may hold several model-set resources at the same time, for example the active release and the one being prepared. They never share physical objects.

### A4. Refresh and the ingestion watermark

- **Refresh.** The platform runs incremental dbt builds on each resource's declared schedule.
- **The watermark.**
  - Each successful build records an **ingestion watermark:** a point in the raw landing data such that every row committed before it is included in the build, and no row after it is.
  - It is about ingestion only. Event-time closure, meaning when no more on-time events can arrive for a window, is the application's to evaluate, not the platform's.
  - It must be exact. A time-based approximation isn't enough, because Waypoint records experiment evidence against it.
- **Tying a result to its build.** A Cube query result must be traceable to the watermark of the build it read, even when a build completes during the query.

### A5. Query access and tenant enforcement in Cube

**Who may call Cube**

- Cube is reachable in-cluster only, from the application's declared calling workloads.
- **Identity:**
  - Prefer workload-scoped identity with short-lived credentials.
  - If Cube needs a static credential in the chosen deployment, hold it in OpenBao, scoped to the declared workload.
  - An application with several independent calling workloads gets one identity per workload.

**The security context**

- Each request carries a security context signed by the calling application. For Waypoint it holds the tenant, the project and the model digest.
- Cube validates the signature.
- `queryRewrite` derives the scope only from the validated context and applies it to every query. It **fails closed** when the context is missing, unsigned or invalid.

**The same boundary covers**

- scheduled pre-aggregation refreshes, through `scheduledRefreshContexts`, which are part of the design, not an operational convenience;
- pre-aggregation selection;
- query and pre-aggregation cache isolation, keyed by scope and model digest.

**Disabled**

Cube's SQL API, built-in MCP endpoint, Playground and every UI surface stay disabled. The application remains the customer-facing governed entry point.

### A6. Operated as a platform capability

- **Versions:** dbt Core, its Postgres adapter and Cube Core are pinned, open-source editions only.
- **Resources:** resource limits per application, for dbt runs and for Cube.
- **Observability:** dbt run and test results, and Cube query and refresh health, flow through `capabilities.observability` (ADR-078) like any platform service.
- **Upgrades:** handled by the platform, without changing the artefact contract.

### A7. The same capability under `kakt emu`

- The capability runs under `kakt emu` (ADR-119) with the same pinned versions and the same deployment contracts as the spoke: dbt as a Python job, Cube as a Node service, and the analytics Postgres.
- Waypoint can't depend on the capability until it runs locally.

## What Waypoint will do

- **Declare** `capabilities.analytics`.
- **Generate** one artefact per Business Release: one dbt project, and one Cube model per analytics model the business declares. Waypoint publishes it, and applies its one model-set resource in its activation's prepare step. Activation waits for Ready.
- **Land facts** into the raw schema from **one** workload only: the outbox relay in waypoint-sdk, which holds the ingestion role.
  - Waypoint's own facts and customers' business events both go through Waypoint's transactional outbox.
  - Nothing writes to the analytics database beside a Waypoint operational write and implies atomicity.
- **Call Cube** only from `work-apps/business-data`, after its own Authorizer admits the caller. It signs the security context per call.
- **Record evidence** in Waypoint's own database: each closed window's result, with the model digests and the watermark.
- **Remove** a non-active release's model-set resource after its queries have drained.
- **Keep tenant and project keys through every generated transformation and pre-aggregation.** A Business Release belongs to one project, its staging reads only that project's rows, and no generated model aggregates across projects.

## Not in this request

- **A general-purpose ingestion framework** (dlt, OLake or similar). External-source ingestion and backfill are a separate decision.
- **Customer-written dbt projects.** Their execution isolation is a later design.
- **Changes to ADR-118's lakehouse**, beyond how it later integrates as a backend (A1).
- **Grafana or any BI tool as a surface for customer business data.**

## Acceptance

The Kamarkat team runs these, then Waypoint confirms:

1. **Capability.** An application declaring `capabilities.analytics` gets its analytics database on `analytics-cnpg` and the three roles, with the lakehouse off.
   - Each role is refused everything outside its permissions:
     - the ingestion writer can't update, delete or read transformed schemas;
     - the transformer can't reach another application's database;
     - the Cube reader can't read the raw schema.
2. **Lifecycle.** A sample artefact reaches Ready.
   - An artefact with a failing dbt test never reaches Ready, and its status names the test.
   - A tampered digest is refused.
3. **Exact revision.** With two model-set resources Ready, each query is served by the digest its security context names, and by no other.
4. **Tenant enforcement:**
   - a request without a valid signed context is refused;
   - a valid context for scope A never returns scope B's rows, through a direct query, a pre-aggregation or a cache;
   - a scheduled refresh for one scope builds only that scope's data.
5. **Watermark.** Rows landed after a build's watermark are absent from that build's results and present after the next build. The result names the watermark it read.
6. **Surfaces off.** The SQL API, MCP, Playground and UIs are unreachable.
7. **Local.** Items 1 to 5 pass under `kakt emu` with the same pinned versions.
8. **Generic.** The sample artefact comes from a repository other than Waypoint, and no Waypoint name appears in the capability.

## Questions for the platform team

1. **The model-set resource.** Do you accept the name `AnalyticsModelSet`, and what is its schema? Its semantics (one resource per artefact, with per-model status) are required (A3).
2. **The watermark mechanism (A4).**
   - One option is a transaction-id watermark on the raw schema: a `pg_current_xact_id()` column with `pg_snapshot_xmin` as the bound. Is that acceptable?
   - How is a result tied to its build?
3. **The raw schema's tables.** Who creates them, including the key registry: the platform from a declared table contract, or the application through a migration role? Who applies partitioning and retention?
4. **Cube.** One Cube deployment per application, or a shared deployment keyed by application? Which short-lived credential mechanism fits Cube's `checkAuth`?
5. **Refresh.** What is the minimum and maximum refresh schedule, and is there an on-demand build for activation?
6. **`analytics-cnpg`.** Is it shared between `capabilities.analytics` and `capabilities.lakehouse` when both are on, and is it still a single instance?
7. **The ADR.** Is this a new Kamarkat ADR, and how does it amend ADR-118, ADR-119 and ADR-120?
