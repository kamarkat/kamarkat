# ADR-118: The Spoke Runs a Governed Iceberg Lakehouse

**Date:** 2026-11-30
**Status:** Accepted (2026-12-04). Revision 3 agrees with every requirement Waypoint ADR-070 (revision 8, Accepted 2026-12-04) places on it (ADR-070 *Impact*); a later change to ADR-070 that changes those requirements amends this ADR. Revision 3 was amended to match ADR-070 revision 6. The amendments add:
- the `tenants` root namespace;
- two application principals, with no grant management on the root, and baseline grants only at platform-owned ancestors;
- Lakekeeper Managed Access disabled for the application's hierarchy;
- the executor operation policy;
- durable Trino query-event records carrying the client trace token;
- maintenance identity and snapshot-retention minimum.)
**Amended by:** ADR-120 (2026-12-07): an application may declare several databases, so its data declaration names the source database by its `databases` key, and "the application's source database" throughout means that declared database. Every tenant database revokes `CONNECT` from `PUBLIC`, which the database-scope rule in §5 depends on.
**Exception granted (2026-12-04):** §3 (the lakehouse reconciliation is a bounded exception to the preference for continuously reconciling controllers over jobs), withdrawn when a production-ready Lakekeeper controller exists
**Amended:** 2026-12-04 on acceptance: §11 is proven on `kakt local`, because the persistent RE test box was deleted (2026-12-03); object-storage specifics are proven on the first cloud spoke before data is enabled there. Local development uses ADR-119's `capabilities.lakehouse`.
**Relates to:** ADR-014 (platform-owned stateful infrastructure), ADR-039 (ownership model), ADR-043 (authority model), ADR-115 (cluster acceptance), ADR-117 (OpenBao); Waypoint ADR-070 (the business ontology defines governed data products)

## Architecture at a glance

```
 GIT: spoke-catalog (the only desired state) ───────────────────────────────────────────────────────
   components (pinned) · one data declaration per data-enabled app · static Trino catalog + OPA map
          │ ArgoCD, CNPG                                │ lakehouse reconciliation (§3, bounded exception)
          │                                             │ Lease-locked · idempotent · never deletes
          ▼                                             ▼ Project · Warehouse · _raw · tenants · grants · OLake slot
 SPOKE (private; nothing exposed through the gateway) ──────────────────────────────────────────────

 ┌──────────────────────────────┐   CNPG Publication          ┌──────────────────────────────┐
 │ shared-cnpg  PG 18.6         │   approved tables+columns   │ analytics-cnpg  PG 18.6      │
 │  app source database         │   insert/update/delete only │  projection database         │
 │   operational tables         │   no TRUNCATE · reclaim:del │   reviewed columns only      │
 │   lineage · quality · events │ ──────────────────────────▶ │   written only by the        │
 │  wal_level=logical           │   CNPG Subscription         │   subscription; rebuildable  │
 │  slot WAL cap 10 GB          │   (its slot lives here)     │  OLake slot (owned by §3)    │
 └──────────────────────────────┘                             └──────────────┬───────────────┘
        ✕ no credential or route from OLake                                   │ pgoutput CDC
                                                                              ▼
 ┌─────────────────────────────────────────────────────────┐    ┌──────────────────────────────┐
 │ Lakekeeper 0.15.1 (Iceberg REST)  +  OpenFGA 1.14.x     │ ◀─ │ OLake Go 1.2.2 worker        │
 │  Project = one tenant app · Warehouse = one tenant app  │    │  `create` on _raw only       │
 │   _raw      raw tables          (OLake owns)            │    └──────────────────────────────┘
 │   tenants   curated namespaces  (app reconciler owns    │
 │             only what it creates)                       │
 │  Managed Access off beneath tenants (owners grant)      │
 │  admin credential: lakehouse reconciliation only        │
 └───────────────▲─────────────────────────────────────────┘
                 │ Iceberg REST                                Hetzner Object Storage
 ┌───────────────┴─────────────────────────────────────────┐   spoke bucket · ONE shared key
 │ Trino 484                                               │   prefix per warehouse (a
 │  one static catalog per app · not a trusted engine      │   convention, not isolation)
 │  OPA: Lakekeeper bridge policies + platform policy      │ ──────────────▶ Parquet / metadata
 │       (no procedures/functions; executor ops limited)   │
 │  limits: ceilings · session values · resource groups    │
 │  OpenLineage listener ──▶ Alloy ──▶ Loki (observed)     │
 │  query events (id · user · trace token) ──▶ durable     │
 └───────────────▲─────────────────────────────────────────┘
                 │ only data-enabled app backends:
                 │ reconciler · transformation executor · impersonated oidc~<sub>
 ┌───────────────┴─────────────────────────────────────────┐
 │ Application backend (Waypoint, ADR-070)                 │   agents, users and generated apps
 └─────────────────────────────────────────────────────────┘   never reach Trino or Lakekeeper

 OpenBao ─ platform scope: Lakekeeper admin · Trino catalog · OPA bridge · replication · OLake
         └ app scope: reconciler · executor                         (delivered by ESO)
 Maintenance jobs (own identity): optimize · expire_snapshots (≥ platform minimum) · orphans
```

