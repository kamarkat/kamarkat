# ADR-118: A Governed Iceberg Lakehouse: Catalog on the Hub, Data on Each Spoke

**Date:** 2026-11-30
**Status:** Accepted (2026-12-04). Revision 4 accepted as design on 2026-12-07. Revision 4 was not approved at the architecture review of 2026-12-07, which retained its components and patterns and required the five findings in §12. **The platform owner approved revision 4 for implementation on 2026-12-07,** on condition that §12's findings are proven by reproducible validation, together with §11, before tenant data is enabled. A finding that fails stops delivery and returns this ADR for revision. §9's limit of two data-enabled applications per spoke stands until §12 finding 4's measured formula replaces it.
**Revision 4 (2026-12-07)** places the lakehouse in the platform's capability pattern (ADR-066, ADR-078, ADR-109, ADR-113):
- the lakehouse is a selectable box capability, `capabilities.lakehouse`, off by default;
- Lakekeeper, its OpenFGA and their database `lakekeeper-db` run on the hub, and exist only while the capability is enabled;
- Trino, OPA, OLake, `analytics-cnpg` and a lakehouse bucket run on each spoke;
- hub-operator reconciles every per-application catalog resource; the §3 job exception is narrowed to OLake's logical slot;
- a Project is one application; a Warehouse is one application on one spoke;
- the lakehouse bucket and its key are separate from the spoke's backup bucket and key;
- an application opts in from its own values, naming its source database by its `databases` key (ADR-120).

