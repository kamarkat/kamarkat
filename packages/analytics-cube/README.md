# kamarkat-analytics-cube

The Cube Core runtime of Kamarkat's analytics capability (ADR-123 §7). It holds
the platform's Cube configuration and its exact pins, and nothing an
application supplies: applications publish YAML models only.

| File | What it is |
|---|---|
| `cube.js` | The platform's Cube configuration: `checkAuth` (projected ServiceAccount tokens, verified offline), `queryRewrite` (scope on every referenced cube), `contextToAppId` (application + digest), `contextToOrchestratorId` (application), the application's own database role, and a logger that never writes a credential |
| `server.js` | Starts Cube on the address in `KAMARKAT_ANALYTICS_BIND` and the port in `PORT`. `CubejsServer.listen()` binds every interface, so the platform owns the listener. The SQL and Postgres-wire APIs are never started |
| `package.json`, `package-lock.json` | Cube 1.8.37 (`@cubejs-backend/server`, `server-core`, `postgres-driver`, `cubestore-driver`), `express`, `body-parser`, exact versions with integrity hashes |
| `embed.go` | Embeds the files above for `internal/platform/analytics`, analytics-controller and `kakt emu` |

## Installation

`npm ci --ignore-scripts`. Four dependencies have install scripts; none runs:

- `@cubejs-backend/native` would download its native module. The platform installs `native-<platform>-<arch>-<libc>-fallback.tar.gz` from Cube's v1.8.37 release instead, verified against its SHA-256, into `node_modules/@cubejs-backend/native/native/index.node`.
- `@cubejs-backend/cubestore` would download `cubestored`. The platform runs its own SHA-256-pinned `cubestored`.
- `es5-ext` (a message) and `fsevents` (optional, macOS) aren't needed.

## Verified against the vendored source

Cube at `waypoint/feature-references/observable-agentic-infra/cube` (v1.8.37 line):

- the configuration hooks: `packages/cubejs-server-core/src/core/types.ts`;
- `FileRepository` joins its path onto the working directory: `packages/cubejs-backend-shared/src/FileRepository.ts`;
- `CubejsServer.listen()` takes no host: `packages/cubejs-server/src/server.ts`;
- a `checkAuth` error becomes an HTTP status only as `CubejsHandlerError`, and the gateway logs the token on failure: `packages/cubejs-api-gateway/src/gateway.ts` (`checkAuthWrapper`);
- YAML models read `{COMPILE_CONTEXT.security_context.<key>}`, compiled once per `contextToAppId`: `docs-mintlify/embedding/multitenancy.mdx`.
