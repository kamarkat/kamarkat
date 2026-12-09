# syntax=docker/dockerfile:1
# analytics-cube (ADR-123 §7): Cube Core with the platform's configuration,
# packages/analytics-cube, installed as `kakt emu` installs it: npm ci without
# install scripts, then Cube's native module from its pinned release asset.
#
# The base is pinned by digest; npm checks every package against the lock's
# integrity hash; the native module is checked against the SHA-256
# internal/emulator/analytics_artifacts.go pins.
FROM node:22.23.5-bookworm-slim@sha256:be979e5523c76fa4d5ca4ebd3099078f220aa47ec39c48ad5b5df9314debd6eb
ARG TARGETARCH
WORKDIR /opt/cube
COPY packages/analytics-cube/package.json packages/analytics-cube/package-lock.json ./
RUN npm ci --ignore-scripts --no-audit --no-fund --omit=dev && npm cache clean --force
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) arch=linux-x64-glibc;   sha=36d838c040a0db6ad98871f940665c54c9dfa313e3a9cedb51392aa428038e13 ;; \
      arm64) arch=linux-arm64-glibc; sha=e7c3d1a8dd7b5d3bb5c79ac4de6bec8639cef01becca3bb40f44ade7aa01b711 ;; \
      *) echo "no pinned Cube native module for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    node -e "const [u,s,o]=process.argv.slice(1);fetch(u).then(r=>r.arrayBuffer()).then(b=>{const d=Buffer.from(b);const h=require('crypto').createHash('sha256').update(d).digest('hex');if(h!==s){console.error('native module checksum mismatch');process.exit(1)}require('fs').writeFileSync(o,d)})" \
      "https://github.com/cube-js/cube/releases/download/v1.8.37/native-${arch}-fallback.tar.gz" "${sha}" /tmp/native.tar.gz; \
    mkdir -p /tmp/native node_modules/@cubejs-backend/native/native; \
    tar -xzf /tmp/native.tar.gz -C /tmp/native; \
    cp "$(find /tmp/native -path '*native/index.node' | head -n1)" node_modules/@cubejs-backend/native/native/index.node; \
    rm -rf /tmp/native /tmp/native.tar.gz
COPY packages/analytics-cube/cube.js packages/analytics-cube/server.js ./
USER 65532:65532
ENV NODE_ENV=production
CMD ["node", "server.js"]
