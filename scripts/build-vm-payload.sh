#!/usr/bin/env bash
set -euo pipefail

# Builds the airgapped Kamarkat Linux arm64 VM platform payload:
#   - kakt (linux/arm64)
#   - k3s v1.36.7+k3s1 binary + airgap images (SHA-256 verified)
#   - gVisor 2026-12-02 assets for S3
#   - versitygw v1.11.0 + embedded-postgres 18.7.0 (SHA-256 verified)
#   - Agent Substrate dabcddfc binaries + OCI image tarballs + rendered manifest
#   - kagent 92ea3e68 controller OCI tarball + packaged Helm charts

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
KAMARKAT_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
WAYPOINT_ROOT="${WAYPOINT_ROOT:-$(cd "${KAMARKAT_ROOT}/../waypoint" && pwd)}"
SUBSTRATE_SRC="${WAYPOINT_ROOT}/feature-references/agent-substrate/substrate"
KAGENT_CACHE="${KAGENT_CACHE:-$HOME/Library/Caches/kakt-emu/cache/kagent/unpacked}"
KAGENT_SRC="$(ls -d "${KAGENT_CACHE}"/kagent-source-92ea3e68/kagent-* 2>/dev/null | head -n 1)"

if [[ -z "${KAGENT_SRC}" || ! -d "${KAGENT_SRC}" ]]; then
  echo "kagent source cache not found under ${KAGENT_CACHE}" >&2
  exit 1
fi

GO_BIN="${GO_BIN:-$HOME/Library/Caches/kakt-emu/cache/kagent/unpacked/go-toolchain-go1.27.5/go/bin/go}"
if [[ ! -x "${GO_BIN}" ]]; then
  GO_BIN="$(command -v go)"
fi
CRANE_BIN="${CRANE_BIN:-$(command -v crane || echo "$HOME/go/bin/crane")}"
KUSTOMIZE_BIN="${KUSTOMIZE_BIN:-$(command -v kustomize)}"
HELM_BIN="${HELM_BIN:-$(command -v helm)}"

OUT_DIR="${OUT_DIR:-${KAMARKAT_ROOT}/dist/vm-payload-arm64}"
WORK_DIR="${WORK_DIR:-/tmp/vm-payload-work}"
STAGE="${WORK_DIR}/stage"
CACHE="${WORK_DIR}/dl-cache"
mkdir -p "${OUT_DIR}" "${STAGE}/bin" "${STAGE}/images" "${STAGE}/manifests/charts" "${STAGE}/assets/gvisor" \
  "${STAGE}/cache/postgres/archives" "${STAGE}/cache/s3/archives" "${STAGE}/cache/backup/archives" "${CACHE}" "${WORK_DIR}/charts"

verify_sha256() {
  local file="$1" want="$2"
  local got
  got="$(shasum -a 256 "$file" | awk '{print $1}')"
  if [[ "$got" != "$want" ]]; then
    echo "SHA-256 mismatch for $file: got $got, want $want" >&2
    exit 1
  fi
}

verify_sha512() {
  local file="$1" want="$2"
  local got
  got="$(shasum -a 512 "$file" | awk '{print $1}')"
  if [[ "$got" != "$want" ]]; then
    echo "SHA-512 mismatch for $file: got $got, want $want" >&2
    exit 1
  fi
}

download_verified_256() {
  local url="$1" dest="$2" sha="$3"
  if [[ ! -f "$dest" ]]; then
    echo "Downloading $(basename "$dest")..."
    curl -fsSL "$url" -o "$dest.tmp"
    mv "$dest.tmp" "$dest"
  fi
  verify_sha256 "$dest" "$sha"
}

echo "[1/7] Building kakt (linux/arm64)..."
(cd "${KAMARKAT_ROOT}" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 "${GO_BIN}" build -o "${STAGE}/bin/kakt" ./cmd/kakt)

echo "[2/7] Fetching & verifying k3s v1.36.7+k3s1 (arm64)..."
download_verified_256 \
  "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s-arm64" \
  "${STAGE}/bin/k3s" \
  "07c1f431b6fb6a809092a530fe3050215592b6a853f1918b8273dcfc9406b21b"
