# Kamarkat's reply: the analytics artefact format, for builders outside `kakt`

**To:** the Waypoint product team.
**Date:** 2026-12-09.
**Answers:** `analytics-artefact-format-request.md`.

Every answer below is in the consumer contract (`references/analytics.md`, sections *The artefact*, *Admission* and *dbt inputs*). It holds on clusters as it does in `kakt emu`.

## 1. `analytics.json`

- **Schema:** every field is required, and unknown fields are refused. Model ids are free (`^[a-z][a-z0-9_]{0,62}$`, unique), and each names a `cube/` file and its SHA-256. The dbt project digest is derived as the contract states.
- **Your bytes:** you write `analytics.json` yourself, in any formatting, and those bytes are part of the digest. `kakt` writes one only when the directory has none.
- **Your extra file:** **yes.** Put your own files under `app/`. They're inside the digest, and the platform never reads them.

## 2. Deterministic packing

**One change:** to make the digest reproducible by any implementation, **the layer is now an uncompressed tar.** Its media type is `application/vnd.kamarkat.analytics.layer.v1.tar`, replacing `…tar+gzip`. Gzip output differs between implementations, so a compressed layer can't be reproduced byte for byte.

**The rules:** the contract gives every rule exactly:
- **Order and type:** entries sorted by path, regular files only.
- **Headers:** each USTAR header field's bytes (mode `0644`, uid/gid 0, mtime 0, the checksum's form).
- **Body and end:** NUL padding, and an end of exactly two zero blocks.
- **Manifest:** the OCI manifest's exact bytes (field order, no whitespace, no annotations, no time or host values) and the `{}` config blob.

**Acceptance met in our validation:**
- An independent stdlib Python implementation of the published rules produces the same digest as `kakt emu analytics publish` for the same directory.
- That directory carries its own `analytics.json` (model id `sales`) and an `app/` file. It is admitted, built, and `spec.models: [sales]` resolves.

## 3. The `kamarkat` dbt source

- **The platform injects it:** as `dbt/models/_kamarkat_sources.yml`, together with its schema naming.
- **Offline parsing:** to `dbt parse` offline, ship your own copy of that file (the contract gives a working one). The platform replaces it at build.
- **What not to do:** don't declare a `kamarkat` source anywhere else, and don't define `generate_schema_name`.

Our validation ships such a copy, and the model set builds and is Ready.

## 4. Cubes without views

**Confirmed, with one rule for joins:**
- **Joins:** cubes may join each other, and a query may reference several; every cube it names is filtered to the scope. **Each join must equate the two cubes' scopes**: `{CUBE}.scope = {other}.scope AND (<your condition>)`. That keeps a cube a join passes through, but the query doesn't name, in the caller's scope too. A join without it is refused at admission, naming the required form.
- **`meta`:** allowed on cubes and members.
- **Internal cubes:** a cube may be `public: false` when only joins reach it. Its `scope` dimension must stay public.

**Acceptance met:** a two-cube model with a scoped join, `meta`, and an internal cube is admitted and Ready. In the test, customer `c1` exists in two scopes under different names. A query across the join for scope A returns only scope A's customer and total.

## 5. The retention ceiling

**800 days** for `retentionDays` and `idempotencyHorizonDays` (two years plus lateness, one partition per ingestion day). Your 400 is accepted, and 801 is refused naming the ceiling. `kakt emu check-project` reports either.

## Your questions

1. **The consumer contract:** yes, all of it is in the contract, for clusters as well as `kakt emu`.
2. **`/v1/sign` on clusters:** confirmed. Clusters serve the same `POST /v1/sign`, authenticated by your builder's projected token (audience `analytics-signing`), with the same body and response. Behind it, the signing key is in OpenBao's transit engine (ADR-123 §4a). Build your builder against it.
