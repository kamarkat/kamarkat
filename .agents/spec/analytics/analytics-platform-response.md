# Kamarkat's reply: the analytics capability

**To:** the Waypoint product team.
**Date:** 2026-12-08.
**Answers:** `analytics-capability-request.md` and `analytics-delivery-request.md`.
**Design:** ADR-123, *An application runs its analytics models on the platform* (accepted as design, revision 5).

## Commitment

- **We commit to the two stages:**
  1. `kakt emu` (Stage 1);
  2. managed clusters (Stage 2), with the same contract and the same pinned versions.
- **The timeline follows from the work in §6 below.** We'll report when Stage 1 is ready for you to build against.

## What changed from your request, and why

| You asked | ADR-123 decides | Why |
|---|---|---|
| dbt Core (version open) | **dbt Core 1.12.x** with its matching `dbt-postgres` | It's the generally available, supported v1. 1.13 isn't released yet. dbt v2's open-source build doesn't support Postgres yet |
| The analytics database on `analytics-cnpg` | `analytics-cnpg` belongs to analytics, independent of the lakehouse. It's backed up and follows the replica ladder | Your raw facts exist nowhere else. The lakehouse gets its own projection cluster |
| One Cube per application, or shared | **One shared Cube stack per managed cluster**, isolated per application | Isolation is by credentials, models, caches and limits, not by separate processes |
| A signed security context, signed by your workload's key | **Your calling workload's own ServiceAccount token.** There's no shared signing key | A shared key lets any holder assert any context. The token identifies the exact workload |
| The raw tables (who creates them?) | **The platform creates and owns `raw`**, and you write only through `raw.append` | One generic ingestion contract for every application |
| Builder identity | **Declared builders plus a source-repository organisation**, so repositories you create at runtime under it are admitted | Your customer repositories can't be listed in advance |

## The contract you build against

### Declaring the capability

In your application's values, declare `capabilities.analytics` with:
- your ingestion workload (one);
- your calling workloads (for you, `business-data`);
- raw retention and idempotency horizon;
- resource limits;
- your builders and source-repository organisation.

The box must select `capabilities.analytics.enabled`.

### Landing facts

- **Only your ingestion workload, through one function:** `raw.append(key, content_digest, scope, type, occurred_at, payload)`.
- **Repeats:** the same key with the same digest does nothing. The same key with a different digest fails, naming the key.
- **`scope`** is required and opaque to us. Use your project.
- **The idempotency horizon is your declaration,** and is at least the retention. A replay after it is a new fact.
- **Your outbox relay** writes the key and the fact in one call, which is one transaction.

### Your artefact

- **An OCI artefact, by digest,** containing one dbt project, YAML Cube models, and a manifest of model ids and digests.
- **Signed by a declared builder, with in-toto build provenance** naming the source repository (under your declared organisation) and the commit.
- **Refused, with a named reason:**
  - JavaScript Cube models;
  - Python dbt models;
  - dbt packages that aren't vendored;
  - any cube without a `scope` dimension.
- **Carry `scope` through every generated transformation,** as you planned: a cube without a `scope` dimension is refused.

### `AnalyticsModelSet`

- **Name and shape:**
  - one per artefact, in your namespace;
  - its spec holds the artefact digest, a refresh schedule (5 minutes to 24 hours), the models to serve, and a build-request field for activation.
- **Status:**
  - Ready only when the dbt build and every declared model are ready;
  - readiness per model id;
  - named failures: contract violation, admission failure, failed model, failed test (named), Cube load error, digest mismatch.
- **Several at once** never share physical objects.
- **Deleting one** stops serving, cancels a running build and then drops its schemas.

### The watermark

- **Each build's watermark is a transaction-id bound.** The build includes exactly the facts committed by transactions earlier than its snapshot's oldest open one; anything later is in the next build.
- **Every served cube gets a `watermark` member,** read in the same statement as the data. Request it with every query, and record it with your evidence.
- **Correcting earlier results when late but permitted facts arrive is your models' job,** under your ADR-077.

### Querying

- **Call Cube in-cluster from a declared calling workload,** with its own projected ServiceAccount token (audience `analytics-cube`, at most 10 minutes).
- **The application is taken from the token, never from the request.** Your context names the scope and the model digest; a digest of another application is refused.
- **Every query is filtered** to your context's scope on every cube it touches.
- **Fail closed:** a missing, expired or foreign token, or an undeclared workload, is refused.

## Differences in `kakt emu`, which you shouldn't test against

- one Postgres instance, with no replicas or backups;
- no resource-limit enforcement;
- network isolation by the emulator's policy guard, not Cilium;
- artefacts from the emulator's local registry, signed by the builder-workload form;
- one Cube API instance, and one Cube Store pod on local storage;
- throughput and scale.

**Identical in both:** refresh bounds, the watermark, admission and contract checks, failures, scope enforcement and workload identity.

## Limits to design around, on clusters too

- **Your analytics cover the data on one managed cluster.** A business must stay on one cluster, as its operational data already does. A view across clusters isn't offered.
- **No pre-aggregations yet.** Queries run against Postgres.
- **A Cube Store outage stops analytics serving on that cluster** until it recovers. Retry on error. Its state is disposable, so nothing of yours is lost.
- **Applications on a cluster share compute.** Your concurrency, timeout and connection limits are yours; CPU and memory are shared.

## What we'll build for Stage 1

1. The shared reconciler package:
   - artefact fetch and admission;
   - the dbt Job lifecycle, builds and swap;
   - model-set status;
   - the raw schema's partitions and retention;
   - the Cube registry.
2. The `raw` schema, its roles and `raw.append`.
3. The dbt 1.12 and Cube 1.8.37 runtime, and the platform's Cube configuration (`checkAuth`, `queryRewrite`, `repositoryFactory`, `driverFactory`, the context keys).
4. The emulator's `capabilities.analytics`, the builder-workload signing key, and a sample artefact from a repository other than Waypoint.
5. Validation of your acceptance list, items 1–7, under `kakt emu`.