## Context

Waypoint ADR-070 defines the business meaning of analytical data: the data sources, products, assets, pipelines, metrics and contracts a business declares in its Business Definition. Agents use that meaning to discover, query and trace business data through governed tools. Running the storage, catalog, query engine and ingestion beneath it is platform infrastructure (ADR-014). Agents and tenant applications consume it and never operate it.

What the platform has today:

- **Tenant databases:**
  - Every tenant database on a spoke is a `Database` in one CNPG cluster, `shared-cnpg`: PostgreSQL 18.6, one instance, a 100 Gi volume, `max_wal_size` 4 GB. Applications connect through its pooler.
  - CNPG is 1.30.1. Its `Publication` and `Subscription` resources reconcile publications (table and column lists, `WITH` parameters) and subscriptions.
  - Their reclaim policies are `retain` by default: deleting the resource leaves the PostgreSQL object in place.
  - CNPG declares no logical replication slot other than a subscription's own.
- **A tenant** is one `AINativeSaaS` claim, reconciled from the hub. Waypoint is one tenant application. Its own tenants and projects are rows in its single database.
- **Object storage:**
  - Each spoke has one Hetzner Object Storage key and bucket. The key is stored in OpenBao at `spokes/<spoke>/platform` and delivered by ESO (ADR-117).
  - Hetzner documents access keys and bucket policies, but no STS.
- **Identity and observability:** Zitadel is the OIDC provider. VictoriaMetrics, kube-state-metrics, Loki and Grafana Alloy run on every spoke.
- **Lakekeeper reconcilers:**
  - Lakekeeper's Terraform provider is marked preview and its Kubernetes operator work in progress.
  - Crossplane `provider-http` stores HTTP responses verbatim in status unless each value is masked.
  - No production-ready declarative reconciler exists for Lakekeeper resources.
- **Trino 484:** dynamic catalog management is experimental.
- **The Lakekeeper OPA bridge** maps each Trino catalog to a warehouse through static policy configuration.
- **OLake Go** requires its publication and replication slot to exist before it starts.

The platform has no Iceberg catalog, SQL query engine or change-data-capture worker.

## Decision

**Each spoke runs one governed Apache Iceberg lakehouse, shared by the tenant applications it hosts. Every per-application lakehouse resource is fixed, platform-owned and declared in Git.**

The lakehouse is:

- a Lakekeeper catalog;
- a Trino query engine with Lakekeeper's OPA bridge policies;
- OLake Go CDC workers reading a separate, rebuildable projection cluster.

### 1. Components and pins

| Component | Pin | Responsibility |
|---|---|---|
| Lakekeeper OSS | 0.15.1 | Iceberg REST Catalog; projects, warehouses, roles, permissions; audit log |
| OpenFGA | Exact 1.14.x release, verified with Lakekeeper 0.15.1 (minimum 1.11) | Lakekeeper's authorization store |
| Trino | 484 | SQL queries, transformations and Iceberg maintenance, through the Iceberg connector |
| OPA, with the Lakekeeper OPA bridge policies | OPA verified with the bridge; policies from Lakekeeper 0.15.1's `authz/opa-bridge/policies` | Enforces Lakekeeper permissions on every Trino query |
| OLake Go | 1.2.2 | PostgreSQL CDC into Iceberg, using `pgoutput` |
| `analytics-cnpg` | CNPG 1.30.1, PostgreSQL 18.6, one instance | Rebuildable projection databases |

- **Deployment:**
  - Every component is deployed once per spoke through `spoke-catalog`, on worker nodes (ADR-014).
  - There is no deployment per tenant.
  - The bridge is a policy bundle that OPA loads. The new standalone services are OpenFGA, OPA and `analytics-cnpg`.
- **Not deployed:** Lakekeeper+, OLake's UI and control plane, Marquez, DataHub and OpenMetadata.
- **Pinning:**
  - Each image is pinned by immutable digest and each chart by exact version.
  - OpenFGA runs with `OPENFGA_MAX_TUPLES_PER_WRITE` of at least 100.
  - OPA bridge policies are deployed with the Lakekeeper release they come from.
- **Metadata:** Lakekeeper and OpenFGA each keep their metadata in their own `shared-cnpg` database, owned by its own role and covered by CNPG's backups.
- **Network:**
  - Lakekeeper, Trino, OPA, OpenFGA and `analytics-cnpg` are private to the spoke. Nothing is exposed through the spoke gateway.
  - Only the backend workloads of data-enabled tenant applications can reach Trino and Lakekeeper.
  - OLake workers reach only `analytics-cnpg`, Lakekeeper and object storage.
  - Generated applications reach none of them.

