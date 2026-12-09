// The platform's Cube configuration (ADR-123 §7, §7a). It is the only code in
// the Cube process: applications supply YAML models and nothing else.
//
// It reads one file, the per-cluster registry written by analytics-controller
// (KAMARKAT_ANALYTICS_REGISTRY), and every credential from 0600 files the
// registry names. Nothing secret is in the environment.
'use strict';

const crypto = require('crypto');
const fs = require('fs');
const path = require('path');
const PostgresDriver = require('@cubejs-backend/postgres-driver');
// Not exported from the package index; it is the class the gateway maps to an
// HTTP status (api-gateway/dist/src/gateway.js checkAuthWrapper).
const { CubejsHandlerError } = require('@cubejs-backend/api-gateway/dist/src/cubejs-handler-error');

// The contract's names. Each must equal its Go constant in
// internal/platform/analytics/contract.go (checked by
// scripts/validate/preflight/123-analytics-contract-names.sh).
const ENV_REGISTRY = 'KAMARKAT_ANALYTICS_REGISTRY'; // EnvCubeRegistry
const HEADER_SCOPE = 'x-analytics-scope'; // HeaderScope
const HEADER_DIGEST = 'x-analytics-digest'; // HeaderDigest
const HEADER_APP = 'x-analytics-app'; // HeaderApp
const META_PATH = '/v1/meta'; // CubeMetaPath
const SCOPE_DIMENSION = 'scope'; // ScopeDimension
const SSL_DISABLE = 'disable'; // SSLModeDisable
const SSL_REQUIRE = 'require'; // SSLModeRequire
const SA_USER_PREFIX = 'system:serviceaccount:'; // ServiceAccountUserPrefix

const REGISTRY = process.env[ENV_REGISTRY];
if (!REGISTRY) {
  throw new Error(`${ENV_REGISTRY} is not set: the platform Cube configuration has no registry`);
}

let cached = { mtimeMs: -1, reg: null, jwksMtime: -1, keys: [] };

function registry() {
  const st = fs.statSync(REGISTRY);
  if (st.mtimeMs !== cached.mtimeMs) {
    cached.reg = JSON.parse(fs.readFileSync(REGISTRY, 'utf8'));
    cached.mtimeMs = st.mtimeMs;
  }
  const jst = fs.statSync(cached.reg.jwksFile);
  if (jst.mtimeMs !== cached.jwksMtime) {
    const jwks = JSON.parse(fs.readFileSync(cached.reg.jwksFile, 'utf8'));
    cached.keys = (jwks.keys || []).map((jwk) => ({ kid: jwk.kid, alg: jwk.alg, key: crypto.createPublicKey({ key: jwk, format: 'jwk' }) }));
    cached.jwksMtime = jst.mtimeMs;
  }
  return cached.reg;
}

class AuthError extends CubejsHandlerError {
  constructor(message, status = 401) {
    super(status, status === 403 ? 'Forbidden' : 'Unauthorized', message);
  }
}

// One model set's materialised models, read from an absolute directory. Cube's
// FileRepository joins its path onto the working directory, so it can't be used.
class ModelSetRepository {
  constructor(dir) {
    this.dir = dir;
  }

  localPath() {
    return this.dir;
  }

  async dataSchemaFiles() {
    return fs.readdirSync(this.dir)
      .filter((f) => f.endsWith('.yml') || f.endsWith('.yaml'))
      .sort()
      .map((f) => ({ fileName: f, content: fs.readFileSync(path.join(this.dir, f), 'utf8') }));
  }
}

function b64url(s) {
  return Buffer.from(s.replace(/-/g, '+').replace(/_/g, '/'), 'base64');
}

