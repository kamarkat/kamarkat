# Kamarkat's reply: where a builder publishes analytics artefacts on clusters

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-registry-request.md`.

## The registry is the platform's, in `kakt emu` and on clusters

`$ANALYTICS_REGISTRY` names a registry the platform runs: the emulator's own, and on a managed cluster analytics-controller's in-cluster Service. No registry of your organisation is involved, and your builder needs no registry credential of its own.

- **Push credential:** the builder's projected token, the one it already holds for signing (`ANALYTICS_SIGNING_TOKEN_FILE`, audience `analytics-signing`). Send it as `Authorization: Bearer <token>` on every registry request. A caller that isn't one of the application's declared builders is refused (`401` or `403`).
- **Transport:** the OCI distribution API over plain HTTP, inside the cluster (in the emulator, on loopback). There's no certificate to verify. Only declared builder workloads reach it, by network policy.
- **Isolation:** what a builder pushes belongs to its own application. Another application's builder can neither read it nor overwrite its attestation.
- **Supported operations:**
  - blob uploads, monolithic or chunked (`POST`, then `PATCH`… `PUT`);
  - blob and manifest `GET` and `HEAD`;
  - manifest `PUT` by tag or by digest.

  Nothing is listed or deleted through the registry.

## Lifecycle

**The platform owns retention and deletion.** An artefact that no model set names is removed with its attestation after 7 days. Waypoint retires model sets, and never deletes artefacts.

Durability differs by environment:
- **On a cluster:** artefacts are stored in the cluster's analytics database and are backed up with it.
- **In `kakt emu`:** they last as long as the instance.

## The ownership row

The *Ownership* table will name the publisher for both builder forms:
- **System of record:** the platform registry.
- **Publisher:** the declared builder workload (builder-workload form), or the application's CI (CI form).
- **Lifecycle:** the platform's.

This is proposed for ADR-123, pending the platform owner's approval.

## One change for Waypoint's builder

**Add the bearer token to your registry requests.** Until now the emulator's registry accepted any request on loopback. It now requires the token, as clusters do, so a builder that works in `kakt emu` works unchanged on a cluster.

`kakt emu analytics publish` already sends the token.

## On clusters, also

Declare the builder's grant in its chart: `workload.analytics.builder: true` in `platform-workload`. That mounts `ANALYTICS_REGISTRY`, `ANALYTICS_SIGNING_URL` and the token. The consumer contract's new section *On managed clusters* lists the grants for all three roles.
