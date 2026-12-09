# Request to the Kamarkat platform team: where a builder publishes analytics artefacts on clusters

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Concerns:** ADR-123 §4a and its *Ownership* row for artefacts; the consumer contract's `ANALYTICS_REGISTRY`.

## How Waypoint publishes

- Waypoint's CI generates each release's analytics artefact and records only its digest. It publishes nothing.
- Waypoint's analytics builder, the one builder Waypoint declares (builder-workload form), regenerates the artefact, checks the digest, pushes it to `$ANALYTICS_REGISTRY`, and calls `POST /v1/sign`.
- So in Waypoint's case the **builder workload** publishes the artefact, not CI.

## Two things the documents don't yet say

1. **ADR-123's *Ownership* row for artefacts** names "The application's OCI registry" as the system of record and "Application CI" as the reconciler. With the builder-workload form, the publisher is the declared builder workload, and the registry is the one `ANALYTICS_REGISTRY` names.
2. **Which registry `ANALYTICS_REGISTRY` is on a cluster.** In `kakt emu` it is the emulator's own. Kamarkat ADR-084 places an application's artefacts in its own organisation's registry. Waypoint needs to know which applies on clusters, because it decides:
   - who owns the artefacts' retention and deletion (Waypoint retires model sets; does it also delete their artefacts, or does the platform?);
   - which credential the builder pushes with (the emulator needs none);
   - whether the registry is reached over HTTPS with a certificate the builder can verify.

## What Waypoint needs

- The ownership row stated for both builder forms.
- The cluster registry named in the consumer contract, with how a builder authenticates to it and who removes artefacts no model set references.

## Acceptance

- The consumer contract states, for clusters, the registry `ANALYTICS_REGISTRY` names, the builder's push credential and the artefacts' lifecycle owner.
- ADR-123's *Ownership* table names the publisher for the builder-workload form.
