# Request to the Kamarkat platform team: models that stay consistent with raw retention

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Concerns:** ADR-123 §3 (partitioning and retention) and §6 (builds), as used by the generated dbt project.
**Related:** `analytics-artefact-format-request.md`, item 5 (the retention ceiling).

## The problem

- The platform drops `raw.facts` partitions older than the declared `retentionDays`, by ingestion time (ADR-123 §3).
- A model set's build starts from a copy of its current schema (ADR-123 §6). So rows an incremental model wrote from facts that have since been dropped stay in the model set, with nothing to tell the model they're gone.
- Two things then go wrong for any application whose models are incremental:
  1. **An incremental build no longer equals a full rebuild.** A full rebuild reads only retained facts, while the incremental schema still holds rows from dropped ones. A new model set, or a rebuild after a failure, gives different results from the set it replaces.
  2. **Model data outlives the declared retention.** Rows derived from dropped facts stay in the model set indefinitely, beyond what the application declared.
- Correcting earlier results is the model provider's job (ADR-123 §6), and Waypoint's models already recompute affected entities. What they can't see is **which facts retention has removed since the last build.**

## What Waypoint needs

1. **The retention boundary of each build, in the dbt project.** A value telling the generated models that every fact below it has been, or may have been, dropped. Waypoint's models delete everything derived from earlier facts and recompute the entities they touched.
   - It must be comparable with something each fact carries in `source('kamarkat', 'facts')`, for example its ingestion time or partition.
   - It must be the boundary actually applied, not one computed from `retentionDays` and the clock, so builds and drops agree.
2. **The same boundary recorded with the build,** beside the watermark in `_build`, and readable by the application in `AnalyticsModelSet.status`. Waypoint states in each result how far back its facts reach.
3. **Dropped facts visible as a set, not only a bound.** Either a source like `facts_since_last_build` holding the keys dropped since the previous build, or a guarantee that drops only ever remove whole ingestion-time ranges below the boundary in item 1. Waypoint needs one of the two to know which entities to recompute.

How you provide these is your decision.

## Acceptance

- Land facts across more than `retentionDays` of ingestion time in `kakt emu`, with retention shortened for the test, and build after each partition drop.
- A model set built incrementally through those drops, and a new model set built from scratch at the same watermark, return identical results for every model.
- The build record and the model set's status name the retention boundary each build used.

## Questions

1. Is retention applied before a build reads its sources, after, or independently? Waypoint needs to know whether a build can see a fact that is dropped while it runs.
2. Does dropping a partition ever happen during a build, and if so, which boundary does that build report?
3. Will this hold identically in `kakt emu` and on clusters, like the watermark?
