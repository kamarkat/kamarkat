# syntax=docker/dockerfile:1

ARG GO_IMAGE=golang:1.26
ARG BASE_IMAGE=gcr.io/distroless/static:nonroot

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS builder
ARG MODULE_DIR=.
ARG TARGET
ARG BIN
ARG EXTRA_TARGET=
ARG EXTRA_BIN=
ARG LDFLAGS=
ARG TARGETOS=linux
ARG TARGETARCH

WORKDIR /out
RUN --mount=type=bind,target=/src \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd "/src/${MODULE_DIR}" && \
    CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
    go build -trimpath -ldflags="${LDFLAGS}" -o "/out/${BIN}" "./${TARGET}" && \
    if [ -n "${EXTRA_TARGET}" ]; then \
      CGO_ENABLED=0 GOOS="${TARGETOS}" GOARCH="${TARGETARCH}" \
      go build -trimpath -ldflags="${LDFLAGS}" -o "/out/${EXTRA_BIN}" "./${EXTRA_TARGET}"; \
    fi

# --- Shared runtime bases ---

FROM ${BASE_IMAGE} AS runtime-alpine-ca
RUN apk --no-cache add ca-certificates

FROM ${BASE_IMAGE} AS runtime-alpine-cli
RUN apk --no-cache add ca-certificates kubectl

# debian-slim rather than distroless, because §14.2 needs real FUSE tooling:
# squashfs-tools (mksquashfs), squashfuse, fuse-overlayfs, fuse3, and ca-certificates.
FROM ${BASE_IMAGE} AS runtime-debian-fuse
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates squashfs-tools squashfuse fuse-overlayfs fuse3 \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /workspace /ws-staging

# --- Final image targets preserving each service's base, paths, user, and entrypoint ---

FROM ${BASE_IMAGE} AS hub-operator
WORKDIR /
COPY --from=builder /out/manager /manager
USER 65532:65532
ENTRYPOINT ["/manager"]

FROM ${BASE_IMAGE} AS kube-sbt
WORKDIR /
COPY --from=builder /out/kube-sbt /kube-sbt
USER 65532:65532
ENTRYPOINT ["/kube-sbt"]

FROM ${BASE_IMAGE} AS support-agent
COPY --from=builder /out/support-agent /support-agent
USER 65532:65532
ENTRYPOINT ["/support-agent"]

FROM ${BASE_IMAGE} AS ephemeral-job-operator
WORKDIR /
COPY --from=builder /out/manager /manager
COPY --from=builder /out/preview-access /preview-access
USER 65532:65532
ENTRYPOINT ["/manager"]

FROM ${BASE_IMAGE} AS ephemeral-vm-provisioner
WORKDIR /
COPY --from=builder /out/provisioner /provisioner
USER 65532:65532
ENTRYPOINT ["/provisioner"]

FROM runtime-alpine-ca AS auth-proxy
WORKDIR /root/
COPY --from=builder /out/auth-proxy ./auth-proxy
EXPOSE 8080
CMD ["./auth-proxy"]

FROM runtime-alpine-cli AS kakt
WORKDIR /root/
COPY --from=builder /out/kakt ./kakt
CMD ["./kakt"]

FROM runtime-alpine-ca AS mcp-server
COPY --from=builder /out/mcp-server /usr/local/bin/mcp-server
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/mcp-server"]

FROM runtime-debian-fuse AS workspace-sync
COPY --from=builder /out/workspace-sync /usr/local/bin/workspace-sync
ENTRYPOINT ["workspace-sync"]

# ADR-123 §5. Also the entrypoint of the analytics-dbt image and Cube's sync
# sidecar (images/analytics-dbt copies /analytics-controller from this target).
FROM ${BASE_IMAGE} AS analytics-controller
COPY --from=builder /out/analytics-controller /analytics-controller
USER 65532:65532
ENTRYPOINT ["/analytics-controller"]
