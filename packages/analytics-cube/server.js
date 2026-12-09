// Starts Cube Core with the platform's configuration (ADR-123 §7), on the
// loopback address only. CubejsServer.listen() binds every interface and has no
// host option, so the platform owns the listener. The SQL and Postgres-wire APIs
// are never started.
'use strict';

const http = require('http');
const express = require('express');
const bodyParser = require('body-parser');
const CubejsServerCore = require('@cubejs-backend/server-core').default;
const config = require('./cube.js');

// Both required: the emulator binds loopback; a managed cluster binds the pod
// address its Service selects.
const ENV_BIND = 'KAMARKAT_ANALYTICS_BIND'; // EnvCubeBind in internal/platform/analytics/contract.go
const PORT = Number(process.env.PORT);
const HOST = process.env[ENV_BIND];
if (!PORT || !HOST) {
  throw new Error(`PORT and ${ENV_BIND} must both be set`);
}

(async () => {
  const core = new CubejsServerCore(config);
  const app = express();
  app.use(bodyParser.json({ limit: '1mb' }));
  await core.initApp(app);
  const server = http.createServer(app);
  server.listen(PORT, HOST, () => {
    console.log(JSON.stringify({ event: 'analytics.cube.ready', host: HOST, port: PORT }));
  });
  const stop = () => server.close(() => core.shutdown().finally(() => process.exit(0)));
  process.on('SIGTERM', stop);
  process.on('SIGINT', stop);
})().catch((e) => {
  console.error(JSON.stringify({ event: 'analytics.cube.failed', error: String((e && e.stack) || e) }));
  process.exit(1);
});