// Offline verification of a projected ServiceAccount token (§7a): signature,
// issuer, audience, expiry, and the pod-bound claims Kubernetes issues.
function verifyServiceAccountToken(token, reg) {
  const parts = token.split('.');
  if (parts.length !== 3) throw new AuthError('analytics: the credential is not a JWT');
  const header = JSON.parse(b64url(parts[0]).toString('utf8'));
  const claims = JSON.parse(b64url(parts[1]).toString('utf8'));
  const algs = { RS256: 'sha256', ES256: 'sha256' };
  if (!algs[header.alg]) throw new AuthError(`analytics: token algorithm ${header.alg} is refused`);
  const candidates = cached.keys.filter((k) => !header.kid || k.kid === header.kid);
  const data = Buffer.from(`${parts[0]}.${parts[1]}`);
  const sig = b64url(parts[2]);
  const ok = candidates.some((k) => {
    const opts = header.alg === 'ES256' ? { key: k.key, dsaEncoding: 'ieee-p1363' } : k.key;
    return crypto.verify('sha256', data, opts, sig);
  });
  if (!ok) throw new AuthError('analytics: the token signature does not verify against the cluster issuer');
  const now = Math.floor(Date.now() / 1000);
  if (claims.iss !== reg.issuer) throw new AuthError('analytics: token issuer is not the cluster issuer');
  const aud = Array.isArray(claims.aud) ? claims.aud : [claims.aud];
  if (!aud.includes(reg.audience)) throw new AuthError(`analytics: token audience is not ${reg.audience}`);
  if (typeof claims.exp !== 'number' || claims.exp <= now) throw new AuthError('analytics: token expired');
  if (typeof claims.nbf === 'number' && claims.nbf > now + 60) throw new AuthError('analytics: token not yet valid');
  const k8s = claims['kubernetes.io'];
  if (!k8s || !k8s.namespace || !k8s.serviceaccount || !k8s.serviceaccount.name || !k8s.pod || !k8s.pod.name) {
    throw new AuthError('analytics: token is not a pod-bound ServiceAccount token');
  }
  if (claims.sub !== `${SA_USER_PREFIX}${k8s.namespace}:${k8s.serviceaccount.name}`) {
    throw new AuthError('analytics: token subject does not match its ServiceAccount');
  }
  return { namespace: k8s.namespace, serviceAccount: k8s.serviceaccount.name, pod: k8s.pod.name };
}

function digestHex(digest) {
  if (!/^sha256:[0-9a-f]{64}$/.test(digest || '')) throw new AuthError(`analytics: ${HEADER_DIGEST} is not sha256:<64 hex>`);
  return digest.slice(7);
}

function header(req, name) {
  const v = req.headers && req.headers[name];
  return Array.isArray(v) ? v[0] : v;
}

// The application comes from the token, never from the request (§7a).
async function checkAuth(req, authorization) {
  const reg = registry();
  if (!authorization) throw new AuthError('analytics: a projected ServiceAccount token is required');
  const token = authorization.replace(/^Bearer\s+/i, '');

  // The controller's own model compile probe: /meta only, never data.
  const statusToken = fs.readFileSync(reg.statusTokenFile, 'utf8').trim();
  if (token.length === statusToken.length && crypto.timingSafeEqual(Buffer.from(token), Buffer.from(statusToken))) {
    if (!(req.path || req.url || '').split('?')[0].endsWith(META_PATH)) throw new AuthError(`analytics: the status credential may only read ${META_PATH}`);
    const app = header(req, HEADER_APP);
    const digest = header(req, HEADER_DIGEST);
    const entry = reg.apps[app];
    const schema = entry && (entry.digests[digest] || (entry.pending || {})[digest]);
    if (!schema) throw new AuthError('analytics: unknown application or digest', 403);
    req.securityContext = { app, digest, schema, scope: '', workload: 'platform/analytics-controller' };
    return;
  }

  const id = verifyServiceAccountToken(token, reg);
  const appId = Object.keys(reg.apps).find((a) => reg.apps[a].namespace === id.namespace);
  const entry = appId && reg.apps[appId];
  if (!entry || !Object.prototype.hasOwnProperty.call(entry.workloads, id.serviceAccount)) {
    throw new AuthError(`analytics: ${id.namespace}/${id.serviceAccount} is not a declared calling workload`, 403);
  }
  const scope = header(req, HEADER_SCOPE);
  const digest = header(req, HEADER_DIGEST);
  if (!scope) throw new AuthError(`analytics: ${HEADER_SCOPE} is required`);
  digestHex(digest);
  if (!entry.digests[digest]) throw new AuthError(`analytics: model set ${digest} is not a Ready model set of this application`, 403);
  const allowed = entry.workloads[id.serviceAccount];
  if (allowed.length > 0 && !allowed.includes(digest)) throw new AuthError(`analytics: ${id.serviceAccount} may not query model set ${digest}`, 403);
  req.securityContext = { app: appId, digest, schema: entry.digests[digest], scope, workload: `${id.namespace}/${id.serviceAccount}` };
}