### 2. Fixed resources per data-enabled tenant application

Enabling data for a tenant application is a reviewed change to `spoke-catalog`. It declares the application's **data declaration**:

| Resource | Identity | Reconciled by |
|---|---|---|
| Lakekeeper Project | The application's stable tenant id | The lakehouse reconciliation (§3) |
| Lakekeeper Warehouse and storage profile | One per application; its own prefix in the spoke bucket | §3 |
| Root namespaces | `_raw` (OLake's) and `tenants` (the application's curated data) | §3 |
| Lakekeeper principals and their baseline grants (§6) | The application's reconciler and transformation executor; its OLake principal | §3 |
| Trino catalog | One static catalog per warehouse, named from the application's stable id | Trino's static catalog configuration, rendered by ArgoCD |
| OPA mapping from catalog to warehouse | One entry per catalog | The bridge policy configuration, rendered by ArgoCD |
| Publication, subscription, projection database (§5) | One each per application | CNPG |
| OLake's logical slot on the projection (§5) | One per projection database | §3 |
| OLake worker | One per projection database | ArgoCD |

- **No runtime provisioning:** applications request no lakehouse resource at runtime. There are no per-project claims, no dynamic Trino catalogs and no per-project OPA mappings.
- **The cost:** enabling another application requires a rolling Trino restart. That is accepted, because it is rare.
- **How Trino gets secrets:** catalog secrets reach Trino as ESO-delivered environment variables, which the catalog configuration references by name. Secret values never appear in SQL, query history or rendered configuration.
- **Naming:**
  - Catalog and warehouse names come from stable identifiers, never display names.
  - A name collision fails validation of the `spoke-catalog` change.
- **Inside a warehouse:**
  - The application organises its curated data as nested Iceberg namespaces under `tenants`, using Trino's nested-namespace support.
  - Waypoint's layout is tenant, project, domain, layer (ADR-070).
  - The platform creates only `_raw` and `tenants`.
- **Iceberg table policy:**
  - Format version 2; Parquet data files; hidden partitioning.
  - Format version 3 is not adopted until both Trino and OLake are verified with it.

### 3. The lakehouse reconciliation: a bounded exception

- **Why an exception is needed:**
  - No production-ready controller exists for Lakekeeper resources. CNPG does not declare OLake's slot.
  - These resources are reconciled by a platform job, the **lakehouse reconciliation**.
  - It is not an established, continuously reconciling controller, and this ADR does not claim it complies with the preference for one. It is an explicit exception, limited to the resources in this section, and it is withdrawn when a production-ready Lakekeeper controller exists.
- **One desired state, one implementation:**
  - The desired state is the data declarations in `spoke-catalog`.
  - One idempotent implementation runs both as an ArgoCD sync hook and as a scheduled run.
  - Each run reads current state, computes the difference, and applies only that.
- **What it reconciles:**
  - the Project, Warehouse and storage profile;
  - the `_raw` namespace;
  - the principals' grants and the warehouse status;
  - OLake's logical slot on `analytics-cnpg`.
- **Concurrency:** every run first acquires one Kubernetes `Lease` per spoke. A run that cannot acquire it exits without changes, so the sync hook and the scheduled run never mutate together.
- **Failure handling:**
  - Retries use the Job's exponential backoff, within a fixed limit.
  - A failed sync-hook run fails the ArgoCD sync.
  - Run failures, and drift found by any run, are alerted through kube-state-metrics and VictoriaMetrics.
- **Drift:** the scheduled run repairs drift in what it declares, and reports each repair. Objects it did not declare are reported, never changed.
- **It never deletes data or its containers:**
  - It creates, updates and deactivates. It never deletes a Project, Warehouse, storage prefix or table.
  - Deletion happens only under an explicit purge declaration (§10).
- **Secret redaction:**
  - Credentials are read from mounted files, never from arguments or the environment of a logged process.
  - It logs object identities and the differences it applies, never request or response bodies.
  - Nothing it writes to Job output, Kubernetes status or ArgoCD operation output contains a credential.
- **Credential:** it holds the only Lakekeeper administration credential (OpenBao, platform scope) and the `analytics-cnpg` credential for slot management.

### 4. Ownership of tables

| Layer | Table | Owner and writer |
|---|---|---|
| PostgreSQL, source database on `shared-cnpg` | The application's operational tables, and its lineage, quality and (Phase 2) event tables | The application |
| PostgreSQL, projection on `analytics-cnpg` | Copies of the approved tables and columns | The subscription. No other writer |
| Iceberg, `_raw` namespace | Raw tables, including `_raw.lineage_events` and `_raw.quality_results` | OLake. It creates and evolves their schemas |
| Iceberg, curated namespaces | Curated tables and views | The application's reconciler and transformations (ADR-070) |

