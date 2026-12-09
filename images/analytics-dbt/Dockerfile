# syntax=docker/dockerfile:1
# analytics-dbt (ADR-123 §6): the dbt build Job's image. The platform's pinned
# dbt, the same hashed lock and parser wheel `kakt emu` installs, and the
# analytics-controller binary as its entrypoint (`build`).
#
# Every input is pinned: the base by digest, each wheel by the lock's hashes,
# and the parser wheel by the SHA-256 internal/emulator/analytics_artifacts.go
# pins (scripts/validate/preflight/123-analytics-image-pins checks they agree).
FROM python:3.12.16-slim-bookworm@sha256:44cf1793efa7c7a476bb0f2cff81443f4a072c90c1cb127e2924933daa3e8c64
ARG TARGETARCH
ENV PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_CACHE_DIR=1
COPY internal/platform/analytics/dbt/requirements.lock /tmp/requirements.lock
RUN python -I -m venv /opt/dbt \
 && /opt/dbt/bin/python -I -m pip install --no-deps --require-hashes --only-binary :all: -r /tmp/requirements.lock
RUN set -eu; \
    case "${TARGETARCH}" in \
      amd64) tag=manylinux_2_28_x86_64;  sha=7a97a11b2c927e69daa7e563f3d60bf2336555c76e7f8fa95c9306ab8a1dae19 ;; \
      arm64) tag=manylinux_2_28_aarch64; sha=465c2d50b949bcad826b344f3111338c2b3df63e8d510098104a5542ce9afa6f ;; \
      *) echo "no pinned dbt parser for ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    whl="dbt_core_experimental_parser-2.0.15-py3-none-${tag}.whl"; \
    python -I -c "import hashlib,sys,urllib.request; b=urllib.request.urlopen(sys.argv[1]).read(); assert hashlib.sha256(b).hexdigest()==sys.argv[2], 'parser wheel checksum mismatch'; open(sys.argv[3],'wb').write(b)" \
      "https://github.com/dbt-labs/dbt/releases/download/v2.0.15/${whl}" "${sha}" "/tmp/${whl}"; \
    /opt/dbt/bin/python -I -m pip install --no-deps --no-index "/tmp/${whl}"; \
    rm -f "/tmp/${whl}" /tmp/requirements.lock; \
    /opt/dbt/bin/dbt --version
COPY --from=controller /analytics-controller /usr/local/bin/analytics-controller
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/analytics-controller"]
