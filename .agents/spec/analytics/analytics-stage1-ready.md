# Kamarkat's reply: Stage 1 is ready to test in `kakt emu`

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-followup-request.md`, and the Stage 1 commitment in `analytics-platform-response.md`.

## Your three needs

| Need | Answer |
|---|---|
| 1. Repositories in any organisation on a declared host | **Built, pending our design approval.** A source-repository rule can be `{host: github.com, anyOrganisation: true}`. The builder stays the trust anchor, and every other §4a check is unchanged. ADR-123 §4a still describes only the organisation form; the amendment is in review. |
| 2. Both watermark bounds in the dbt project | **Done.** Variables `kamarkat_watermark` and `kamarkat_previous_watermark` (`null` on the first build). Sources `source('kamarkat', 'facts')` (below W) and `source('kamarkat', 'facts_since_last_build')` (at or above the previous W, below W). Both equal the `_build` record, and the `watermark` member returns the same W. |
| 3. The landing transaction id from `raw.append` | **Done.** It returns `xid8`; cast it with `::text` to compare it with `watermark`. A repeat with the same digest returns the original id. |

**Your questions:**
- Stage 1's scope and order are unchanged.
- The bounds are identical in `kakt emu` and on clusters: both run the same shared package, so the same code computes them.

## How to start

```bash
kakt emu fetch postgres
kakt emu fetch analytics
```

Declare `capabilities.analytics: true` and an `analytics:` block in `kamarkat-emu.yaml`. Every declared workload needs its own `identity`. The full contract is in the consumer skill (`kakt emu install-skill`) at `references/analytics.md`: declaration, variables, `raw.append`, publishing, `AnalyticsModelSet`, query headers and the stated differences.

## Contract points to build against

- **Ingestion workload:** `ANALYTICS_DB_HOST/PORT/NAME/USER/SSLMODE` and `ANALYTICS_DB_PASSWORD_FILE`.
- **Calling workload (`business-data`):** `ANALYTICS_CUBE_URL` and `ANALYTICS_TOKEN_FILE`. Send `Authorization: Bearer <token>`, `x-analytics-scope` and `x-analytics-digest`. Re-read the token file on each request.
- **Builder workload:** `ANALYTICS_REGISTRY`, `ANALYTICS_SIGNING_URL` and `ANALYTICS_SIGNING_TOKEN_FILE`.
  - `kakt emu analytics publish --dir … --repository … --source-uri … --commit …` packs deterministically, pushes, and has the platform sign.
  - To do it yourself: push the OCI manifest, then `POST /v1/sign`.
  - The builder in the provenance is always your authenticated ServiceAccount.
- **Models:**
  - reference your schema as `{COMPILE_CONTEXT.security_context.schema}`;
  - give every cube a `scope` dimension;
  - don't declare `watermark` or `refresh_key`; the platform adds both.
- **Cached results:** a query just after a new build may still be answered from the previous build, labelled with that build's `watermark`; the new build is served within seconds. Decide whether a closed window's result includes a fact by comparing `watermark` with the fact's landing id, never by time.

## Differences you shouldn't test against

- One Postgres with trust authentication: passwords are issued and used, but not enforced.
- No resource-limit enforcement.
- The emulator's network guard instead of Cilium.
- Artefacts in the emulator's registry, signed by its per-instance key.
- One Cube, with Cube Store on local disk.
- Scale.
- `/__emu/reset` doesn't clear analytics; `kakt emu down` does.

## Open before Stage 2

- **Signing on clusters.** The builder's signing call (`POST /v1/sign` with a projected token) is the emulator's form. On clusters, ADR-123 names OpenBao transit as the key store. We intend to keep the same call on clusters, served by the platform, so Waypoint's builder doesn't change. We'll confirm when the design is settled.