No two reconcilers own the same table.

### 5. Ingestion from a rebuildable projection

**The projection**

- `analytics-cnpg` is a separate CNPG cluster per spoke. Each data-enabled application has one projection database on it.
- **Schema:** the projection's schema is owned by the application's migrations (for Waypoint, ADR-070). It holds only the reviewed column allowlist of the approved tables, plus their replica-identity columns.
- **Nothing writes to it except the subscription.** All authoritative records, including the application's lineage, quality and event records, live in the source database, which CNPG backs up. The projection can therefore always be rebuilt from the source.

**How it is fed**

- **The publication:**
  - A CNPG `Publication` on the source lists exactly the approved tables and columns.
  - It publishes insert, update and delete only, never truncate, and publishes partitioned tables through their root.
  - Its reclaim policy is `delete`.
- **The subscription:**
  - A CNPG `Subscription` on `analytics-cnpg` applies the changes. Its reclaim policy is `delete`, so removing it drops the subscription and its slot on `shared-cnpg`.
  - PostgreSQL's initial table synchronisation copies only the published columns, so the initial copy and the ongoing changes are both restricted.
- **Replica identity:** each approved table keeps a primary key as its replica identity.

**The two replication identities**

`REPLICATION` is a role attribute, not a database-scoped privilege. Database scope is enforced separately, by `CONNECT` grants and by `pg_hba` rules.

| Identity | Cluster | Attributes and privileges | Database scope |
|---|---|---|---|
| Source subscription credential | `shared-cnpg` | `LOGIN`, `REPLICATION`; `CONNECT` on the application's source database; `SELECT` on the published tables, for the initial synchronisation | `pg_hba`: allowed only for the source database, from `analytics-cnpg`; rejected for every other database, ahead of the cluster's general rules |
| OLake credential | `analytics-cnpg` | `LOGIN`, `REPLICATION`; `CONNECT` on its projection database; `SELECT` on the projection tables | `pg_hba`: allowed only for its projection database, from its OLake worker; rejected for every other database |

- **Who holds each credential:**
  - The source subscription credential is generated into OpenBao at the platform scope and delivered only to `analytics-cnpg`.
  - The OLake credential is delivered only to its worker.
  - No agent, application user or application workload receives either. OLake never receives the source credential, and has no network route to `shared-cnpg`.
- **Residual risk:**
  - A compromised source subscription credential can decode every change in its source database, whatever the publication allows.
  - The publication is therefore not a security boundary against compromise of that credential. It is trusted platform infrastructure, and the source database is its blast radius.
  - If the threat model requires that this credential be technically unable to decode non-allowlisted columns, this design does not meet it.

**OLake's slot**

- **Owner:** the lakehouse reconciliation (§3) creates OLake's logical slot (`pgoutput`) on the projection database, and the projection's publication for OLake, before the worker is declared ready.
- **Start-up check:** the worker's start-up checks that both exist and refuses to start otherwise. It checks only; it never creates either.
- **Removal:** after the worker has stopped, the reconciliation drops the slot (§10).
- **Invalidation:**
  - A slot invalidated by `max_slot_wal_keep_size` is detected by the reconciliation.
  - The reconciliation stops the worker, recreates the slot and clears OLake's state. OLake then runs a new full load into its raw tables.
- **Failover:**
  - `analytics-cnpg` runs one instance, because the projection is rebuildable.
  - Losing it means rebuilding: recreate the database, let the subscription resynchronise, recreate OLake's slot, and reload.
  - A multi-instance `analytics-cnpg` requires PostgreSQL failover slots to be verified first, and is not part of this ADR.

### 6. Identity and authorization

- **The authorization identity:** the authorization identity of a user's query is the user's verified Zitadel subject. Lakekeeper knows it as `oidc~<sub>`, and the bridge checks it as the Trino user.
- **Impersonation:**
  - The application's backend authenticates to Trino with its own Zitadel machine identity, and impersonates the user.
  - Trino's impersonation rules let only data-enabled application backends impersonate, and only `oidc~` subjects.
  - The backend derives the impersonated subject from the token it has verified, never from an agent, a browser, a header or a tool argument.