chmod 0755 "${STAGE}/bin/k3s"
download_verified_256 \
  "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s-airgap-images-arm64.tar.zst" \
  "${STAGE}/images/k3s-airgap-images-arm64.tar.zst" \
  "d81cb3c154ffde6655c19f376cb594efca0393b438fd58f5bd65041d38baab0c"

echo "[3/7] Fetching & verifying gVisor SandboxConfig assets (arm64)..."
# Fetch gVisor assets referenced in Substrate sandboxconfig-gvisor.yaml into guest S3 staging.
download_verified_256 \
  "https://storage.googleapis.com/gvisor/releases/nightly/2026-12-02/aarch64/gvisor.tar.zstd" \
  "${STAGE}/assets/gvisor/2026-12-02-aarch64-gvisor.tar.zstd" \
  "54c4357298d1f12122b6cc18078ecf7b5cc1ac2ee1ef7032f170cb6e7c5ef75d"

echo "[4/7] Fetching & verifying versitygw v1.11.0 and embedded-postgres 18.7.0 (linux/arm64)..."
PG_JAR="embedded-postgres-binaries-linux-arm64v8-18.7.0.jar"
download_verified_256 \
  "https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-linux-arm64v8/18.7.0/${PG_JAR}" \
  "${STAGE}/cache/postgres/archives/${PG_JAR}" \
  "762b7e43792918748e1e19c027f3ea2b294e8574c58a110faeef0e239affac0f"

VGW_TAR="versitygw_v1.11.0_Linux_arm64.tar.gz"
download_verified_256 \
  "https://github.com/versity/versitygw/releases/download/v1.11.0/${VGW_TAR}" \
  "${STAGE}/cache/s3/archives/${VGW_TAR}" \
  "8bd88019511c288de3ce2e5f0efb86f4092a98f7067371a1a8fa461ec0cc161b"
mkdir -p "${STAGE}/cache/s3/unpacked/versitygw-v1.11.0"
tar -xzf "${STAGE}/cache/s3/archives/${VGW_TAR}" -C "${STAGE}/cache/s3/unpacked/versitygw-v1.11.0"
printf "hardlinks-v2:8bd88019511c288de3ce2e5f0efb86f4092a98f7067371a1a8fa461ec0cc161b\n" > "${STAGE}/cache/s3/unpacked/versitygw-v1.11.0.sha256"

# PostgreSQL client for backups (ADR-125): the pin of internal/emulator/backup_artifacts.go.
# kakt verifies and unpacks it on first use. Restic and rclone run on the host.
PG_CLIENT_TGZ="postgresql-18.7.0-aarch64-unknown-linux-gnu.tar.gz"
download_verified_256 \
  "https://github.com/theseus-rs/postgresql-binaries/releases/download/18.7.0/${PG_CLIENT_TGZ}" \
  "${STAGE}/cache/backup/archives/${PG_CLIENT_TGZ}" \
  "6fcf45163aa044fe58597885b0e27c4b1614c53ad088d4d0ebbbfdf5df510eaf"

echo "[5/7] Cross-compiling Substrate & kagent Go components (linux/arm64) and packaging OCI tarballs..."
SUB_BINS="${WORK_DIR}/sub-bins"
mkdir -p "${SUB_BINS}"
for pkg in \
  cmd/ate-setup \
  cmd/kubectl-ate \
  cmd/ate-idp-server \
  cmd/ateapi \
  cmd/atecontroller \
  cmd/atelet \
  cmd/atenet \
  cmd/ateworker-gvisor \
  cmd/credential-provider/kubernetes-secrets \
  cmd/objectstore-plugin \
  cmd/podcertcontroller \
  demos/counter; do
  name="$(basename "${pkg}")"
  if [[ "${pkg}" == "cmd/credential-provider/kubernetes-secrets" ]]; then
    name="kubernetes-secrets"
  fi
  (cd "${SUBSTRATE_SRC}" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 "${GO_BIN}" build -o "${SUB_BINS}/${name}" "./${pkg}")
done
(cd "${KAGENT_SRC}/go" && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 "${GO_BIN}" build -o "${SUB_BINS}/kagent-controller" ./core/cmd/controller)
mkdir -p "${STAGE}/substrate/manifests"
cp "${SUBSTRATE_SRC}/go.mod" "${STAGE}/substrate/go.mod"
cp -R "${SUBSTRATE_SRC}/manifests/ate-install" "${STAGE}/substrate/manifests/"
cp "${SUB_BINS}/ate-setup" "${STAGE}/bin/ate-setup"
cp "${SUB_BINS}/kubectl-ate" "${STAGE}/bin/kubectl-ate"
chmod 0755 "${STAGE}/bin/ate-setup" "${STAGE}/bin/kubectl-ate"

