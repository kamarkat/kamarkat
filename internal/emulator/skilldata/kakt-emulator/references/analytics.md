# Analytics (`capabilities.analytics`, ADR-123)

An application lands facts in a platform-owned `raw` schema, publishes a signed artefact holding one dbt project and YAML Cube models, and queries the result through Cube. The emulator runs the same pinned dbt 1.12.8 (`dbt-postgres` 1.11.0), Cube 1.8.37, platform Cube configuration and model-set reconciler as a cluster.

## Before `kakt emu up`

```bash
kakt emu fetch postgres
kakt emu fetch analytics   # Node 22, CPython 3.12, dbt, Cube, Cube Store; every byte checked against a pin
```

`up` downloads nothing. A missing or tampered cache fails with the command that fixes it, and `kakt emu check-project` reports the same.

## Declaring it

```yaml
capabilities:
  analytics: true
analytics:                      # the same shape as the application's values on a cluster
  ingestionWorkload: relay      # the one workload that may call raw.append
  callingWorkloads: [reports]   # the workloads that may query Cube
  retentionDays: 30            # 1..800
  idempotencyHorizonDays: 30   # retentionDays..800
  builders:
    - workload: builder         # the workloads that may sign artefacts
  sourceRepositories:
    - host: github.com
      organisation: acme        # repositories under acme/…, by path segment
    # or, when the builder is the trust anchor for repositories in any organisation:
    # - host: github.com
    #   anyOrganisation: true
  limits:
    queryConcurrency: 4         # ≤ 16
    queryTimeoutSeconds: 60     # ≤ 300
    connections: 10             # ≤ 40
apps:
  - name: relay
    identity: relay             # every declared workload needs its own ServiceAccount
    ...
```

Workloads are app names. A declared workload without its own `identity`, or two workloads sharing one, is refused at `up`.

## What each workload receives

No credential is ever in the environment: `*_FILE` variables name `0600` files. Read token files on every request; they are rewritten every 5 minutes and each token lasts 10.