- **The permission contract:**

  | Principal | Granted | Never granted |
  |---|---|---|
  | Application **reconciler** (its reconciliation workload only) | `role_creator` on its Project. `create` on `tenants`, not on the Warehouse. It owns what it creates, and manages grants only on those objects. `describe` on `_raw` | `manage_grants` on the `tenants` root or the Warehouse; reading data; creating or changing anything under `_raw`; ownership of the Project or Warehouse; `project_admin`, `security_admin`, server `admin` or `operator`; Project or Warehouse creation; storage profile or credential management; engine credentials; any other Project or Warehouse |
  | Application **transformation executor** (its transformation workload only) | `select` on `_raw` and on `tenants`. Write and staging grants under `tenants` are made by the reconciler (ADR-070) | Any management API credential; role or grant management; any write outside `tenants` |
  | OLake principal | `create` on `_raw` (it owns the raw tables it creates) | Any access outside `_raw` |
  | Users (`oidc~<sub>`) | Only through roles the application assigns (ADR-070) | Any grant on `_raw` |

- **Grant rules:**
  - `create` permits creation beneath the object it is granted on, and is inherited downward, but never permits reading objects another principal created.
  - Granting the reconciler `create` on `tenants` instead of the Warehouse keeps `_raw` outside its reach by permission, not by convention.
  - The executor reads raw tables only through its explicit `select` on `_raw`.
  - Both application principals are separate Zitadel machine identities, delivered to separate workloads of the application's trusted backend. Neither is ever available to agents, users or generated applications.
  - These baseline grants belong to the platform, and the application's own grant reconciliation never changes them.
  - **Baseline grants sit only on platform-owned objects:** the Project, the Warehouse, `_raw` and the `tenants` root. The application's reconciler owns nothing there and holds no `manage_grants` there, so Lakekeeper itself keeps them in place. Grants the reconciler makes on objects it owns, including the executor's write and staging grants, are the application's responsibility (ADR-070 §9).
  - The maintenance identity's grants are made at the Warehouse.
  - **Ownership confers data access.** The reconciler owns the namespaces, tables and views it creates beneath `tenants`, and therefore holds every right on them, including reading and modifying their data. ADR-070 §9 accepts this; it never extends to `_raw`.
  - **Managed Access is disabled** on each data-enabled application's Warehouse and on every namespace beneath `tenants`, because the application's grant reconciliation relies on owners managing grants. The lakehouse reconciliation (§3) declares and checks this setting.
- **Enforcement:**
  - Lakekeeper permissions are the authority. The bridge enforces them on every Trino query.
  - Iceberg provides no row-level or column-level control. Rows are separated by curated namespaces (ADR-070), and sensitive data by separate products.
- **Technical credentials:**
  - Trino's catalog credential and the bridge's credential are separate Zitadel clients, stored in OpenBao and delivered by ESO.
  - The bridge's credential is held only by OPA.
  - Neither is a trusted engine.
- **View security:**
  - Trino is not registered as a Lakekeeper trusted engine, so Lakekeeper refuses `SECURITY DEFINER` views.
  - Every view is `SECURITY INVOKER` and is checked as the caller.
- **File import:** `iceberg.add-files-procedure.enabled` and `iceberg.register-table-procedure.enabled` stay false.
- **Procedures and functions:**
  - Trino runs without function-storage or language-function plugins.
  - A platform OPA policy, deployed beside the bridge policies, refuses procedures, table procedures, table functions and function creation to application principals.
  - The same policy limits the transformation executor to three things (ADR-070 §9):
    - creating, writing and dropping tables in `_staging` namespaces;
    - `CREATE OR REPLACE TABLE … AS SELECT`, `MERGE` and `DELETE` on curated tables;
    - reads.
  - It refuses the executor schema, property, partitioning and namespace changes, renames and views.
  - Only the executor may write curated tables.

### 7. Query limits

| Limit | Mechanism |
|---|---|
| Per-query execution time, run time and physical scan | Cluster ceilings (`query.max-execution-time`, `query.max-run-time`, `query.max-scan-physical-bytes`). The application backend sets lower session values per call |
| Result size | Cluster ceiling `query.max-output-data-size`. Row limits are enforced by the application's query handler |
| Concurrency and queueing, per user and per project | Trino resource groups, selected by the user and by client tags set only by the application backend |
| Physical-scan quota per project over a period | Resource-group scan quotas |
| Shared capacity | A fixed worker count per spoke, with resource requests and limits. Scaling follows measured demand |

- **No caller overrides:** session properties and client tags are set only by the trusted backend; agents and users cannot set them. Resource-group selection rejects queries that carry no project tag.
- **No result cache** is part of this design. Trino's metadata caching and Lakekeeper's catalog caching are used.

### 8. Lineage, quality and maintenance

- **Observed lineage:**
  - Trino's OpenLineage event listener writes table-level events to its console.
  - Alloy ships them to Loki as the platform's observed lineage.
  - It is not the authoritative store of tenant lineage.
- **Query-event records:**
  - Trino's event listener records every query's creation and completion: query id, Trino user, client trace token, final state and error.
  - Records are delivered at least once to a durable platform store, and retained longer than the application's operation resolution window.
  - Applications use them to recover a query id by the trace token they set, when the client never received it (ADR-070 §10). An absent record is never treated as proof that no query ran.
  - The listener plugin and store are pinned in implementation, and acceptance proves the delivery and retention.