# Pull pinned base images via crane (no Docker daemon) and package component tarballs
pull_base() {
  local ref="$1" out="$2"
  if [[ ! -f "$out" ]]; then
    "${CRANE_BIN}" pull --platform linux/arm64 "$ref" "$out.tmp"
    mv "$out.tmp" "$out"
  fi
}

BASE_STATIC="${CACHE}/base-static-arm64.tar"
BASE_DEBIAN="${CACHE}/base-debian-arm64.tar"
BASE_ALPINE="${CACHE}/base-alpine-arm64.tar"
pull_base "gcr.io/distroless/static-debian13:nonroot@sha256:18f4cc26c9ffa7f20a359298be7deadac5c607c8e03a02b8119f1a5fc2f82c99" "${BASE_STATIC}"
pull_base "gcr.io/distroless/base-debian13:latest@sha256:f5e95195e998742ff590b7569bae479accce1226e51ae6c3118954030121cdcb" "${BASE_DEBIAN}"
pull_base "alpine:3.21" "${BASE_ALPINE}"

# Build pkg-oci pure-Go OCI tarball builder (zero Docker daemon)
PKG_OCI_BIN="${WORK_DIR}/pkg-oci"
(cd "${SCRIPT_DIR}/pkg-oci" && "${GO_BIN}" mod tidy && "${GO_BIN}" build -o "${PKG_OCI_BIN}" .)

# Build pause/probe image with /bin/true from alpine
"${PKG_OCI_BIN}" \
  -base "${BASE_ALPINE}" \
  -tag "localhost:5000/kamarkat/pause:latest" \
  -entrypoint "/bin/true" \
  -out "${STAGE}/images/pause.tar"

package_go_image() {
  local base_tar="$1" bin_path="$2" repo_tag="$3" out_tar="$4" extra_dir="${5:-}"
  local layer_dir="${WORK_DIR}/layer-$(basename "${out_tar}")"
  rm -rf "${layer_dir}"
  mkdir -p "${layer_dir}/ko-app"
  local bname="$(basename "${bin_path}")"
  cp "${bin_path}" "${layer_dir}/ko-app/${bname}"
  chmod 0755 "${layer_dir}/ko-app/${bname}"
  ln -sf "/ko-app/${bname}" "${layer_dir}/app"
  if [[ -n "${extra_dir}" && -d "${extra_dir}" ]]; then
    mkdir -p "${layer_dir}/var/run/ko"
    cp -R "${extra_dir}/." "${layer_dir}/var/run/ko/"
  fi
  tar -C "${layer_dir}" -cf "${layer_dir}.tar" .
  "${PKG_OCI_BIN}" \
    -base "${base_tar}" \
    -layer "${layer_dir}.tar" \
    -tag "${repo_tag}" \
    -entrypoint "/ko-app/${bname}" \
    -env "KO_DATA_PATH=/var/run/ko" \
    -out "${out_tar}"
}

for comp in ate-idp-server ateapi atecontroller atenet ateworker-gvisor kubernetes-secrets objectstore-plugin podcertcontroller; do
  kodata=""
  if [[ -d "${SUBSTRATE_SRC}/cmd/${comp}/kodata" ]]; then
    kodata="${SUBSTRATE_SRC}/cmd/${comp}/kodata"
  fi
  base="${BASE_STATIC}"
  package_go_image "${base}" "${SUB_BINS}/${comp}" "localhost:5000/substrate/${comp}:v1" "${STAGE}/images/${comp}.tar" "${kodata}"
done
package_go_image "${BASE_DEBIAN}" "${SUB_BINS}/atelet" "localhost:5000/substrate/atelet:v1" "${STAGE}/images/atelet.tar" ""
package_go_image "${BASE_DEBIAN}" "${SUB_BINS}/counter" "localhost:5000/substrate/counter:v1" "${STAGE}/images/counter.tar" ""
package_go_image "${BASE_STATIC}" "${SUB_BINS}/kagent-controller" "localhost:5000/kagent/controller:v1" "${STAGE}/images/kagent-controller.tar" ""

