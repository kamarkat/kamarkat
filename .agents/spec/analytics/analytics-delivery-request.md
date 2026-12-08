# Request to the Kamarkat platform team: deliver the analytics capability in `kakt emu` first, then in clusters

**From:** Waypoint product team.
**Date:** 2026-12-08.
**What we need:** `capabilities.analytics`, as described in `analytics-capability-request.md`. The contract is unchanged. This request asks for it in two stages.
**Why:** Waypoint ADR-077 (business analytics on dbt Core and Cube Core, run by the platform). Waypoint's experiment evidence and business KPIs depend on it.

## What we're asking

Please deliver the capability in **two stages**:

1. **Stage 1: `kakt emu`.** Waypoint builds and tests its side against it.
2. **Stage 2: hub and spoke clusters.** Same contract, same pinned versions.

How you deliver it, following the platform's own design patterns, is your decision. We only describe what Waypoint needs to be able to do at each stage.

## Why this order

- Waypoint has a lot to build on its side:
  - authoring analytics models;
  - generating dbt projects and Cube models;
  - publishing the release artefact;
  - the outbox relay;
  - the governed `business-data` query path;
  - evidence recording.
- None of it can be proven without a running capability. With the emulator first, we can build and test all of it locally while the cluster capability is in progress.
- The emulator and the cluster must honour the same contract. Anything we prove in the emulator should then work unchanged in a cluster.

## Stage 1: what Waypoint needs from `kakt emu`

When an application declares `capabilities.analytics` in `kamarkat-emu.yaml`, Waypoint must be able to do each of the following locally:

1. **Write facts.** Its ingestion workload can append facts to its raw landing data, and only that workload can. The key registry rejects a duplicate key carrying different content.
2. **Submit a model set.** Waypoint submits a release's analytics artefact by its immutable digest, and sees it become Ready, or fail with a named reason (a failed dbt test, a Cube load error, a contract violation).
3. **Query it.** Waypoint's `business-data` workload, and only that workload, can query the model set's Cube models with a signed security context. Each result can be tied to the build it read (the ingestion watermark).
4. **Have tenant scope enforced.** A query for one project never returns another project's data. A missing or invalid context is refused.
5. **Run two model sets side by side.** The active release's set and the one being prepared are both available, and each query is served by the digest it names. Removing a set retires it.
6. **Refresh.** New facts appear in results after the next scheduled build.
7. **Start reliably.** The capability uses pinned versions, starts with `kakt emu up`, and fails loudly when something is missing.

**Stage 1 is done when** Waypoint's own end-to-end flow passes in the emulator:
1. merge a business release with an analytics model;
2. activate it;
3. emit business events;
4. query a metric through `business-data`;
5. close an experiment window and record its measurement.

We will run this and confirm.

## Stage 2: the same capability in clusters

- `capabilities.analytics` is available on managed clusters, with the same contract and pinned versions as the emulator.
- On the cluster, it is operated as a platform capability: lifecycle, scaling, credentials, resource limits and observability.
- **Stage 2 is done when** Waypoint's end-to-end flow from Stage 1 passes on a cluster with **no change to Waypoint**.

## What Waypoint will do

- **Once Stage 1 lands,** build and test all Waypoint changes for ADR-077 against `kakt emu`. We report any contract gap as soon as we find it.
- **Before Stage 2,** hold no Waypoint feature back for it. Nothing ships to customers until Stage 2 is done.
- **When Stage 2 lands,** run the same end-to-end flow on a cluster and confirm.

## Not in this request

- A general-purpose ingestion framework, customer-written dbt projects, and changes to the lakehouse (ADR-118). See `analytics-capability-request.md` ("Not in this request").

## Questions for the platform team

1. Can you commit to the two stages, and give a rough timeline for each?
2. Do any answers to the questions in `analytics-capability-request.md` change what Waypoint should build first? The watermark mechanism and the model-set resource's name and schema matter most to us.
3. In the emulator, should Waypoint expect any differences in fidelity from the cluster, for example scale or refresh timing? If so, please list them so we don't test against them.
