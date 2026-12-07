# ADR-121: An application declares its own authorizer

**Date:** 2026-12-07
**Status:** Accepted (implementation pending)
**Relates to:** ADR-074 (Waypoint: OpenFGA per application), ADR-117 (OpenBao), ADR-118 (the lakehouse's own OpenFGA), ADR-120 (tenant databases)

## Context

- **Waypoint needs a relationship-based authorizer of its own** (Waypoint ADR-074). It holds the application's own authorization model and tuples, and it is called on every request the application authorizes.
- **The platform has no way to give an application one.** The only OpenFGA in the design is the lakehouse's, on the hub. It belongs to Lakekeeper, it is shared by every data-enabled application, and it exists only while the lakehouse capability is enabled.
- **An application can now declare several databases** (ADR-120), each with its own role, pooler and credential. A store for an authorizer is one of them.
- **OpenFGA runs through a transaction-mode pooler.** OpenFGA 1.14.2 was verified against CNPG's PgBouncer 1.25.2 in transaction mode, which keeps prepared statements by default (`max_prepared_statements` 200), with one and with two instances sharing one server connection. Its schema migration needs a direct session.
- **Waypoint already reads three settings:** the API URL, the API token and the maximum tuples per write (`OPENFGA_API_URL`, `OPENFGA_API_TOKEN`, `OPENFGA_MAX_TUPLES_PER_WRITE`).

## Decision

**An application that needs an authorizer declares it in its own values, naming one of its declared databases as the store and the workloads allowed to call it. The platform runs one OpenFGA instance for that application, in the application's namespace, on every managed cluster the application runs on. The instance belongs to the application and is operated by the platform.**

### 1. The declaration

- **`capabilities.openfga`** in the application's values, with two fields:
  - the key of the database that stores it, which must be one of the application's `databases` (ADR-120);
  - the workloads allowed to call it, at least one.
- A declaration naming an undeclared database, naming no workload, or naming a workload the application doesn't have fails rendering with an error naming the field.
- **There is no box-level switch.** The instance is the application's, like its database; a box doesn't select it.
- An application declares at most one authorizer.

### 2. What the platform runs

- **Placement:** rendered by the universal-tenant chart into the application's namespace, on each managed cluster the application runs on. It is a platform-owned workload: the application configures it only through the declaration.
- **Version:** OpenFGA is pinned by digest, at the same exact 1.14.x as the lakehouse's (ADR-118 §1), with a maximum of 100 tuples per write. One version is supported across the platform.
- **Size:** one replica in `dev`, sized per environment from the platform's provider values.
- **Store:** PostgreSQL, in the declared database.
  - The server connects through the database's pooler, using the pooled URL of the database's credential (ADR-120 §2).
  - The schema migration runs as a Job before the server starts, over the direct connection fields, under the database's own role. The server doesn't start until the migration succeeds.
  - The pooler keeps prepared statements, with `max_prepared_statements` set explicitly to 200 in the `TenantDatabase` composition, so that no change of default removes them.

### 3. Authentication and network

- **A pre-shared key.** Hub-operator generates one per application at the application's OpenBao scope, field `openfga-api-token`, and reports the application not ready if it is missing; no key is substituted.
- **Delivery:** ESO delivers the key to the OpenFGA server and to the declared workloads, and to no other workload.
- **Network:**
  - only the declared workloads reach OpenFGA's HTTP port;
  - its metrics port is reachable only from Alloy, and its gRPC port from nothing outside the instance;
  - it is never exposed through a gateway.

### 4. What the application receives

- A ConfigMap `<appId>-openfga`, holding `OPENFGA_API_URL` and `OPENFGA_MAX_TUPLES_PER_WRITE`.
- A Secret `<appId>-openfga-token`, holding `OPENFGA_API_TOKEN`.
- The names match what Waypoint already reads.

### 5. Lifecycle

- **Removing the declaration** removes the instance, its key and its delivery. The database is not removed: it is governed by its own declaration (ADR-120), so the tuples survive until the application removes that database too.
- **Restore:** the authorizer's data is the declared database, backed up and restored with `shared-cnpg` (ADR-014). The authorization model and tuples restore to the database's recovery point.

### 6. Observability

Metrics are scraped. Alerts fire when the instance is down, when its migration fails, and when its datastore errors exceed the platform's threshold.

### Alternatives considered

- **One shared OpenFGA for every application, with a store each.** Rejected: one application's load and outage would reach every other, and every application's key would reach one server holding every application's tuples.
- **Reusing the lakehouse's OpenFGA.** Rejected: it belongs to Lakekeeper, runs on the hub, exists only with the lakehouse, and would put every authorization check of every application across the hub.
- **Connecting the server directly to `shared-cnpg`.** Rejected: ADR-120 gives every database a pooler, and OpenFGA was verified to run through it.

## Ownership

| Resource Class | System of Record | Lifecycle Owner | Reconciler | Consumer | Phase |
|---|---|---|---|---|---|
| Authorizer declaration (`capabilities.openfga`) | The box's GitOps repository (tenant values) | Tenant application | ArgoCD (universal-tenant chart) | The managed cluster's GitOps | Day-1+ |
| OpenFGA instance, its migration Job, Service, NetworkPolicy, ConfigMap | The managed cluster's GitOps | Platform | ArgoCD | The declared workloads | Day-1+ |
| Authorizer store | The declared database in `shared-cnpg` (ADR-120) | Tenant application | `TenantDatabase` composition, CNPG | OpenFGA | Day-1+ |
| Authorization model and tuples | The authorizer store | Tenant application | The application | OpenFGA | Day-1+ |
| API key | OpenBao, the application's scope | Platform | Hub-operator (generation), ESO (delivery) | OpenFGA, the declared workloads | Day-1+ |

## Consequences

### Positive

- An application gets an authorizer isolated by instance, database, role, key and network from every other application's.
- Waypoint receives the settings it already reads, so it changes only its values.
- One OpenFGA version is supported across the platform.

### Negative

- Each declaring application runs one more workload on every managed cluster it runs on, and its database's pooler serves one more client.
- OpenFGA's upgrades are the platform's, for every declaring application at once.
- A pre-shared key is a long-lived credential. It is rotated by hub-operator and delivered by ESO, and a rotation restarts the server.

## Impact

- **The universal-tenant chart and the `AINativeSaaS` XRD:** the declaration and its refusals; the instance, its migration Job, Service, NetworkPolicy, ConfigMap and ExternalSecrets.
- **The `TenantDatabase` composition:** `max_prepared_statements` set explicitly on every pooler.
- **Hub-operator:** the per-application API key.
- **The component catalogue:** OpenFGA's entry names this ADR as well as ADR-118.
- **Waypoint:** its values declare `capabilities.openfga` with its `authz` database and its `sdk` workload.

## References

- ADR-014: Platform-Owned Stateful Infrastructure
- ADR-074 (Waypoint): OpenFGA per application
- ADR-117: Self-Hosted Secret Management on OpenBao
- ADR-118: A Governed Iceberg Lakehouse: Catalog on the Hub, Data on Each Spoke
- ADR-120: A tenant application declares its databases
- OpenFGA PostgreSQL datastore: https://openfga.dev/docs/getting-started/setup-openfga/configure-openfga