echo "[6/7] Pulling Envoy v1.40.0 base image (linux/arm64)..."
pull_base "envoyproxy/envoy:v1.40.0@sha256:459f2a6404c340fe6afccd69d85527012d47f3c036765493e6f8f3113fa384de" "${CACHE}/envoy-base-arm64.tar"
if [[ -f "${CACHE}/envoy-modules/libenvoy_substrate_egress_policy.so" && -f "${CACHE}/envoy-modules/libenvoy_substrate_ingress_cache.so" ]]; then
  ENVOY_LAYER="${WORK_DIR}/layer-envoy-dataplane"
  rm -rf "${ENVOY_LAYER}"
  mkdir -p "${ENVOY_LAYER}/usr/local/lib"
  cp "${CACHE}/envoy-modules/libenvoy_substrate_egress_policy.so" "${ENVOY_LAYER}/usr/local/lib/"
  cp "${CACHE}/envoy-modules/libenvoy_substrate_ingress_cache.so" "${ENVOY_LAYER}/usr/local/lib/"
  chmod 0755 "${ENVOY_LAYER}/usr/local/lib/"*.so
  tar -C "${ENVOY_LAYER}" -cf "${ENVOY_LAYER}.tar" .
  "${PKG_OCI_BIN}" \
    -base "${CACHE}/envoy-base-arm64.tar" \
    -layer "${ENVOY_LAYER}.tar" \
    -tag "localhost:5000/substrate/envoy-dataplane:v1" \
    -env "ENVOY_DYNAMIC_MODULES_SEARCH_PATH=/usr/local/lib" \
    -out "${STAGE}/images/envoy-dataplane.tar"
else
  echo "WARNING: ${CACHE}/envoy-modules/*.so absent yet; build inside Lima VM and re-run build-vm-payload.sh for envoy-dataplane.tar" >&2
fi

echo "[7/7] Rendering kagent Helm charts and Substrate manifests..."

# Package kagent-crds and kagent Helm charts
KAGENT_CHARTS_WORK="${WORK_DIR}/kagent-charts-src"
rm -rf "${KAGENT_CHARTS_WORK}"
mkdir -p "${KAGENT_CHARTS_WORK}"
cp -R "${KAGENT_SRC}/helm/kagent-crds" "${KAGENT_SRC}/helm/kagent" "${KAGENT_CHARTS_WORK}/"
sed 's/\${VERSION}/0.1.0-kakt/g' "${KAGENT_CHARTS_WORK}/kagent-crds/Chart-template.yaml" > "${KAGENT_CHARTS_WORK}/kagent-crds/Chart.yaml"
# Omit online subcharts (kagent-tools/oauth2-proxy are disabled) so helm package is standalone & airgapped
awk '/^dependencies:/{exit} {print}' "${KAGENT_CHARTS_WORK}/kagent/Chart-template.yaml" | sed 's/\${VERSION}/0.1.0-kakt/g' > "${KAGENT_CHARTS_WORK}/kagent/Chart.yaml"
"${HELM_BIN}" package "${KAGENT_CHARTS_WORK}/kagent-crds" --version 0.1.0-kakt --app-version 0.1.0-kakt -d "${STAGE}/manifests/charts" >/dev/null
"${HELM_BIN}" package "${KAGENT_CHARTS_WORK}/kagent" --version 0.1.0-kakt --app-version 0.1.0-kakt -d "${STAGE}/manifests/charts" >/dev/null

# Render k3s HelmChart manifests for kagent-crds and kagent (inline chartContent, offline airgapped install)
cat > "${STAGE}/manifests/kagent-helmcharts.yaml" <<YAML
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: kagent-crds
  namespace: kube-system
spec:
  targetNamespace: tenant-local-app
  createNamespace: true
  chartContent: $(base64 < "${STAGE}/manifests/charts/kagent-crds-0.1.0-kakt.tgz" | tr -d '\n')
---
apiVersion: helm.cattle.io/v1
kind: HelmChart
metadata:
  name: kagent
  namespace: kube-system
spec:
  targetNamespace: tenant-local-app
  createNamespace: true
  chartContent: $(base64 < "${STAGE}/manifests/charts/kagent-0.1.0-kakt.tgz" | tr -d '\n')
YAML

