# syntax=docker/dockerfile:1
# analytics-cubestore (ADR-123 §7): Cube Store, the release `kakt emu` runs,
# from its pinned release asset. The base is pinned by digest and the binary by
# the SHA-256 internal/emulator/analytics_artifacts.go pins.
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
ARG TARGETARCH
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates libssl3 curl; \
    case "${TARGETARCH}" in \
      amd64) triple=x86_64-unknown-linux-gnu;  sha=4d299021d9019212ad91b0818fe6df225965dd039dcfc0ae9b5aab4f098f3806 ;; \
      arm64) triple=aarch64-unknown-linux-gnu; sha=5a157c6c6f8bc71b1ee4f271e06edb14128ff60aa5b29e0866ba5f2544024ab8 ;; \
      *) echo "no pinned Cube Store for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/cubestored.tar.gz "https://github.com/cube-js/cube/releases/download/v1.8.37/cubestored-${triple}.tar.gz"; \
    echo "${sha}  /tmp/cubestored.tar.gz" | sha256sum -c -; \
    mkdir -p /tmp/cs; tar -xzf /tmp/cubestored.tar.gz -C /tmp/cs; \
    install -m 0755 "$(find /tmp/cs -path '*bin/cubestored' | head -n1)" /usr/local/bin/cubestored; \
    rm -rf /tmp/cs /tmp/cubestored.tar.gz; \
    apt-get purge -y curl; apt-get autoremove -y; rm -rf /var/lib/apt/lists/*
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/cubestored"]