Revision 3 agrees with every requirement Waypoint ADR-070 (revision 8, Accepted 2026-12-04) places on it (ADR-070 *Impact*); a later change to ADR-070 that changes those requirements amends this ADR. Revision 3 was amended to match ADR-070 revision 6. The amendments add:
- the `tenants` root namespace;
- two application principals, with no grant management on the root, and baseline grants only at platform-owned ancestors;
- Lakekeeper Managed Access disabled for the application's hierarchy;
- the executor operation policy;
- durable Trino query-event records carrying the client trace token;
- maintenance identity and snapshot-retention minimum.)
**Amended by:** ADR-120 (2026-12-07): an application may declare several databases, so its lakehouse declaration names the source database by its `databases` key, and "the application's source database" throughout means that declared database. Every tenant database revokes `CONNECT` from `PUBLIC`, which the database-scope rule in §5 depends on.
**Exception granted (2026-12-04), narrowed by revision 4:** §3 (OLake's logical slot on `analytics-cnpg` is reconciled by a lease-locked job on the spoke, a bounded exception to the preference for continuously reconciling controllers), withdrawn when CNPG or OLake declares that slot.
**Exception granted (2026-12-07):** §6 (Lakekeeper logs in to OpenBao with `userpass`, a bounded exception to ADR-117 §4's Kubernetes authentication for hub identities, because Lakekeeper 0.15.1 supports no other method), withdrawn when Lakekeeper supports Kubernetes or JWT authentication.
**Amended (2026-12-07):** §8's query-event store is the spoke's Loki, multi-tenant under ADR-078 addendum 11; each application reads its own records through the Loki gateway.
**Amended:** 2026-12-04 on acceptance: §11 is proven on `kakt local`, because the persistent RE test box was deleted (2026-12-03); object-storage specifics are proven on the first cloud spoke before data is enabled there. Local development uses ADR-119's `capabilities.lakehouse`.
**Relates to:** ADR-014 (platform-owned stateful infrastructure), ADR-039 (ownership model), ADR-043 (authority model), ADR-066 (required machinery and selectable capabilities), ADR-078 (the observability capability), ADR-109 and ADR-113 (capabilities run on the hub), ADR-111 (hub succession), ADR-112 (each platform application owns its cluster), ADR-114 (destroying a box), ADR-115 (cluster acceptance), ADR-117 (OpenBao), ADR-120 (tenant databases); Waypoint ADR-070 (the business ontology defines governed data products)

## Architecture at a glance

```
 BOX VALUES  capabilities.lakehouse.enabled  ─▶ hub services + lakekeeper-db, spoke data plane (off by default)
 APP VALUES  capabilities.lakehouse (source database key) ─▶ per-application resources (refused while the box is off)

 HUB ───────────────────────────────────────────────────────────────────────────────────────────────
 ┌──────────────────────────────────────────────┐      ┌──────────────────────────────────────────┐
 │ Lakekeeper 0.15.1 (Iceberg REST) + OpenFGA    │ ◀─── │ hub-operator: lakehouse capability       │
 │  Project   = one application                  │      │  Project · Warehouse · storage profile   │
 │  Warehouse = one application on one spoke     │      │  _raw · tenants · principals · baseline  │
 │  lakehouse.<hubDomain>, token required        │      │  grants · deactivate · purge             │
 │  storage credentials kept in OpenBao          │      │  holds the capability until all purged   │
 └──────────────┬───────────────────────────────┘      └──────────────────────────────────────────┘
                │ lakekeeper-db (platform-data): databases lakekeeper + openfga, one restore point
 ═══════════════╪═══ Iceberg REST and permission checks, through the hub gateway ═════════════════════
                ▼
 EACH SPOKE (private; nothing exposed through the spoke gateway) ───────────────────────────────────
 ┌───────────────────────┐ Publication ┌────────────────────────┐  pgoutput ┌──────────────────────┐
 │ shared-cnpg  PG 18.6  │ ──────────▶ │ analytics-cnpg PG 18.6 │ ────────▶ │ OLake Go 1.2.2       │
 │  source database      │ Subscription│  projection database   │    CDC    │  create on _raw only │
 │  (declared key)       │             │  OLake slot (§3 job)   │           └──────────┬───────────┘
 └───────────────────────┘             └────────────────────────┘                      │
 ┌──────────────────────────────────────────────┐                                      ▼
 │ Trino 484 + OPA (bridge + platform policy)    │ ──────────────▶  the spoke's lakehouse bucket
 │  catalogs: only the applications on this spoke│                  (own key; never the backup key)
 └──────────────▲───────────────────────────────┘
                │ only data-enabled application backends on this spoke
 ┌──────────────┴───────────────────────────────┐   agents, users and generated applications
 │ Application backend (Waypoint, ADR-070)       │   never reach Trino or Lakekeeper
 └──────────────────────────────────────────────┘
```

## Context

Waypoint ADR-070 defines the business meaning of analytical data: the data sources, products, assets, pipelines, metrics and contracts a business declares in its Business Definition. Agents use that meaning to discover, query and trace business data through governed tools. Running the storage, catalog, query engine and ingestion beneath it is platform infrastructure (ADR-014). Agents and tenant applications consume it and never operate it.

What the platform has today:

- **Tenant databases:**
  - Every tenant database on a spoke is a `Database` in one CNPG cluster, `shared-cnpg`: PostgreSQL 18.6, one instance, a 100 Gi volume, `max_wal_size` 4 GB. Applications connect through its pooler.
  - CNPG is 1.30.1. Its `Publication` and `Subscription` resources reconcile publications (table and column lists, `WITH` parameters) and subscriptions.
  - Their reclaim policies are `retain` by default: deleting the resource leaves the PostgreSQL object in place.
  - CNPG declares no logical replication slot other than a subscription's own.
- **A tenant application** is one `AINativeSaaS` claim, reconciled from the hub. Waypoint is one tenant application. Its own tenants and projects are rows in its database. An application is deployed to every spoke of its environment, so it can run on several spokes, each with its own source database.
- **Selectable capabilities** (ADR-066):
  - A box turns a capability on with `capabilities.<name>.enabled` in its management values. Observability, credits and billing are selected this way.
  - A capability's shared service runs on the hub, and its state is a CNPG cluster of its own in `platform-data` (ADR-112).
  - Observability keeps its data on every cluster and centralises only the query layer (ADR-078).
  - An application consumes a capability by declaring it in its own values, and a declaration on a box without the capability fails to render (ADR-113 §6).
  - hub-operator reconciles each capability's identities from the applications' declarations, in one controller (ADR-109 §4, ADR-113 §4).
  - A capability resource marked to be retained on deletion is kept when ArgoCD removes its Application (the billing engine's volume, ADR-113 §6).
- **Object storage:**
  - Each spoke has one Hetzner Object Storage key. It is stored in OpenBao at `spokes/<spoke>/platform`, delivered by ESO (ADR-117), and is the archive credential of `shared-cnpg`'s backups.
  - Hetzner documents access keys and bucket policies, but no STS. An access key is not scoped to one bucket by itself.
  - `kakt teardown box` deletes and verifies the box's backup bucket and each cluster's log bucket, and no other (ADR-114).
- **OpenBao runs on the hub** (ADR-117). Every spoke's secrets are held there, at the spoke's scope, and delivered to the spoke by ESO.
- **Identity and observability:** Zitadel, on the hub, is the OIDC provider. VictoriaMetrics, kube-state-metrics, Loki and Grafana Alloy run on every spoke. Reloader runs on every spoke.
- **Lakekeeper reconcilers:**
  - Lakekeeper's Terraform provider is marked preview and its Kubernetes operator work in progress.
  - Crossplane `provider-http` stores HTTP responses verbatim in status unless each value is masked.
  - No production-ready declarative reconciler exists for Lakekeeper resources.
- **Trino 484:** dynamic catalog management is experimental.
- **The Lakekeeper OPA bridge** maps each Trino catalog to a warehouse through static policy configuration.
- **OLake Go** requires its publication and replication slot to exist before it starts.

The platform has no Iceberg catalog, SQL query engine or change-data-capture worker.

## Decision

**A box may run one governed Apache Iceberg lakehouse, as a selectable capability. Its catalog and authorization run once on the hub; its data, ingestion and queries run on each spoke. Every per-application lakehouse resource is fixed, platform-owned and declared in Git.**

The lakehouse is:

- a Lakekeeper catalog with its OpenFGA authorization store, on the hub;
- on each spoke, a Trino query engine with Lakekeeper's OPA bridge policies, and OLake Go CDC workers reading a separate, rebuildable projection cluster.

### 1. Components, pins and placement

| Component | Pin | Runs on | Responsibility |
|---|---|---|---|
| Lakekeeper OSS | 0.15.1 | Hub, `platform-lakehouse` | Iceberg REST Catalog; projects, warehouses, roles, permissions; audit log |
| OpenFGA | Exact 1.14.x release, verified with Lakekeeper 0.15.1 (minimum 1.11) | Hub, `platform-lakehouse` | Lakekeeper's authorization store |
| `lakekeeper-db` | CNPG 1.30.1, PostgreSQL 18.6 | Hub, `platform-data` | Lakekeeper's and OpenFGA's metadata, in two databases of one cluster |
| Trino | 484 | Each spoke, `platform-lakehouse` | SQL queries, transformations and Iceberg maintenance, through the Iceberg connector |
| OPA, with the Lakekeeper OPA bridge policies | OPA verified with the bridge; policies from Lakekeeper 0.15.1's `authz/opa-bridge/policies` | Each spoke, beside Trino | Enforces Lakekeeper permissions on every Trino query |
| OLake Go | 1.2.2 | Each spoke | PostgreSQL CDC into Iceberg, using `pgoutput` |
| `analytics-cnpg` | CNPG 1.30.1, PostgreSQL 18.6, one instance | Each spoke, `platform-data` | Rebuildable projection databases |

- **The capability:**
  - `capabilities.lakehouse.enabled` in the box's management values selects it. It is off by default.
  - While it is enabled, the hub runs Lakekeeper, OpenFGA and `lakekeeper-db`, and every spoke runs Trino, OPA and `analytics-cnpg`, as ADR-078 runs the observability stores on every cluster.
  - While it is off, none of them exists on a box that never enabled it. Turning it off is governed by §10.
- **`lakekeeper-db`** is the capability's own cluster (ADR-112): its owner roles separate from its login roles, a pooler, its own backups, a metrics Service, a NetworkPolicy and a recovery runbook. Lakekeeper and OpenFGA share it so that the catalog and its permissions restore to the same point.
- **Lakekeeper's secret store is OpenBao.** The storage credentials Lakekeeper holds for its warehouses are kept in OpenBao, in a key-value mount of Lakekeeper's own, never in `lakekeeper-db`. Lakekeeper logs in to OpenBao under the exception in §6.
- **Not deployed:** Lakekeeper+, OLake's UI and control plane, Marquez, DataHub and OpenMetadata.
- **Pinning:**
  - Each image is pinned by immutable digest and each chart by exact version.
  - OpenFGA runs with `OPENFGA_MAX_TUPLES_PER_WRITE` of at least 100.
  - OPA bridge policies are deployed with the Lakekeeper release they come from.
- **Network:**
  - Lakekeeper is reached at `lakehouse.<hubDomain>` through the hub gateway, which requires a token from the hub's Zitadel issued to one of the clients in §6. OpenFGA and `lakekeeper-db` are reachable only from Lakekeeper and the CNPG operator.
  - On a spoke, Trino, OPA and `analytics-cnpg` are private. Nothing is exposed through the spoke gateway.
  - Only the backend workloads of data-enabled tenant applications on the spoke can reach Trino.
  - OLake workers reach only `analytics-cnpg`, the hub's Lakekeeper and the spoke's lakehouse bucket.
  - Generated applications reach none of them.

### 2. Fixed resources per data-enabled tenant application

Enabling data for a tenant application is a reviewed change to the application's own values in the box's GitOps repository. It declares `capabilities.lakehouse`, naming the application's source database by its `databases` key (ADR-120). A declaration on a box without the capability fails to render.

| Resource | Identity | Where | Reconciled by |
|---|---|---|---|
| Lakekeeper Project | One per application: `<tenantId>_<appId>` | Hub | hub-operator |
| Lakekeeper Warehouse and storage profile | One per application per spoke: `<tenantId>_<appId>_<spoke>`; prefix `<tenantId>/<appId>/` in that spoke's lakehouse bucket | Hub | hub-operator |
| Root namespaces | `_raw` (OLake's) and `tenants` (the application's curated data), in each Warehouse | Hub | hub-operator |
| Lakekeeper principals and their baseline grants (§6) | The application's reconciler and transformation executor; its OLake principal on each spoke | Hub | hub-operator |
| Trino catalog | One static catalog per application on the spoke, named `<tenantId>_<appId>`, pointing at that spoke's Warehouse | Spoke | The spoke's GitOps (ArgoCD) |
| OPA mapping from catalog to Warehouse | One entry per catalog | Spoke | The spoke's GitOps (ArgoCD) |
| Projection database | `<tenantId>-<appId>-<key>-projection` on `analytics-cnpg` | Spoke | CNPG |
| Projection owner role | `tenant_<tenantId>_<appId>_<key>_proj` on `analytics-cnpg`, owner of the projection database | Spoke | The `TenantDatabase` composition (ADR-120), provider-sql |
| Publication and subscription (§5) | One each per application per spoke | Spoke | CNPG |
| Replication roles (§5) | `tenant_<tenantId>_<appId>_<key>_sub` on `shared-cnpg`; `tenant_<tenantId>_<appId>_<key>_cdc` on `analytics-cnpg` | Spoke | The `TenantDatabase` composition (ADR-120), provider-sql |
| OLake's logical slot on the projection (§5) | One per projection database | Spoke | The slot job (§3) |
| OLake worker | One per projection database | Spoke | The spoke's GitOps (ArgoCD) |

- **Names are derived once,** from the stable tenant, application, database-key and spoke identifiers, never from display names. None of those identifiers contains `_`, so `_` delimits them without ambiguity (ADR-090). The replication roles' suffixes are shorter than `_user`, so ADR-120's length budget is unchanged.
- **Single ownership:** hub-operator reconciles only what is on the hub. It never writes a spoke's Trino catalog, OPA mapping, publication, subscription, slot or worker.
- **A spoke's catalog set** holds only the applications deployed on that spoke. Each application's catalog and mapping are rendered on the spoke as their own objects. ESO assembles them into Trino's and OPA's configuration, and Reloader restarts both when it changes. Both already run on every spoke. If ESO cannot assemble them at its pinned version, this decision returns for revision; no other assembler is added.
- **No runtime provisioning:** applications request no lakehouse resource at runtime. There are no per-project claims, no dynamic Trino catalogs and no per-project OPA mappings.
- **The cost:** enabling another application on a spoke requires a rolling Trino restart there. That is accepted, because it is rare.
- **How Trino gets secrets:** catalog secrets reach Trino as ESO-delivered environment variables, which the catalog configuration references by name. Secret values never appear in SQL, query history or rendered configuration.
- **Inside a Warehouse:**
  - The application organises its curated data as nested Iceberg namespaces under `tenants`, using Trino's nested-namespace support.
  - Waypoint's layout is tenant, project, domain, layer (ADR-070).
  - The platform creates only `_raw` and `tenants`.
- **Iceberg table policy:**
  - Format version 2; Parquet data files; hidden partitioning.
  - Format version 3 is not adopted until both Trino and OLake are verified with it.

### 3. Reconciliation: hub-operator for the catalog, a bounded job for the slot

**The catalog: hub-operator**

- hub-operator reconciles the lakehouse capability beside the Credit Authority and the billing engine (ADR-109 §4, ADR-113 §4). Unlike them, the lakehouse admits every application that declares it, not one owner.
- **What it reconciles,** from the applications' declarations and the spokes they are deployed to:
  - each Project, Warehouse and storage profile, and each Warehouse's status;
  - the `_raw` and `tenants` namespaces, and Managed Access disabled on each Warehouse and beneath `tenants` (§6);
  - the principals' baseline grants (§6);
  - the Zitadel clients of §6, published to OpenBao at their scopes;
  - deactivation and purge (§10).
- **Continuously:** it reconciles on every change to a declaration and on a period. Drift in what it declares is repaired and reported as a condition on the application. Objects it did not declare are reported, never changed.
- **It never deletes data or its containers** except under an explicit purge declaration (§10).
- **Credential:** it holds the only Lakekeeper administration credential, at the hub's scope in OpenBao. That credential never leaves the hub.
- **Failure:** a reconcile that fails sets the application's condition and is alerted through the hub's VictoriaMetrics.

**OLake's slot: a bounded exception**

- No controller declares OLake's logical slot: CNPG declares only a subscription's own slot. A job on the spoke reconciles it. It is not a continuously reconciling controller, and this ADR does not claim it complies with the preference for one. It is withdrawn when CNPG or OLake declares the slot.
- **One implementation** runs both as an ArgoCD sync hook and as a scheduled run. Each run reads current state, computes the difference, and applies only that.
- **What it reconciles:** OLake's logical slot and the projection's publication for OLake on `analytics-cnpg`, their removal after the worker has stopped, and the recovery of an invalidated slot (§5).
- **Concurrency:** every run first acquires one Kubernetes `Lease` per spoke. A run that cannot acquire it exits without changes.
- **Failure handling:** retries use the Job's exponential backoff, within a fixed limit. A failed sync-hook run fails the ArgoCD sync. Run failures and drift are alerted through kube-state-metrics and VictoriaMetrics.
- **Credential:** it holds only the `analytics-cnpg` credential for slot management.

**Secret redaction, for both**

- Credentials are read from mounted files or from OpenBao, never from arguments or the environment of a logged process.
- They log object identities and the differences they apply, never request or response bodies.
- Nothing they write to logs, Job output, Kubernetes status, conditions or ArgoCD operation output contains a credential.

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

- **The projection's schema is created by its owner role, not by either replication identity.** `tenant_<tenantId>_<appId>_<key>_proj` owns the projection database, holds neither `REPLICATION` nor any grant on `shared-cnpg`, and its credential is delivered only to the application's migration workload.
- **Who holds each credential:**
  - The source subscription credential is generated into OpenBao at the spoke's platform scope and delivered only to that spoke's `analytics-cnpg`.
  - The OLake credential is delivered only to its worker.
  - No agent, application user or application workload receives either. OLake never receives the source credential, and has no network route to `shared-cnpg`.
- **Residual risk:**
  - A compromised source subscription credential can decode every change in its source database, whatever the publication allows.
  - The publication is therefore not a security boundary against compromise of that credential. It is trusted platform infrastructure, and the source database is its blast radius.
  - If the threat model requires that this credential be technically unable to decode non-allowlisted columns, this design does not meet it.

**OLake's slot**

- **Owner:** the slot job (§3) creates OLake's logical slot (`pgoutput`) on the projection database, and the projection's publication for OLake, before the worker is declared ready.
- **Start-up check:** the worker's start-up checks that both exist and refuses to start otherwise. It checks only; it never creates either.
- **Removal:** after the worker has stopped, the slot job drops the slot (§10).
- **Invalidation:**
  - A slot invalidated by `max_slot_wal_keep_size` is detected by the slot job.
  - The slot job stops the worker, recreates the slot and clears OLake's state. OLake then runs a new full load into its raw tables.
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
  - **Managed Access is disabled** on each data-enabled application's Warehouse and on every namespace beneath `tenants`, because the application's grant reconciliation relies on owners managing grants. hub-operator (§3) declares and checks this setting.
- **Enforcement:**
  - Lakekeeper permissions are the authority. The bridge enforces them on every Trino query.
  - Iceberg provides no row-level or column-level control. Rows are separated by curated namespaces (ADR-070), and sensitive data by separate products.
- **Technical credentials:**
  - Each spoke has its own Zitadel clients for Trino's catalog access, the OPA bridge, maintenance and each application's OLake worker. hub-operator provisions them while the capability is enabled and publishes them at the spoke's OpenBao scope; ESO delivers them. A spoke's clients reach only that spoke's Warehouses.
  - Trino's catalog credential and the bridge's credential are separate clients.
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

- **The lakehouse bucket and its key:**
  - Each spoke has its own lakehouse bucket, `<spoke>-lakehouse`, and its own Hetzner access key for it. Neither is the spoke's backup bucket or backup key.
  - The key's system of record is OpenBao at `spokes/<spoke>/lakehouse`. ESO delivers it to that spoke's Trino and OLake. hub-operator gives it to Lakekeeper as the storage credential of that spoke's Warehouses, and Lakekeeper keeps that copy in OpenBao at its own path. The key is therefore held on the hub as well as on its spoke, and Lakekeeper's API never returns it.
  - **Scope:** a Hetzner key is not limited to one bucket by itself. Every other bucket of the box carries a bucket policy that refuses the lakehouse key. Until that refusal is proven on a cloud spoke, the key is treated as able to reach every bucket in the project, and data is not enabled on a cloud spoke.
  - **Rotation:** a new key is written to the system of record; ESO delivers it to the spoke; hub-operator updates each of the spoke's Warehouses; the old key is revoked once all three report the new one.
  - **Revocation:** revoking a spoke's key stops Lakekeeper, Trino and OLake for that spoke only.

- **Lakekeeper's OpenBao login (exception to ADR-117 §4):**
  - Lakekeeper 0.15.1 can log in to OpenBao only with username and password, at a mount it names itself, `userpass`. It has no Kubernetes or JWT login.
  - **Scope:**
    - the `userpass` mount and Lakekeeper's key-value mount exist only while the capability is Enabled or Retained (§10);
    - the mount holds exactly one user, `lakekeeper`;
    - that user's policy reaches only Lakekeeper's key-value mount;
    - its tokens follow ADR-117 §4's lifetimes: non-renewable, at most 10 minutes, with the same bound on the mount.
  - **Owner:** hub-operator enables both mounts and creates the user. Its OpenBao policy reaches the `userpass` mount's configuration, that one user and Lakekeeper's key-value mount, and nothing else in OpenBao's authentication configuration.
  - **The password:** hub-operator generates it at the hub scope, and ESO delivers it only to Lakekeeper's namespace.
  - **Rotation:**
    - hub-operator rotates the password on a schedule and on demand. It changes the user's password, then has ESO deliver the new value, and Reloader restarts Lakekeeper;
    - Lakekeeper cannot log in between the change and its restart. Lakekeeper is unavailable for that window, which is bounded by ESO's delivery, and lakehouse requests fail closed during it.
  - **Revocation:** disabling the `userpass` mount revokes every token issued through it. hub-operator does this at Disabled, and an operator can do it at any time to cut Lakekeeper off from its credentials.
  - **Trust and audit:** Lakekeeper verifies OpenBao's certificate against the platform's listener trust, and every login is in OpenBao's audit stream (ADR-117 §8).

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
  - Trino's event listener records every query's creation and completion: query id, Trino user, client trace token, final state and error. No other field is kept; query text is dropped.
  - **The store is the spoke's Loki, multi-tenant (ADR-078 addendum 11):**
    - Trino posts to the spoke's Alloy, which writes every record to the box's tenant and, when the authenticated Trino user is one of the application's machine identities (§6), also to that application's tenant `<tenantId>_<appId>`;
    - delivery is at least once. Records still queued in Trino when its coordinator stops abruptly are lost;
    - an application's tenant is retained for its resolution window plus 24 hours.
  - **Reading:** an application's reconciler and executor read only their application's tenant, through the Loki gateway with the application's own credential, to recover a query id from the trace token they set when the client never received it (ADR-070 §10). An absent record is never treated as proof that no query ran, and a duplicate is resolved by query id.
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

**Retiring a source** is two changes to the application's values, applied on each spoke it runs on:

1. **Retiring the source:**
   - the OLake worker is removed;
   - after it has stopped, the slot job drops OLake's slot and publication on `analytics-cnpg`;
   - the `Subscription` is removed and, with reclaim policy `delete`, drops its subscription and its slot on `shared-cnpg`;
   - the `Publication` is removed and, with reclaim policy `delete`, drops the publication;
   - the replication roles are removed.
   - Alerts confirm that no slot retains WAL.
2. **Removing the declaration** after the first change has completed.

**Deactivating an application's data capability:**
- hub-operator sets each of its Warehouses inactive and keeps them protected.
- It keeps the Project, the Warehouses and their storage prefixes.
- It revokes the reconciler's and the executor's grants.
- The spoke's Trino catalog and OPA mapping are removed after Trino has drained active queries.
- A deactivated declaration stays in the application's values, so the absence of a catalog or mapping is never read as a request to delete Lakekeeper resources.

**Purging:**
- A separate change to the application's values declares the purge of its deactivated Warehouses. A purge declaration renders while the box's capability is off, so a box can be emptied after it is turned off.
- hub-operator deletes each Warehouse's tables, then the Warehouse, then its storage prefix, and deletes the Project only when no Warehouse of the application remains.
- Purge is the only path to deletion.
- **Dropped tables** follow Lakekeeper's soft deletion and are purged only after its window.

**A spoke leaving an application's environment** deactivates that spoke's Warehouse. Its purge is declared before the spoke's lakehouse bucket is deleted. Destroying a whole box deletes every lakehouse bucket with the box's other buckets, and `kakt teardown box` verifies them (ADR-114).

**Turning the capability off:**
- The capability's hub resources (Lakekeeper, OpenFGA, `lakekeeper-db` and their credentials) are retained when ArgoCD removes their Application. GitOps never deletes them.
- hub-operator records the capability's state in an object it owns:
  - **Enabled** while the box selects it;
  - **Retained** while the box no longer selects it and any Project or Warehouse remains. It lists each one, keeps Lakekeeper running to carry out purges, and creates nothing new;
  - **Disabled** once nothing remains. Only then does hub-operator delete Lakekeeper, OpenFGA and `lakekeeper-db`, in that order, and then disable Lakekeeper's `userpass` and key-value mounts (§6).
- **The invariant:** the capability cannot reach Disabled while any catalog resource it owns remains unpurged. A template check is not relied on for this; hub-operator enforces it.
- Turning it on again from Retained re-adopts the retained resources.
- On spokes, Trino, OPA and `analytics-cnpg` are removed by GitOps when the capability is off. Every application's source must already be retired: an application declaring the capability fails to render while the box is off.

**Recovery points:**
- `lakekeeper-db` restores Lakekeeper's and OpenFGA's metadata to one point.
- The catalog's recovery point and each spoke's object data are separate. After a catalog restore, data files committed after its recovery point are unreferenced. Orphan-file removal (§8) is suspended for every Warehouse from the restore until hub-operator has compared the restored catalog with its storage prefixes, so that a restore never deletes those files.

### 11. Acceptance

Acceptance is proven on a `kakt local` box, with the capability on the hub and at least one managed spoke, at the pinned versions, against an S3-compatible object store. Before data is enabled on the first cloud spoke, items 1, 4, 11, 13, 16 and 18 are proven again there against Hetzner Object Storage, together with the storage profile and its credential handling:

1. A static catalog and its OPA mapping are created, survive a Trino restart, and are removed with active queries drained. Nested namespaces work through Lakekeeper.
2. **Reconciliation:**
   - hub-operator: a repeated reconcile changes nothing; injected drift in a Project, Warehouse, namespace or baseline grant is repaired and reported; deactivation keeps the Project, Warehouses and prefixes;
   - the slot job: re-running it changes nothing; a concurrent run cannot acquire the `Lease` and changes nothing;
   - no credential appears in either's logs, Job output, status, conditions or ArgoCD output.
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
12. Lineage and quality records reach `_raw.*` and can be queried by the transformation executor. Observed lineage reaches Loki. Query-event records carrying a client trace token survive a Trino coordinator restart, and are retained beyond the resolution window. An application reads its own records through the gateway and is refused another application's and the box's (ADR-078 addendum 11 §6).
13. `lakekeeper-db` restores both databases to one point from CNPG backup, and permissions match the catalog afterwards. Orphan-file removal stays suspended after the restore until the comparison of §10 completes. Lakekeeper's API responses do not echo storage credentials, and `lakekeeper-db` holds none.
14. **The capability:** with it off, no lakehouse resource exists on the hub or a spoke, and an application declaring it fails to render. Turning it off with a Warehouse remaining leaves Lakekeeper, OpenFGA and `lakekeeper-db` running, reports Retained with the Warehouse named, and creates nothing new; after the purge, they are deleted and the state is Disabled.
15. **Per-spoke catalogs:** two spokes hosting one application have two Warehouses with separate storage profiles and buckets. Each spoke's Trino lists only its own applications' catalogs, and its clients are refused another spoke's Warehouse.
16. **Authorization latency:** the time a Trino query spends on permission checks against the hub is measured under representative query and concurrency load, and recorded. No latency or performance claim is made before it.
17. **Hub outage:** with the hub unreachable, lakehouse queries and ingestion fail closed on the spokes while applications keep serving. After recovery within the WAL limit, OLake resumes without a reload; beyond it, the slot recovers as §5 describes.
18. **The lakehouse key:** the backup bucket refuses the lakehouse key, and the lakehouse bucket is deleted and verified by `kakt teardown box`.
19. **Lakekeeper's OpenBao login:**
    - the `userpass` mount exists only while the capability is Enabled or Retained, and holds only `lakekeeper`;
    - that user can reach nothing outside Lakekeeper's key-value mount, and its tokens live at most 10 minutes;
    - Lakekeeper keeps working across token expiry and logs in again;
    - after a password rotation, Lakekeeper serves again after its restart;
    - disabling the mount stops Lakekeeper's access to storage credentials.

No claim of production-scale performance is made without a measured test.

### 12. Evidence required before approval (architecture review, 2026-12-07)

The review retained the architecture: Iceberg with the REST catalog; Lakekeeper with OpenFGA; Trino with OPA; the hub catalog with spoke-local data planes; logical replication through a rebuildable projection; OLake for CDC; GitOps-managed static catalogs and per-application resources; the capability lifecycle and purge semantics; and separate lakehouse and backup buckets and keys.

It requires evidence from the pinned versions' documentation, their upstream implementation and reproducible integration tests. A finding is not resolved by replacing a selected component, adding a platform component, or proposing a custom alternative, unless the evidence shows the selected design cannot meet the requirement. The evidence must show the architecture holds beyond §9's initial limit of two data-enabled applications per spoke.

1. **The OPA bridge's identity.**
   - Establish the exact Lakekeeper permissions the bridge needs, at 0.15.1, to check another principal's permissions.
   - Show whether an identity that can only check permissions is possible, and whether it can be confined to the Warehouses of its own spoke (§6).
   - If upstream documents `project_admin` for the bridge, either show that a narrower grant works, or state the grant §6 must carry and what it exposes.
2. **Hub authorization at scale.**
   - Measure authorization throughput, and P95 and P99 latency, under representative concurrent queries from several spokes.
   - Record Lakekeeper's, OpenFGA's and `lakekeeper-db`'s resource use at each load.
   - Validate the hub-outage behaviour in the Consequences.
   - This replaces §11 item 16 as a precondition of approval, not only of acceptance.
3. **Static catalogs at growing application counts.**
   - Measure onboarding, configuration assembly, rolling restarts and active-query draining as the number of catalogs on a spoke grows.
   - Static catalogs are retained. Dynamic catalog management is not introduced without compelling evidence.
4. **The CDC lifecycle.**
   - Validate the lease-locked slot job under crash, concurrent runs and slot invalidation; subscription recreation; and projection rebuild.
   - Size logical replication (slots, WAL senders and retained WAL) against application growth, from measured figures.
5. **Object-storage isolation on Hetzner.**
   - Prove bucket-policy enforcement against Hetzner Object Storage before any tenant data is enabled there.
   - Cover both directions: the lakehouse key is refused by every other bucket, and other keys are refused by the lakehouse bucket. Cover rotation, revocation and teardown as well.

Each finding is proven by the validation that ships with the implementation, against initial targets set in the delivery brief. The results amend §6 (the bridge's grant), §9 (the per-spoke limits and hub sizing) and §11, and a finding that misses its target returns this ADR for revision; the target is not relaxed to pass. Finding 5 is proven on the first cloud spoke, before tenant data is enabled there.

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
| Lakehouse capability selection | The box's management values in Git | Box owner | ArgoCD (environment-manager) | hub-operator, ArgoCD | Day-1+ |
| Application opt-in and source database key | The application's values in Git | The application | ArgoCD (universal-tenant), validated against the box's capability | hub-operator, the spoke's GitOps | Day-1+ |
| Lakekeeper, OpenFGA | Hub GitOps (`hub-core-services`) | Platform | ArgoCD; deletion by hub-operator at Disabled (§10) | Spokes' Trino, OPA, OLake | Day-1+ |
| `lakekeeper-db` | Hub GitOps (boundary 02, gated by the capability) | Platform | CNPG; deletion by hub-operator at Disabled (§10) | Lakekeeper, OpenFGA | Day-1+ |
| Capability state (Enabled, Retained, Disabled) | An object hub-operator owns | Platform | hub-operator | Operators, `kakt verify` | Day-1+ |
| Project, Warehouses, storage profiles, `_raw`, `tenants`, baseline grants, Managed Access, warehouse status | Lakekeeper (`lakekeeper-db`) | Platform | hub-operator | The application, OLake, Trino | Day-1+ |
| Trino, OPA, bridge policies, `analytics-cnpg` per spoke | `spoke-catalog` in Git, gated by the capability | Platform | ArgoCD, CNPG | Data-enabled applications on the spoke | Day-1+ |
| Trino catalog and OPA mapping per application | The spoke's GitOps, from the application's values | Platform | ArgoCD; assembled by ESO, restarted by Reloader | Trino, OPA | Day-1+ |
| OLake's slot and publication on the projection | `analytics-cnpg` | Platform | The slot job (bounded exception, §3) | OLake | Day-1+ |
| Logical replication settings, slot and WAL limits, `pg_hba` rules | CNPG cluster specifications in Git | Platform | CNPG | Publications, subscriptions, OLake | Day-1+ |
| Source publication and projection subscription | The spoke's GitOps, from the application's values | Platform | CNPG (reclaim policy `delete`) | `analytics-cnpg` | Day-1+ |
| Replication roles, the projection owner role, and their `CONNECT` grants | `shared-cnpg`, `analytics-cnpg` | Platform | `TenantDatabase` composition, provider-sql (ADR-120) | Subscription, OLake | Day-1+ |
| Projection schema | The application's migrations | The application | The application's migration run, as the projection owner role | Subscription, OLake | Day-1+ |
| Lineage, quality and event source tables | The application's source database | The application | The application | Publication | Day-1+ |
| OLake worker; its checkpoint state | The spoke's GitOps; OLake | Platform | ArgoCD | `_raw` | Day-1+ |
| Lakekeeper administration credential | OpenBao (hub scope) | Platform | hub-operator | hub-operator only | Day-1+ |
| Lakekeeper's OpenBao login: the `userpass` mount, its one user and password, and Lakekeeper's key-value mount (§6 exception) | OpenBao (hub scope) | Platform | hub-operator (mounts, user, rotation), ESO (delivery), Reloader | Lakekeeper | Day-1+ |
| Query-event records and each application's query-event tenant (§8) | The spoke's Loki (ADR-078 addendum 11) | Platform | Alloy (write), Loki (retention) | The application's reconciler and executor, through the Loki gateway; operators through Grafana | Day-1+ |
| Query-event identity mapping and gateway credential, per application | The spoke's GitOps, from the application's values; the credential in OpenBao (application scope) | Platform | ArgoCD; hub-operator (credential); ESO (assembly, delivery) | Alloy, the Loki gateway, the application | Day-1+ |
| Spoke technical clients (Trino catalog, OPA bridge, maintenance, OLake) | OpenBao (spoke scope) | Platform | hub-operator (provisioning), ESO (delivery) | Trino, OPA, maintenance jobs, OLake | Day-1+ |
| Lakehouse bucket key | OpenBao (`spokes/<spoke>/lakehouse`) | Platform | ESO (spoke); hub-operator (Lakekeeper's copy) | Trino, OLake, Lakekeeper | Day-1+ |
| The application reconciler's and executor's credentials | OpenBao (application scope, one path each) | Platform | hub-operator (provisioning), ESO (delivery) | The application's reconciliation and transformation workloads respectively | Day-1+ |
| Roles, memberships and grants inside the application's Project and Warehouses | Lakekeeper (OpenFGA) | The application (ADR-070) | The application | Trino through OPA | Day-1+ |
| Raw tables | Lakekeeper | OLake | OLake | The application's transformations | Day-1+ |
| Curated namespaces, tables and views | Lakekeeper | The application | The application's reconciler | Trino, agent tools | Day-1+ |
| Iceberg data files | The spoke's lakehouse bucket | Platform | Lakekeeper, Trino, OLake | Trino | Day-1+ |
| Maintenance schedules | The spoke's GitOps | Platform | Platform scheduled jobs | Iceberg tables | Day-1+ |

## Consequences

### Positive

- A box that does not select the lakehouse runs none of it, and pays for none of it.
- Every per-application lakehouse resource is fixed and declared in Git. Nothing depends on Trino's experimental dynamic catalogs or on a preview reconciler.
- The catalog is reconciled continuously by an existing controller. Only OLake's slot remains a job.
- The Lakekeeper administration credential never leaves the hub.
- Queries and ingestion run beside the applications and their data; no tenant query load reaches the hub.
- OLake reads only a projection holding reviewed columns, in its initial snapshot and in CDC, and the projection can always be rebuilt from the source.
- The lakehouse never holds the key to the spoke's database backups.
- Turning the capability off can never silently destroy the catalog.

### Negative

- **The hub is on every spoke's lakehouse path.**
  - Catalog and authorization availability are required for every query and every ingestion commit on every spoke. A hub outage stops lakehouse access on all spokes. It does not stop the applications, and their source data is unaffected.
  - During an outage, changes queue in the replication slots. An outage longer than the 10 GB WAL limit invalidates OLake's slot, and OLake then runs a full reload (§5).
  - A hub restore, or a prolonged hub outage, affects every spoke's lakehouse control path. The hub's backup, restore and availability requirements (ADR-111) therefore matter more than they did when each spoke held its own catalog.
- **Every Trino permission check crosses to the hub.** The added latency is unmeasured until §11 item 16.
- **The lakehouse bucket key is held on the hub as well as on its spoke.** Lakekeeper's copy is in OpenBao, but a compromise of Lakekeeper reaches every spoke's lakehouse data.
- **Shared trust boundaries:**
  - One lakehouse key per spoke makes Lakekeeper, Trino and OLake a cross-tenant trust boundary on that spoke. A prefix is a convention, not storage authorization, and this is not tenant storage-level isolation.
  - Stronger isolation needs per-tenant keys with bucket policies that allowlist only that key, or separate Hetzner projects.
  - The source subscription credential can decode its whole source database. It is trusted platform infrastructure.
- **Lakekeeper logs in to OpenBao with a password**, the platform's only non-Kubernetes login to OpenBao. It is confined to one user and one mount, rotated, audited and revocable, but it is a password that would grant Lakekeeper's access to whoever obtains it, until it is rotated.
- **Rotating that password interrupts Lakekeeper** until ESO delivers the new value and Lakekeeper restarts.
- **The slot job is an exception:** it is a job with a lock and a schedule, and its drift is repaired on that schedule.
- **Costs:**
  - Logical replication on `shared-cnpg` affects every tenant on the spoke, and its first enablement restarts `shared-cnpg`.
  - While the capability is on, every spoke runs Trino, OPA and `analytics-cnpg`, whether or not it hosts a data-enabled application.
  - Enabling a new data application on a spoke restarts Trino there.
  - Losing `analytics-cnpg` means a full reload.
  - The lakehouse capability is reconciled for many applications, unlike the one-caller capabilities, so hub-operator gains a reconciler of a new shape.

## Impact

- **The box's management values and environment-manager:** `capabilities.lakehouse`, gating the hub services, `lakekeeper-db` and the spokes' data plane.
- **The hub (`hub-core-services`):** Lakekeeper, OpenFGA, their gateway route at `lakehouse.<hubDomain>`, and `lakekeeper-db` as a boundary-02 descriptor gated by the capability, with retain-on-delete on every stateful resource.
- **hub-operator:** the lakehouse capability: catalog reconciliation, the spokes' technical clients, the capability state, and the deletion order at Disabled.
- **`spoke-catalog`:** Trino, OPA, `analytics-cnpg`, the slot job with its `Lease`, schedule and alerts, the lakehouse bucket credential, network policies, Trino's query-event listener and the Loki gateway, gated by the capability.
- **ADR-078 (addendum 11):** Loki runs multi-tenant on every cluster, and each data-enabled application has a query-event tenant on its spokes.
- **ADR-117:** a bounded exception to §4's Kubernetes authentication for hub identities, for Lakekeeper only.
- **The universal-tenant chart and the spoke's tenant pipeline:** each application's catalog, mapping, publication, subscription, OLake worker and maintenance jobs, from its `capabilities.lakehouse` declaration.
- **The `shared-cnpg` specification:** `wal_level=logical`, slot and WAL-sender limits, `max_slot_wal_keep_size`, and `pg_hba` rules for the replication roles.
- **The `TenantDatabase` composition (ADR-120):** the replication roles and their `CONNECT` grants.
- **OpenBao:** the hub-scope Lakekeeper administration credential; the `userpass` mount, its one user and Lakekeeper's key-value mount, under the §6 exception; spoke-scope technical clients and the lakehouse key; application-scope credentials for the reconciler and the executor.
- **Object storage and teardown:** a lakehouse bucket per spoke, included in `kakt teardown box`'s deletion and final check.
- **`kakt emu` (ADR-119):** `capabilities.lakehouse` keeps one implementation of the catalog reconciliation and the slot job.

## References

- ADR-014: Platform-Owned Stateful Infrastructure
- ADR-039: Platform Ownership Model
- ADR-040: Day-0 vs Day-1 Lifecycle Boundary
- ADR-041: Controller Responsibility Matrix
- ADR-043: Control Plane Authority Model
- ADR-066: The Platform Boundary
- ADR-078: The Observability Capability
- ADR-109: The Credit Authority
- ADR-111: Hub Succession and Reconstruction
- ADR-112: Each Platform Application Owns Its PostgreSQL Cluster
- ADR-113: The Billing Capability
- ADR-114: Destroying a Box and Proving What Went
- ADR-117: Self-Hosted Secret Management on OpenBao
- ADR-120: A Tenant Application Declares Its Databases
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
