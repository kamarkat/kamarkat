# Follow-up request to the Kamarkat platform team: three needs from building against ADR-123

**From:** Waypoint product team.
**Date:** 2026-12-09.
**Replies to:** `analytics-platform-response.md` (ADR-123, revision 5).
**Waypoint decision this serves:** Waypoint ADR-077, aligned to ADR-123 on 2026-12-09.

We accept the contract in your reply. Aligning ADR-077 to it surfaced three needs it doesn't yet meet. How you meet them is your decision; below is what Waypoint needs to be able to do.

## 1. Admitting artefacts whose source repositories are in customers' own organisations

**What we found**

- Waypoint's business repositories are created at runtime in **each customer's own GitHub organisation**, through the customer's GitHub App installation. There is no single organisation they share.
- So the source-repository rule in ADR-123 §4a (a host and one organisation path) can't describe them, and the list of organisations grows with Waypoint's customers.

**What Waypoint does about trust**

- Waypoint declares one builder: its analytics builder workload, using the builder-workload form.
- The builder never trusts the customer's CI. It regenerates the artefact from the release Waypoint has verified, refuses unless the digest matches the one CI published, and only then signs it and its provenance.

**What we need**

- Our declared builder's artefacts admitted when their provenance names a source repository on a declared Git host (`github.com`), in any organisation.
- The builder stays the trust anchor, as ADR-123 already says ("the builder is trusted, not each source repository"). Every other §4a check stays as it is: the signature, the provenance subject digest, the confinement of the contents, and the contract.

**Acceptance**

- An artefact signed by our builder, with provenance naming a repository in an organisation never declared before, is admitted.
- The same artefact signed by any other identity is refused.

## 2. The generated dbt project needs the build's watermark bounds

**What we found**

- ADR-123 §6 leaves correcting earlier results to the model provider. Waypoint does it per entity: each build recomputes the entities referenced by facts landed since the previous build (ADR-077 §4).
- For that, the generated models must know both bounds of the build: the facts with `ingested_xid` at or above the previous build's watermark, and below this build's.
- ADR-123 says a build "includes exactly the facts with `ingested_xid < W`", but not how the generated SQL obtains W, or the previous W.

**What we need**

- A documented way for a generated dbt project to read, during a build:
  - this build's watermark W;
  - the watermark of the build it starts from, or a statement that there is none (the first build).
- The bounds must be the same ones the platform records in `_build`, so a result's `watermark` member and the models agree.

**Acceptance**

- Two builds in sequence: the second build's models see exactly the facts landed between the two watermarks as new, and both bounds equal the recorded `_build` watermarks.

## 3. The ingestion workload needs each fact's landing transaction id

**What we found**

- Waypoint records a closed window's result only when the build it read includes every fact recorded up to the window's closure deadline (ADR-077 §9).
- To check that, Waypoint compares a result's watermark with the transaction id each fact landed in. The ingestion role can only call `raw.append`, and can't read `raw`.

**What we need**

- `raw.append` returns the `ingested_xid` it recorded for the fact, in a form comparable to the `watermark` member a query returns.
- For a repeated key with the same digest, which lands nothing, it returns the id the fact originally landed with.

**Acceptance**

- A fact appended, then a build: the build's watermark is above the returned id, and the fact is in its results.
- A repeated append of the same key and digest returns the original id.

## Questions

1. Do these change anything in the Stage 1 scope, or the order you'll deliver it in?
2. For item 2, will the bounds be the same in `kakt emu` and on clusters? ADR-123 §9 lists the watermark as identical.