- **Tenant lineage and quality:**
  - These records are written by the application into its own source database (§4).
  - They are published with the approved tables and arrive through the projection as `_raw.lineage_events` and `_raw.quality_results`.
  - Nothing writes them through Trino, so they cause no lineage loop.
- **Maintenance:**
  - It runs as platform-managed scheduled jobs using Trino's Iceberg procedures: `optimize`, `optimize_manifests`, `expire_snapshots`, `remove_orphan_files`.
  - The jobs run under their own maintenance identity. Its commits are recognisable by `trino_user` in the snapshot summary, so the application can attribute every commit (ADR-070 §10).
  - Snapshot retention comes from each asset's contract (ADR-070), bounded below by a platform minimum.
  - The platform minimum exceeds the application's declared operation resolution window plus an investigation margin. Every snapshot an application's recovery inspects was committed after its commit intent (ADR-070 §10), so none of them expires before the operation is resolved or escalated.
  - Trino 484 has no statement that creates an Iceberg tag, and `expire_snapshots` has no per-snapshot exclusion. No per-operation snapshot protection is provided, and the application's recovery does not depend on one.
  - The minimum maintenance and retention needed to operate safely is part of Phase 1.

### 9. Capacity

Capacity is planned per data-enabled application, not per project inside an application. The values are initial; the acceptance capacity test confirms them and records the measured figures.

| Item | Per data-enabled application | Initial limit per spoke |
|---|---|---|
| Logical slots and WAL senders on `shared-cnpg` | 1 (its subscription) | `max_replication_slots` and `max_wal_senders`: the cluster's physical slots, plus 2 per enabled application, plus 2 spare |
| Retained WAL per slot on `shared-cnpg` | Bounded by `max_slot_wal_keep_size` of 10 GB | At most 2 data-enabled applications per spoke until measured |
| Logical slots on `analytics-cnpg` | 1 (OLake) | Same rule, with the same WAL bound |
| OLake workers | 1 | Bounded requests and limits; one replica |

- **Costs on `shared-cnpg`:** `wal_level=logical` there means a restart, more WAL for every tenant, and slots that retain WAL when a subscriber stalls.
- **Bounded WAL:** `max_slot_wal_keep_size` keeps a stalled slot from filling a volume. An invalidated subscription slot is recovered by resynchronising the subscription; an invalidated OLake slot as in §5.
- **Alerts** through VictoriaMetrics:
  - replication lag over 15 minutes;
  - retained WAL over 50% of the slot limit;
  - any inactive or invalidated slot;
  - an OLake worker that is not running.

### 10. Lifecycle

Removing a source is two `spoke-catalog` changes:

1. **Retiring the source:**
   - the OLake worker is removed;
   - after it has stopped, the reconciliation drops OLake's slot and publication on `analytics-cnpg`;
   - the `Subscription` is removed and, with reclaim policy `delete`, drops its subscription and its slot on `shared-cnpg`;
   - the `Publication` is removed and, with reclaim policy `delete`, drops the publication;
   - the replication roles are removed.
   - Alerts confirm that no slot retains WAL.
2. **Removing the declaration** after the first change has completed.

Other lifecycle rules:

- **Deactivating an application's data capability:**
  - The reconciliation sets the warehouse inactive and keeps it protected.
  - It keeps the Project, Warehouse and storage prefix.
  - It revokes the reconciler's and the executor's grants.
  - The Trino catalog and OPA mapping are removed after Trino has drained active queries.
  - A deactivated declaration stays in `spoke-catalog`, so the reconciliation never reads the removed catalog or mapping as a request to delete Lakekeeper resources.
- **Purging:**
  - A separate `spoke-catalog` change declares the purge of a deactivated warehouse.
  - Only then are its tables, warehouse, storage prefix and Project deleted, in that order.
  - Purge is the only path to deletion.
- **Dropped tables** follow Lakekeeper's soft deletion and are purged only after its window.

### 11. Acceptance

Acceptance is proven on a `kakt local` cluster at the pinned versions, against an S3-compatible object store. Before data is enabled on the first cloud spoke, items 1, 4, 11 and 13 are proven again there against Hetzner Object Storage, together with the storage profile and its credential handling:

1. A static catalog and its OPA mapping are created, survive a Trino restart, and are removed with active queries drained. Nested namespaces work through Lakekeeper.
2. **The lakehouse reconciliation:**
   - re-running it changes nothing;
   - a concurrent run waits on the `Lease` and changes nothing;
   - injected drift is repaired and reported;
   - deactivation keeps the Project, Warehouse and prefix;
   - no credential appears in its logs, Job output, status or ArgoCD output.
