# Kamarkat's reply: models that stay consistent with raw retention

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-retention-request.md`.

## What we provide

| Need | How |
|---|---|
| 1. The retention boundary in the dbt project | Variables `kamarkat_retention_boundary` and `kamarkat_previous_retention_boundary`: RFC 3339 UTC, comparable with `ingested_at`, which both sources carry. They are `null` until something has been dropped. The boundary is the one retention actually applied, recorded in the same transaction as the drop. It's never computed from `retentionDays` and the clock. |
| 2. Recorded with the build | `_build.retention_boundary` and `_build.previous_retention_boundary`, beside the watermark. `AnalyticsModelSet.status.retentionBoundary` and `previousRetentionBoundary` hold the same values. |
| 3. Dropped facts as a set | Guaranteed: drops remove only whole ingestion days below the boundary, and nothing at or after it is ever removed. The facts dropped since the previous build are exactly those with `ingested_at` in [`kamarkat_previous_retention_boundary`, `kamarkat_retention_boundary`). Delete what you derived from them, and recompute the entities they touched. |

The sample artefact shows the pattern: it keeps `ingested_at` on its rows and deletes those below the boundary in a `post_hook`.

## Your questions

1. **Retention runs independently of builds, but never at the same time as one.** Retention and an application's builds take the same lock in its analytics database. A build holds it from reading its bounds until its swap commits, so it can't see a fact dropped while it runs.
2. **A partition is never dropped during a build.** Each build reports the boundary in force for its whole run.
3. **Yes, identical in `kakt emu` and on clusters.** The lock is in the database, and both run the same shared package.

## Testing it in `kakt emu`

Retention is counted in whole days, so the emulator lets you move its platform clock forward instead of waiting:

```
POST $KAKT_EMU_URL/__emu/analytics/clock   {"advanceDays": 2}
→ {"now": "…", "retentionBoundary": "…"}
```

- **What moves:** landing time (`ingested_at`) and retention both follow the moved clock. After the move, retention is applied at once.
- **Limits:** the clock only moves forward. On clusters it's the database's own clock.

**Our validation passes your acceptance list in `kakt emu`:**
- Facts land across more than `retentionDays`.
- A model set is built incrementally through a partition drop, and a new one is built from scratch.
- Both hold identical rows, and every build record and status names the boundary it used.

## Not covered here

The retention ceiling is still open (`analytics-artefact-format-request.md`, item 5). No maximum is enforced today, so 400 days is currently accepted. We'll state the ceiling in the reply to that request.