# Assemble and render Substrate k3s overlay into one static manifest (§A3.3)
SUB_KUST="${WORK_DIR}/substrate-kustomize"
rm -rf "${SUB_KUST}"
mkdir -p "${SUB_KUST}"
cp -R "${SUBSTRATE_SRC}/manifests/ate-install/." "${SUB_KUST}/"
cat > "${SUB_KUST}/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - ./generated/ate.dev_workerpools.yaml
  - ./generated/ate.dev_sandboxconfigs.yaml
  - ./generated/role.yaml
  - ./sandboxconfig-gvisor.yaml
  - ./pod-certificate-controller.yaml
  - ./ate-api-server.yaml
  - ./ate-idp-server.yaml
  - ./ate-controller.yaml
  - ./atelet.yaml
  - ./atenet-router.yaml
  - ./atenet-egress.yaml
  - ./ate-system-networkpolicies.yaml
  - ./ate-otel-config.yaml
patches:
  - patch: |-
      apiVersion: v1
      kind: ConfigMap
      metadata:
        name: ate-otel-config
        namespace: ate-system
      data:
        OTEL_EXPORTER_OTLP_ENDPOINT: http://otlp.platform-ops.svc.cluster.local:4317
        OTEL_METRIC_EXPORT_INTERVAL: "10000"
        OTEL_METRIC_EXPORT_TIMEOUT: "10000"
        OTEL_LOGS_EXPORTER: otlp,console
        ATE_WORKER_OTEL_LOGS_EXPORTER: otlp,console
  - patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: ate-idp-server
        namespace: ate-system
      spec:
        replicas: 1
        template:
          spec:
            containers:
            - name: ate-idp-server
              args:
              - --actor-id-jwt-pool=/run/actor-id-jwt-pool/pool.json
              - --server-cred-bundle=/run/servicedns.podcert.ate.dev/credential-bundle.pem
              - --issuer=https://idp.ate-system.svc
  - target:
      kind: Deployment
      name: ate-api-server
      namespace: ate-system
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: "--authz-bootstrap-owners=system:serviceaccount:ate-system:ate-client,spiffe://cluster.local/ns/tenant-local-app/sa/kagent-controller,system:serviceaccount:tenant-local-app:kagent-controller,system:serviceaccount:tenant-local-app:kagent-caller"
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: "--preview=PerTemplateSnapshotLocation,GoldenEgressPolicy"
  - target:
      kind: Deployment
      name: atenet-router
      namespace: ate-system
    patch: |-
      - op: add
        path: /spec/template/spec/containers/0/args/-
        value: "--ingress-allowed-spiffe-ids=spiffe://cluster.local/ns/ate-system/sa/atenet-client,spiffe://cluster.local/ns/tenant-local-app/sa/kagent-controller,spiffe://cluster.local/ns/tenant-local-app/sa/kagent-caller"
  - patch: |-
      apiVersion: apps/v1
      kind: Deployment
      metadata:
        name: ate-api-server
        namespace: ate-system
      spec:
        replicas: 1
        template:
          spec:
            initContainers:
            - name: objectstore-plugin
              env:
              - name: ATE_STORAGE_BACKEND
                value: s3
              - name: AWS_REGION
                value: us-east-1
              - name: AWS_ENDPOINT_URL
                value: https://s3.platform-ops.svc.cluster.local:9000
              - name: AWS_S3_USE_PATH_STYLE
                value: "true"
              - name: SSL_CERT_FILE
                value: /var/run/kamarkat/ca-bundle.crt
              - name: AWS_ACCESS_KEY_ID
                valueFrom:
                  secretKeyRef:
                    name: kamarkat-s3-creds
                    key: AWS_ACCESS_KEY_ID
              - name: AWS_SECRET_ACCESS_KEY
                valueFrom:
                  secretKeyRef:
                    name: kamarkat-s3-creds
                    key: AWS_SECRET_ACCESS_KEY
              volumeMounts:
              - name: kamarkat-ca
                mountPath: /var/run/kamarkat
                readOnly: true
            volumes:
            - name: kamarkat-ca
              configMap:
                name: kamarkat-ca-bundle
  - patch: |-
      apiVersion: apps/v1
      kind: DaemonSet
      metadata:
        name: atelet
        namespace: ate-system
      spec:
        template:
          spec:
            containers:
            - name: atelet
              args:
              - --localhost-registry-replacement=oci-registry.platform-ops.svc.cluster.local:5000
              - --grpc-server-cred-bundle=/run/podidentity.podcert.ate.dev/credential-bundle.pem
              - --client-ca-certs=/run/podidentity.podcert.ate.dev/trust-bundle.pem
              - --ateapi-ca-file=/run/servicedns.podcert.ate.dev/trust-bundle.pem
              - --drain-delay=0s
              - --drain-timeout=5m
              - --objectstore-plugin-socket=/run/objectstore-plugin/node.sock
              volumeMounts:
              - mountPath: /run/image-credential-provider/bin
                $patch: delete
              - mountPath: /run/image-credential-provider/config.yaml
                $patch: delete
            initContainers:
            - name: objectstore-plugin
              env:
              - name: ATE_STORAGE_BACKEND
                value: s3
              - name: AWS_REGION
                value: us-east-1
              - name: AWS_ENDPOINT_URL
                value: https://s3.platform-ops.svc.cluster.local:9000
              - name: AWS_S3_USE_PATH_STYLE
                value: "true"
              - name: SSL_CERT_FILE
                value: /var/run/kamarkat/ca-bundle.crt
              - name: AWS_ACCESS_KEY_ID
                valueFrom:
                  secretKeyRef:
                    name: kamarkat-s3-creds
                    key: AWS_ACCESS_KEY_ID
              - name: AWS_SECRET_ACCESS_KEY
                valueFrom:
                  secretKeyRef:
                    name: kamarkat-s3-creds
                    key: AWS_SECRET_ACCESS_KEY
              volumeMounts:
              - name: kamarkat-ca
                mountPath: /var/run/kamarkat
                readOnly: true
            volumes:
            - name: image-credential-provider-bin
              $patch: delete
            - name: image-credential-provider-config
              $patch: delete
            - name: kamarkat-ca
              configMap:
                name: kamarkat-ca-bundle