| Workload | Variables |
|---|---|
| Ingestion | `ANALYTICS_DB_HOST`, `ANALYTICS_DB_PORT`, `ANALYTICS_DB_NAME`, `ANALYTICS_DB_USER`, `ANALYTICS_DB_PASSWORD_FILE`, `ANALYTICS_DB_SSLMODE` |
| Calling | `ANALYTICS_CUBE_URL` (Cube's REST base, `…/cubejs-api`), `ANALYTICS_TOKEN_FILE` (audience `analytics-cube`) |
| Builder | `ANALYTICS_REGISTRY` (`host:port`), `ANALYTICS_SIGNING_URL`, `ANALYTICS_SIGNING_TOKEN_FILE` (audience `analytics-signing`) |

The descriptor (`kakt emu status`) also lists `analyticsCubeUrl`, `analyticsRegistry` and `analyticsSigningUrl`.

## Landing facts

```sql
SELECT raw.append(key, content_digest, scope, type, occurred_at, payload)::text;
```

- It returns the fact's landing transaction id, comparable with a result's `watermark`. A repeat of the same key and digest lands nothing and returns the original id.
- The same key with a different digest fails with SQLSTATE `23505`, naming the key.
- The ingestion role can call `raw.append` and nothing else.

## The artefact

One OCI artefact per release, addressed by its manifest digest. Every rule below holds on clusters too; any implementation that follows them gets the same digest as `kakt emu analytics publish`.

### Layout

| Path | Content |
|---|---|
| `analytics.json` | The manifest (below). Required |
| `dbt/` | One dbt project, with `dbt/dbt_project.yml` |
| `cube/` | YAML Cube models; every file is listed in `analytics.json` |
| `app/` | Optional. The application's own files, carried inside the digest. The platform never reads them |

Anything else is refused.
- **Paths:** relative, `/`-separated, at most 100 bytes.
- **Sizes:** at most 8 MiB per file and 64 MiB in total.

### `analytics.json`

```json
{"schemaVersion": 1,
 "dbtProject": {"digest": "sha256:…"},
 "models": [{"id": "sales", "file": "cube/orders.yml", "digest": "sha256:…"}]}
```

- **Fields:** all fields are required, and unknown fields are refused. Formatting is free: the bytes are yours and are part of the digest.
- **`models`:** at least one.
  - `id` matches `^[a-z][a-z0-9_]{0,62}$` and is unique; it's what `AnalyticsModelSet.spec.models` names.
  - `file` is a file under `cube/`.
  - `digest` is `sha256:` plus the lowercase hex SHA-256 of that file's bytes.
- **`dbtProject.digest`:** `sha256:` plus the hex SHA-256 of the concatenation, over every file under `dbt/` sorted by path (bytewise), of `<path>` NUL `sha256:<hex of the file>` LF. Paths include `dbt/`.
- **When `kakt emu analytics publish` writes it:** only if the directory has none. It uses one model per `cube/` file, with the id taken from the file name.

### The layer (`application/vnd.kamarkat.analytics.layer.v1.tar`, uncompressed)

**Entries:** every file, sorted by path bytewise. Regular files only, with no directory entries.

**Header:** each file gets a 512-byte USTAR header, all unused bytes NUL:

| Offset | Field | Value |
|---|---|---|
| 0 | name | the path |
| 100 | mode | `0000644\0` |
| 108, 116 | uid, gid | `0000000\0` |
| 124 | size | 11 octal digits, `\0` |
| 136 | mtime | `00000000000\0` |
| 148 | checksum | 6 octal digits, `\0`, space: the byte sum of the header with this field as 8 spaces |
| 156 | type | `0` |
| 257, 263 | magic, version | `ustar\0`, `00` |
| 329, 337 | devmajor, devminor | `0000000\0` |

User and group names, link name and prefix are empty.

**Body:** the file's bytes follow its header, padded with NUL to a multiple of 512.

**End:** two 512-byte zero blocks, and nothing after them (no record padding).

### The OCI manifest

- **Config blob:** the two bytes `{}`. Its digest is `sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a`.
- **Manifest bytes:** exactly the following, with no whitespace, no annotations and no trailing newline:

  ```
  {"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","artifactType":"application/vnd.kamarkat.analytics.config.v1+json","config":{"mediaType":"application/vnd.kamarkat.analytics.config.v1+json","digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a","size":2},"layers":[{"mediaType":"application/vnd.kamarkat.analytics.layer.v1.tar","digest":"sha256:<layer>","size":<layer bytes>}]}
  ```

- **The artefact digest:** the SHA-256 of these manifest bytes.

## Publishing an artefact (builder workload)

From inside the builder workload, either:

```bash
kakt emu analytics publish --dir ./analytics --repository acme/shop-analytics \
  --source-uri https://github.com/acme/shop --commit <sha>
# {"artefact": "127.0.0.1:…/acme/shop-analytics@sha256:…", "digest": "sha256:…", ...}
```

or, without `kakt`, push the config, layer and manifest above to `$ANALYTICS_REGISTRY`, then call the signing endpoint. Both are the same on clusters.

**The registry** is the platform's, in the emulator and on clusters:
- the OCI distribution API over plain HTTP, at `$ANALYTICS_REGISTRY`;
- every request carries `Authorization: Bearer <contents of ANALYTICS_SIGNING_TOKEN_FILE>`, the same token as signing; any other caller gets `401` or `403`;
- what a builder pushes is its own application's: another application's builder can neither read nor overwrite it;
- supported: blob uploads (monolithic, or `POST` then `PATCH`… `PUT`), blob and manifest `GET`/`HEAD`, and manifest `PUT` by tag or digest. Nothing is listed or deleted through it;
- **the platform owns the artefacts' lifecycle:** an artefact no model set names is removed with its attestation after 7 days. Retiring a model set is all an application does.

The signing call:

```
POST $ANALYTICS_SIGNING_URL/v1/sign
Authorization: Bearer <contents of ANALYTICS_SIGNING_TOKEN_FILE>
{"repository": "acme/shop-analytics", "digest": "sha256:…", "source": {"uri": "https://github.com/acme/shop", "gitCommit": "<sha>"}}
```

The platform signs in-toto/SLSA provenance and publishes it beside the artefact, under the tag `sha256-<hex>.att`. The provenance's builder is the authenticated ServiceAccount, never a field you send.

## Admission

**Refused:**
- in Cube models: JavaScript models; views; a cube without a `scope` dimension, or with `scope` not public; a user-declared `watermark` dimension or `refresh_key`; Jinja or `SECURITY_CONTEXT`;
- in the dbt project: Python dbt models, `profiles.yml`, unvendored dbt packages.

Models reference their schema as `{COMPILE_CONTEXT.security_context.schema}`.

**Joins:** cubes may join each other, and a query may span the join; every cube it names is filtered to the scope. Each join must equate the two cubes' scopes, ANDed with its own condition in one parenthesised group:

```yaml
joins:
  - name: customers
    relationship: many_to_one
    sql: "{CUBE}.scope = {customers}.scope AND ({CUBE}.customer_id = {customers}.customer_id)"
```

This keeps a cube that a join passes through, but the query doesn't name, in the caller's scope too.

**Allowed:** `meta` on cubes and members, and `public: false` on a cube that only joins reach.

## dbt inputs

- Sources: `{{ source('kamarkat', 'facts') }}` holds every fact below this build's watermark; `{{ source('kamarkat', 'facts_since_last_build') }}` holds those at or above the previous build's watermark. Columns: `key`, `content_digest`, `scope`, `type`, `occurred_at`, `payload`, `ingested_at`, `ingested_xid`.
- **The platform injects the `kamarkat` source** as `dbt/models/_kamarkat_sources.yml`, and its schema naming as `dbt/macros/_kamarkat_generate_schema_name.sql`. To `dbt parse` offline, ship your own copy of either file: the platform's always replaces it at build. Don't declare a `kamarkat` source anywhere else (dbt would fail on the duplicate), and don't define `generate_schema_name`. For offline parsing, this declaration works:

  ```yaml
  version: 2
  sources:
    - name: kamarkat
      schema: kamarkat
      tables:
        - name: facts
        - name: facts_since_last_build
  ```
- Variables: `kamarkat_watermark` (W) and `kamarkat_previous_watermark` (the previous W, `null` on the first build). They equal what the platform records in `_build`, and the `watermark` member returns the same W.
- Retention: `kamarkat_retention_boundary` and `kamarkat_previous_retention_boundary` (RFC 3339 UTC, `null` until something has been dropped).
  - Every fact whose `ingested_at` is before the boundary has been dropped, and no fact at or after it ever is.
  - Drops remove only whole ingestion days, so the facts dropped since the previous build are exactly those with `ingested_at` in [previous boundary, boundary).
  - Delete what you derived from them to keep an incremental build equal to a build from scratch. The sample artefact does it with a `post_hook`.

## Retention

- **When it runs:** hourly, and never while a build of the application runs. Retention and builds share a database lock, so a build never sees a fact dropped while it runs, and the boundary it reports held for its whole run.
- **Where it's recorded:** each build records its boundary in `_build` (`retention_boundary`, `previous_retention_boundary`) and in the model set's status (`retentionBoundary`, `previousRetentionBoundary`).
- **Testing it without waiting days:** the emulator's platform clock can be moved forward. It sets both landing time and retention, then applies retention at once:

  ```
  POST $KAKT_EMU_URL/__emu/analytics/clock   {"advanceDays": 2}
  → {"now": "…", "retentionBoundary": "…"}
  ```

  It only moves forward. On a cluster the clock is the database's own.

## Model sets

```yaml
apiVersion: analytics.kamarkat.io/v1alpha1
kind: AnalyticsModelSet
metadata: {name: release-42, namespace: <instance namespace>}
spec:
  artefact: 127.0.0.1:…/acme/shop-analytics@sha256:…   # a digest; a tag is refused
  refreshSeconds: 300                                    # 300..86400
  models: [orders]                                       # model ids from analytics.json
  buildRequest: activation-1                             # change it to build now
```

- **Status:** `phase` (`Building`, `Ready`, `Failed`), `reason` (`ContractViolation`, `AdmissionFailure`, `DigestMismatch`, `FailedModel`, `FailedTest`, `CubeLoadError`, `InvalidSpec`), `message` (a failed test is named), `watermark`, `previousWatermark`, `retentionBoundary`, `previousRetentionBoundary`, `buildId`, and readiness per model.
- **Failed builds:** a failed rebuild leaves the last good build serving.
- **Deleting:** deleting a model set stops Cube serving it, then drops its schemas.

## Querying (calling workload)

```
GET $ANALYTICS_CUBE_URL/v1/load?query=…
Authorization: Bearer <contents of ANALYTICS_TOKEN_FILE>
x-analytics-scope: <scope>
x-analytics-digest: sha256:…
```

- The application comes from the token. Every cube a query references is filtered to the scope.
- Ask for `<cube>.watermark` with every query.
- **Results are cached until the build changes.** Cube revalidates its cache in the background, so a query just after a new build may still be answered from the previous one. Its `watermark` names the build it read, and the new build is served within seconds. To decide whether a result includes a fact, compare its `watermark` with the fact's landing id; never use the time.
- **Refused:** a missing, expired or other-audience token (`401`), an undeclared workload (`403`), a missing scope (`401`), and a digest that isn't a Ready model set of the application (`403`).

## Tenant and application ids

- **On a managed cluster:** ids are DNS labels, because they form the namespace and the `tenant-id` label. Analytics names use them as they are: the database is `<tenantId>-<appId>-analytics`, and roles are `tenant_<tenantId>_<appId>_*` with `-` written as `_`.
- **In the emulator:** ids it accepts that aren't DNS labels (such as `local_tenant`) are lowercased. Each run of other characters becomes `-`, then the first 8 hex digits of the id's SHA-256 are appended (`local_tenant` → `local-tenant-<hash>`).
- **Length:** PostgreSQL names are at most 63 bytes.
  - Names that fit are used whole.
  - When `tenant_<t>_<a>_raw_owner` or `<t>-<a>-analytics` would be longer, that name's stem is cut to fit. It is then followed by `_` (roles) or `-` (database), and the first 12 hex digits of SHA-256(`tenantId` NUL `appId`).
  - All four roles share one stem.
  - Any tenant and application id the platform accepts can declare analytics, on clusters too.
- **Guarantees:** names are stable across restarts and unique per tenant and application. Read them from the variables the workloads receive (`ANALYTICS_DB_NAME`, `ANALYTICS_DB_USER`); never derive them yourself.

## Don't test against these differences

- One Postgres with trust authentication: role passwords are issued and used as on a cluster, but the server does not enforce them.
- No resource-limit enforcement (CPU or memory), and network isolation by the emulator's guard, not Cilium.
- The registry keeps artefacts in memory for the instance's life, and signs with a per-instance key. On a cluster both are durable: artefacts in the cluster's analytics database, the key in OpenBao.
- One Cube instance, and Cube Store on local disk.
- Throughput and scale.
- `POST /__emu/reset` doesn't clear analytics. Run `kakt emu down` for a clean instance.

Identical to a cluster: refresh bounds, the watermark, admission and contract checks, failures, scope enforcement and workload identity.

## On managed clusters

The same variables, headers, endpoints, artefact, admission and model sets. What differs is where things are:
- **Which clusters:** the box selects `capabilities.analytics`, and the cluster your application runs on opts in. Declaring analytics anywhere else fails to render, naming what's missing.
- **Your values:** `capabilities.analytics.enabled: true` and the `analytics:` block above in the application's universal-tenant values. Each declared workload's chart sets its grant in `platform-workload`: `workload.analytics.ingestion`, `.calling` or `.builder`. That grant mounts the variables, the credential and the tokens; nothing else does.
- **Variables:**
  - `ANALYTICS_DB_HOST` is the cluster's analytics database, and `ANALYTICS_DB_SSLMODE` is `require`;
  - `ANALYTICS_CUBE_URL` is Cube's in-cluster Service;
  - `ANALYTICS_REGISTRY` and `ANALYTICS_SIGNING_URL` are analytics-controller's in-cluster Service.
- **The platform clock** has no offset, and there is no `/__emu/analytics/clock`.

