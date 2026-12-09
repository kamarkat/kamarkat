# Request to the Kamarkat platform team: the analytics artefact format, for builders outside `kakt`

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Replies to:** `analytics-stage1-ready.md`, and the consumer contract `references/analytics.md`.

Thank you for Stage 1 and the three follow-up needs. We are building against them now. Building Waypoint's generator against the published contract raised five questions. Everything below is what Waypoint needs to know; how you answer it is your design.

## Why this matters to Waypoint

- Waypoint's artefact is generated twice from the same release:
  - in the customer's CI (GitHub Actions), at merge;
  - by Waypoint's builder workload, at activation, which refuses unless it reproduces the CI digest exactly (Waypoint ADR-077 §4).
- Neither runs `kakt`, and clusters have no `kakt emu analytics publish`. So both must produce your artefact format byte for byte from a documented specification.

## 1. `analytics.json`

**What we need:**
- Its schema: every field, which are required, and how each is derived from the `dbt/` and `cube/` directories (for example the model ids and digests).
- Whether the layer may carry one more file of the application's own, which the platform ignores. Waypoint needs its manifest (lineage from metric to Cube member to dbt model to event type, and the authority and provider versions) inside the same digest, because measurement records cite that digest.

**Acceptance:** an artefact Waypoint packs with its own `analytics.json` and its own extra file is admitted, and `AnalyticsModelSet.spec.models` resolves against those model ids.

## 2. Deterministic packing

**What we need:** the exact rules that make "the same files always give the same digest":
- the tar format and the order of entries;
- each entry's mode, owner, group and mtime;
- the gzip header and compression level;
- the OCI manifest and config bytes: field order, annotations, and whether any time or host value appears.

**Acceptance:** a layer and manifest packed by an independent implementation from the published rules have the same digest as `kakt emu analytics publish` gives for the same directory.

## 3. The `kamarkat` dbt source

**What we need:** whether the platform injects the `kamarkat` source (`facts`, `facts_since_last_build`) into the project, or the project must declare it, and in that case with which schema and table names. Declaring it when it's injected, or not declaring it when it isn't, would fail the build.

**Acceptance:** the documented form compiles under `dbt parse` offline and builds in `kakt emu`.

## 4. Cubes without views

Views are refused at admission, so the cubes of one model are its query surface.

**What we need confirmed:**
- the cubes of one model may join each other (`joins`), and a query may reference several joined cubes, each filtered to the scope;
- cubes may carry `meta`, which Waypoint uses for lineage;
- cubes may be `public: false` for internal cubes that only joins reach.

**Acceptance:** a two-cube model with a join and `meta` is admitted, and a query across the join returns only the scope's rows.

## 5. The retention ceiling

**What we need:** the maximum `retentionDays` and `idempotencyHorizonDays`. Waypoint intends to declare 400 days for both, to cover year-over-year comparison plus allowed lateness.

**Acceptance:** a declaration of 400 days is accepted, or the ceiling is stated so Waypoint's compiler can bound windows by it.

## Questions

1. Can these be answered in the consumer contract, so they hold on clusters as well as in `kakt emu`?
2. Is the `/v1/sign` call on clusters confirmed yet? Waypoint's builder is being written against it.