YAML
"${KUSTOMIZE_BIN}" build --load-restrictor=LoadRestrictionsNone "${SUB_KUST}" | \
  sed -e 's|ko://go\.ate\.dev/substrate/cmd/credential-provider/kubernetes-secrets|localhost:5000/substrate/kubernetes-secrets:v1|g' \
      -e 's|ko://go\.ate\.dev/substrate/cmd/\([a-zA-Z0-9_-]*\)|localhost:5000/substrate/\1:v1|g' \
      -e 's|\${ENVOY_DATAPLANE_IMAGE}|localhost:5000/substrate/envoy-dataplane:v1|g' \
      -e 's|gs://gvisor/releases/nightly/2026-12-02/\(aarch64\|x86_64\)/gvisor\.tar\.zstd|s3://kakt-assets/gvisor/2026-12-02-\1-gvisor.tar.zstd|g' \
  > "${STAGE}/manifests/substrate-k3s.yaml"

cat > "${STAGE}/install-guest.sh" <<'EOF'
#!/bin/bash
set -euo pipefail

PLATFORM_DIR="/opt/kamarkat"
DATA_DIR="/var/lib/kamarkat"

install -m 0755 "${PLATFORM_DIR}/bin/k3s" /usr/local/bin/k3s

mkdir -p /etc/rancher/k3s "${DATA_DIR}/k3s/agent/images" \
         "${DATA_DIR}/waypoint" "${DATA_DIR}/emu-data" /var/lib/rancher/k3s
ln -sfn "${DATA_DIR}/k3s" /var/lib/rancher/k3s
mkdir -p /var/lib/rancher/k3s/agent/images

cp -f "${PLATFORM_DIR}/images/"* /var/lib/rancher/k3s/agent/images/

cat > /etc/rancher/k3s/config.yaml <<'CFG'
data-dir: /var/lib/kamarkat/k3s
disable:
  - traefik
  - servicelb
  - local-storage
  - metrics-server
write-kubeconfig-mode: "0644"
kube-apiserver-arg:
  - "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"
  - "runtime-config=certificates.k8s.io/v1beta1=true"
kubelet-arg:
  - "feature-gates=ClusterTrustBundle=true,ClusterTrustBundleProjection=true,PodCertificateRequest=true"
  - "serialize-image-pulls=false"
  - "system-reserved=memory=256Mi"
  - "kube-reserved=memory=256Mi"
  - "eviction-hard=imagefs.available<15%,memory.available<100Mi,nodefs.available<10%,nodefs.inodesFree<5%"