3. **Connection scope:**
   - neither replication identity can connect to a database other than its own;
   - the subscription's initial synchronisation succeeds with only `SELECT` on the published tables;
   - OLake cannot reach `shared-cnpg`.
4. The projection's initial copy, and CDC after it, contain only the reviewed columns. Inserts, updates and deletes replicate, and truncate is not published.
5. OLake refuses to start without its slot and publication. Retiring a source leaves no subscription, publication or slot, and no retained WAL.
6. The source replication credential is unavailable to applications, agents and OLake.
7. **Raw access:**
   - the transformation executor can read OLake's raw tables; users and agents cannot;
   - the reconciler cannot create or change anything under `_raw`.
8. **The reconciler:**
   - it can create, evolve and grant its own namespaces, tables and views under `tenants`, and assign members to roles it created;
   - it can define views over `_raw` with only `describe`;
   - it cannot create a Project or Warehouse, change storage, act on another Project or Warehouse, or gain `project_admin` or `security_admin`;
   - application principals are refused procedures, table procedures, table functions and function creation;
   - the reconciler cannot change grants on the `tenants` root or the Warehouse;
   - the executor is refused everything outside its operation policy;
   - maintenance commits carry the maintenance identity in `trino_user`;
   - Managed Access is off for the Warehouse and beneath `tenants`, and the reconciler manages grants on objects it owns;
   - the reconciler cannot change the baseline grants at the Project, Warehouse, `_raw` or `tenants` root.
9. A caller cannot change the impersonated identity, session limits or resource-group selection, and the limits are enforced.
10. Lakekeeper refuses `SECURITY DEFINER` views, and an `INVOKER` view denies an unauthorized user.
11. **Slots and rebuild:**
    - slot invalidation at the WAL limit recovers as §5 describes;
    - an OLake worker restarts and resumes;
    - a lost `analytics-cnpg` is rebuilt from the source, and lineage, quality and event records are intact afterwards.
12. Lineage and quality records reach `_raw.*` and can be queried by the transformation executor. Observed lineage reaches Loki. Query-event records carrying a client trace token survive a Trino coordinator restart, and are retained beyond the resolution window.
13. Lakekeeper's and OpenFGA's databases restore from CNPG backup. Lakekeeper's API responses do not echo storage credentials.

No claim of production-scale performance is made without a measured test.

### Phasing

- **Phase 1:**
  - §1 to §11;
  - one end-to-end curated product, for the business-to-Iceberg query path (ADR-070).
- **Phase 2:**
  - the publication gains the application's event-ingestion table (ADR-070);
  - expanded maintenance and tuning.
- The phases sequence delivery; they are not further approval gates.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Lakekeeper, OpenFGA, Trino, OPA, bridge policies, `analytics-cnpg` | `spoke-catalog` in Git | Platform | ArgoCD, CNPG | Data-enabled applications | Day-1+ |
| Lakekeeper and OpenFGA metadata databases | `shared-cnpg` | Platform | CNPG | Lakekeeper, OpenFGA | Day-1+ |
| Data declarations | `spoke-catalog` in Git | Platform | — | The lakehouse reconciliation, ArgoCD, CNPG | Day-1+ |
| Project, Warehouse, storage profile, `_raw`, principals' grants, warehouse status | Lakekeeper | Platform | Lakekeeper reconciliation (bounded exception, §3) | The application, OLake | Day-1+ |
| OLake's slot and publication on the projection | `analytics-cnpg` | Platform | Lakekeeper reconciliation (§3) | OLake | Day-1+ |
| Trino catalog and OPA mapping per application | `spoke-catalog` in Git | Platform | ArgoCD | Trino, OPA | Day-1+ |
| Logical replication settings, slot and WAL limits, `pg_hba` rules | CNPG cluster specifications in Git | Platform | CNPG | Publications, subscriptions, OLake | Day-1+ |
| Source publication and projection subscription | `spoke-catalog` in Git | Platform | CNPG (reclaim policy `delete`) | `analytics-cnpg` | Day-1+ |
| Projection schema | The application's migrations | The application | The application's migration run | Subscription, OLake | Day-1+ |
| Lineage, quality and event source tables | The application's source database | The application | The application | Publication | Day-1+ |
| OLake worker; its checkpoint state | `spoke-catalog` in Git; OLake | Platform | ArgoCD | `_raw` | Day-1+ |
| Administration and technical credentials | OpenBao (platform scope) | Platform | ESO | The reconciliation, Trino, OPA, `analytics-cnpg`, OLake | Day-1+ |
| The application reconciler's and executor's credentials | OpenBao (application scope, one path each) | Platform | ESO | The application's reconciliation and transformation workloads respectively | Day-1+ |
| Roles, memberships and grants inside the application's Project and Warehouse | Lakekeeper (OpenFGA) | The application (ADR-070) | The application | Trino through OPA | Day-1+ |
| Raw tables | Lakekeeper | OLake | OLake | The application's transformations | Day-1+ |
| Curated namespaces, tables and views | Lakekeeper | The application | The application's reconciler | Trino, agent tools | Day-1+ |
| Iceberg data files | Hetzner Object Storage (spoke bucket) | Platform | Lakekeeper, Trino, OLake | Trino | Day-1+ |
| Maintenance schedules | `spoke-catalog` in Git | Platform | Platform scheduled jobs | Iceberg tables | Day-1+ |