function cubeOf(member) {
  return typeof member === 'string' ? member.split('.')[0] : undefined;
}

function referencedCubes(query) {
  const cubes = new Set();
  const add = (m) => { const c = cubeOf(m); if (c) cubes.add(c); };
  (query.measures || []).forEach(add);
  (query.dimensions || []).forEach(add);
  (query.segments || []).forEach(add);
  (query.timeDimensions || []).forEach((t) => add(t.dimension));
  const walk = (f) => {
    if (!f) return;
    if (f.member) add(f.member);
    if (f.dimension) add(f.dimension);
    (f.and || []).forEach(walk);
    (f.or || []).forEach(walk);
  };
  (query.filters || []).forEach(walk);
  const order = query.order;
  if (Array.isArray(order)) order.forEach((o) => add(Array.isArray(o) ? o[0] : o));
  else if (order && typeof order === 'object') Object.keys(order).forEach(add);
  return [...cubes];
}

// libpq's sslmode, as the registry names it: the emulator's loopback is
// plaintext; a cluster's analytics-cnpg is encrypted (libpq `require`).
function sslOption(mode) {
  if (mode === SSL_DISABLE) return false;
  if (mode === SSL_REQUIRE) return { rejectUnauthorized: false };
  throw new Error(`analytics registry: sslMode ${JSON.stringify(mode)} is not ${SSL_DISABLE} or ${SSL_REQUIRE}`);
}

module.exports = {
  // Surfaces off (§7): no dev mode, no Playground, no SQL or Postgres-wire API.
  devServer: false,
  apiSecret: crypto.randomBytes(32).toString('hex'),
  telemetry: false,
  cacheAndQueueDriver: 'cubestore',

  checkAuth,

  // Cube logs the bearer token on an auth failure; no credential is ever logged.
  logger: (msg, params) => {
    const p = { ...params };
    delete p.token;
    delete p.authorization;
    console.log(JSON.stringify({ msg, ...p }));
  },

  // Compiled models: one per application and digest (§7).
  contextToAppId: ({ securityContext: s }) => `${s.app}__${s.digest}`,
  // Workload budget: one orchestrator per application, across its scopes and
  // digests, so its concurrency and queue are one budget (§7).
  contextToOrchestratorId: ({ securityContext: s }) => s.app,

  // A digest's models are written once per publish, by an atomic directory
  // rename; a changed directory is recompiled, an unchanged one never is.
  schemaVersion: ({ securityContext: s }) => {
    const reg = registry();
    return String(fs.statSync(path.join(reg.modelsRoot, s.app, digestHex(s.digest))).mtimeMs);
  },

  repositoryFactory: ({ securityContext: s }) => {
    const reg = registry();
    return new ModelSetRepository(path.join(reg.modelsRoot, s.app, digestHex(s.digest)));
  },

  // The application's own Cube role (§7): its queries can't read another
  // application's database.
  driverFactory: ({ securityContext: s }) => {
    const reg = registry();
    const db = reg.apps[s.app].db;
    return new PostgresDriver({
      host: db.host,
      port: db.port,
      database: db.database,
      user: db.user,
      password: fs.readFileSync(db.passwordFile, 'utf8').trim(),
      ssl: sslOption(db.sslMode),
      maxPoolSize: reg.apps[s.app].limits.connections,
    });
  },

  orchestratorOptions: ({ securityContext: s }) => {
    const lim = registry().apps[s.app].limits;
    return {
      queryCacheOptions: {
        queueOptions: { concurrency: lim.queryConcurrency, executionTimeout: lim.queryTimeoutSeconds },
      },
    };
  },

  // Scope on every cube the query references (§7a); fail closed.
  queryRewrite: (query, { securityContext: s }) => {
    if (!s || !s.scope) throw new AuthError('analytics: no scope in the security context');
    const cubes = referencedCubes(query);
    query.filters = query.filters || [];
    for (const c of cubes) {
      query.filters.push({ member: `${c}.${SCOPE_DIMENSION}`, operator: 'equals', values: [s.scope] });
    }
    console.log(JSON.stringify({ event: 'analytics.query', app: s.app, workload: s.workload, digest: s.digest, cubes }));
    return query;
  },

  // No pre-aggregations (§7), so the refresh worker has no contexts.
  scheduledRefreshContexts: async () => [],
};