CFG

cat > /etc/rancher/k3s/registries.yaml <<'REG'
mirrors:
  "localhost:5000":
    endpoint:
      - "http://127.0.0.1:5000"
REG

rm -f "${DATA_DIR}/k3s/agent/etc/containerd/config.toml.tmpl"

cat > /etc/systemd/system/k3s.service <<'UNIT'
[Unit]
Description=Lightweight Kubernetes (k3s)
# Lima mounts the data disk in cloud-final, which itself runs after multi-user.target:
# started any earlier, k3s would create an empty cluster on the system disk.
After=network-online.target cloud-final.service
Wants=network-online.target

[Service]
Type=notify
EnvironmentFile=-/etc/systemd/system/k3s.service.env
KillMode=process
Delegate=yes
LimitNOFILE=1048576
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
TimeoutStartSec=0
Restart=always
RestartSec=5s
OOMScoreAdjust=-999
ExecStartPre=/usr/bin/mountpoint -q /var/lib/kamarkat
# Swaps in a committed restore, if one is waiting (ADR-125).
ExecStartPre=/opt/kamarkat/bin/kakt vm guest-restore --apply
ExecStart=/usr/local/bin/k3s server

[Install]
WantedBy=cloud-init.target
UNIT

cat > /etc/systemd/system/kakt-emu.service <<'UNIT'
[Unit]
Description=Kamarkat Emulator (substrate: k3s)
After=k3s.service
Requires=k3s.service

[Service]
Type=simple
MemoryMin=256M
Environment=KAKT_EMU_POSTGRES_CACHE=/opt/kamarkat/cache/postgres
Environment=KAKT_EMU_S3_CACHE=/opt/kamarkat/cache/s3
Environment=KAKT_EMU_BACKUP_CACHE=/opt/kamarkat/cache/backup
Environment=PATH=/opt/waypoint/bin:/opt/kamarkat/bin:/usr/local/bin:/usr/bin:/bin
ExecStart=/opt/kamarkat/bin/kakt emu serve --config /var/lib/kamarkat/waypoint/kamarkat-emu.yaml --state-dir /var/lib/kamarkat/emu-data
Restart=always
RestartSec=3s

[Install]
WantedBy=cloud-init.target
UNIT

systemctl daemon-reload
# reenable also drops the links of units installed before.
systemctl reenable k3s.service
systemctl restart k3s.service

until /usr/local/bin/k3s kubectl get nodes >/dev/null 2>&1; do sleep 2; done

# Preload non-k3s airgap tarballs explicitly into k3s containerd k8s.io namespace if present
for tarfile in /opt/kamarkat/images/*.tar; do
  if [ -f "$tarfile" ]; then
    /usr/local/bin/k3s ctr -n k8s.io images import "$tarfile" || true
  fi
done

# Symlink kubectl and kubectl-ate onto standard SSH PATH and configure KUBECONFIG
ln -sf /usr/local/bin/k3s /usr/local/bin/kubectl
ln -sf /opt/kamarkat/bin/kubectl-ate /usr/local/bin/kubectl-ate
for hdir in /home/* /var/lib/kamarkat/home/* /root; do
  if [ -d "$hdir" ]; then
    mkdir -p "$hdir/.kube"
    cp /etc/rancher/k3s/k3s.yaml "$hdir/.kube/config"
    chmod 0644 "$hdir/.kube/config"
  fi
done

if [ -f /var/lib/kamarkat/waypoint/kamarkat-emu.yaml ]; then
  systemctl enable kakt-emu.service
  systemctl restart kakt-emu.service
fi
EOF
chmod 0755 "${STAGE}/install-guest.sh"

PAYLOAD_TGZ="${OUT_DIR}/kamarkat-platform-linux-arm64.tar.gz"
COPYFILE_DISABLE=1 tar -C "${STAGE}" -czf "${PAYLOAD_TGZ}" .
shasum -a 256 "${PAYLOAD_TGZ}" > "${PAYLOAD_TGZ}.sha256"
echo "Built platform payload: ${PAYLOAD_TGZ}"
cat "${PAYLOAD_TGZ}.sha256"