## Consequences

### Positive

- Every per-application lakehouse resource is fixed and declared in Git. Nothing depends on Trino's experimental dynamic catalogs or on a preview reconciler.
- OLake reads only a projection holding reviewed columns, in its initial snapshot and in CDC.
- The projection can always be rebuilt from the source: no authoritative record lives only in it.
- The application's reconciler can manage only its own roles and grants and cannot touch raw data. Its executor can read raw data and cannot manage access.
- Capacity grows with data-enabled applications, not with the projects inside them.

### Negative

- **Shared trust boundaries:**
  - With one shared storage key, Lakekeeper, Trino and OLake are a cross-tenant trust boundary on the spoke. A prefix is a convention, not storage authorization, and this is not tenant storage-level isolation.
  - Stronger isolation needs per-tenant keys with bucket policies that allowlist only that key, or separate Hetzner projects.
  - The source subscription credential can decode its whole source database. It is trusted platform infrastructure.
- **The lakehouse reconciliation is an exception:**
  - It is a job with a lock and a schedule, not a continuously running controller.
  - Drift is repaired on its schedule, not immediately.
  - It is platform code to maintain until a production-ready Lakekeeper controller exists.
- **Costs:**
  - Logical replication on `shared-cnpg` affects every tenant on the spoke.
  - `analytics-cnpg`, OpenFGA and OPA are three more services per spoke.
  - Enabling a new data application restarts Trino.
  - Losing `analytics-cnpg` means a full reload.

## Impact

- **`spoke-catalog`:**
  - the lakehouse components and `analytics-cnpg`;
  - data declarations, and the lakehouse reconciliation with its `Lease`, schedule and alerts;
  - catalogs, mappings, publication, subscription and OLake workers;
  - network policies and maintenance jobs;
  - the Trino query-event listener and its durable store;
  - the Managed Access setting on each data-enabled Warehouse and its `tenants` hierarchy.
- **The `shared-cnpg` specification:** `wal_level=logical`, slot and WAL-sender limits, `max_slot_wal_keep_size`, `pg_hba` rules for the source subscription credential.
- **OpenBao:** gains platform-scope administration and technical credentials, and application-scope credentials for the reconciler and the executor.

## References

- ADR-014: Platform-Owned Stateful Infrastructure
- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-041: Controller Responsibility Matrix
- ADR-043: Control Plane Authority Model
- ADR-117: Self-Hosted Secret Management on OpenBao
- Waypoint ADR-070: The Business Ontology Defines Governed Data Products
- Apache Iceberg REST Catalog specification: https://iceberg.apache.org/rest-catalog-spec/
- Apache Iceberg View specification: https://iceberg.apache.org/view-spec/
- Lakekeeper authentication: https://docs.lakekeeper.io/docs/latest/authentication/
- Lakekeeper OpenFGA authorization: https://docs.lakekeeper.io/docs/latest/authorization-openfga/
- Lakekeeper OPA bridge: https://docs.lakekeeper.io/docs/latest/opa/
- Lakekeeper release notes: https://docs.lakekeeper.io/about/release-notes/
- Lakekeeper Terraform provider (preview): https://github.com/lakekeeper/terraform-provider-lakekeeper
- Crossplane provider-http: https://github.com/crossplane-contrib/provider-http
- Trino Iceberg REST catalog properties: https://trino.io/docs/current/object-storage/metastores.html
- Trino catalog management properties: https://trino.io/docs/current/admin/properties-catalog.html
- Trino query management properties: https://trino.io/docs/current/admin/properties-query-management.html
- Trino resource groups: https://trino.io/docs/current/admin/resource-groups.html
- Trino OpenLineage event listener: https://trino.io/docs/current/admin/event-listeners-openlineage.html
- OLake PostgreSQL connector: https://olake.io/docs/connectors/postgres/
- CloudNativePG logical replication: https://cloudnative-pg.io/documentation/current/logical_replication/
- PostgreSQL logical replication: https://www.postgresql.org/docs/18/logical-replication.html
- PostgreSQL column lists: https://www.postgresql.org/docs/18/logical-replication-col-lists.html
- PostgreSQL `pg_hba.conf`: https://www.postgresql.org/docs/18/auth-pg-hba-conf.html
- Hetzner Object Storage supported actions: https://docs.hetzner.com/storage/object-storage/supported-actions/
