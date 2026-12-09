variable "REGISTRY" {
  default = "ghcr.io/kamarkat/kamarkat"
}

variable "TAG" {
  default = "latest"
}

variable "SHA_TAG" {
  default = ""
}

variable "SOURCE_URL" {
  default = "https://github.com/kamarkat/kamarkat"
}

variable "MCP_VERSION" {
  default = "development"
}

function "image_tags" {
  params = [name]
  result = SHA_TAG != "" ? [
    "${REGISTRY}/${name}:${SHA_TAG}",
    "${REGISTRY}/${name}:${TAG}",
  ] : [
    "${REGISTRY}/${name}:${TAG}",
  ]
}

group "default" {
  targets = [
    "hub-operator",
    "auth-proxy",
    "kube-sbt",
    "mcp-server",
    "support-agent",
    "kakt",
    "ephemeral-job-operator",
    "ephemeral-vm-provisioner",
    "workspace-sync",
    "analytics-controller",
    "analytics-dbt",
    "analytics-cube",
    "analytics-cubestore",
  ]
}

target "go-image-common" {
  context    = "."
  dockerfile = "build/go-image.Dockerfile"
  platforms  = ["linux/amd64", "linux/arm64"]
  labels = {
    "org.opencontainers.image.source" = SOURCE_URL
  }
}

target "hub-operator" {
  inherits = ["go-image-common"]
  target   = "hub-operator"
  tags     = image_tags("hub-operator")
  args = {
    TARGET     = "operators/hub-operator/cmd/main.go"
    BIN        = "manager"
    BASE_IMAGE = "gcr.io/distroless/static:nonroot"
  }
}

target "auth-proxy" {
  inherits = ["go-image-common"]
  target   = "auth-proxy"
  tags     = image_tags("auth-proxy")
  args = {
    TARGET     = "cmd/auth-proxy"
    BIN        = "auth-proxy"
    BASE_IMAGE = "alpine:latest"
  }
}

target "kube-sbt" {
  inherits = ["go-image-common"]
  target   = "kube-sbt"
  tags     = image_tags("kube-sbt")
  args = {
    TARGET     = "cmd/kube-sbt/main.go"
    BIN        = "kube-sbt"
    BASE_IMAGE = "gcr.io/distroless/static:nonroot"
  }
}

target "mcp-server" {
  inherits = ["go-image-common"]
  target   = "mcp-server"
  tags     = image_tags("mcp-server")
  args = {
    TARGET     = "cmd/mcp-server"
    BIN        = "mcp-server"
    BASE_IMAGE = "alpine:3.21"
    LDFLAGS    = "-X github.com/kamarkat/kamarkat/internal/platform/boxmcp.Version=${MCP_VERSION}"
  }
}

target "support-agent" {
  inherits = ["go-image-common"]
  target   = "support-agent"
  tags     = image_tags("support-agent")
  args = {
    TARGET     = "cmd/support-agent"
    BIN        = "support-agent"
    BASE_IMAGE = "gcr.io/distroless/static-debian12:nonroot"
    LDFLAGS    = "-s -w"
  }
}

target "kakt" {
  inherits = ["go-image-common"]
  target   = "kakt"
  tags     = image_tags("kakt")
  args = {
    TARGET     = "cmd/kakt"
    BIN        = "kakt"
    BASE_IMAGE = "alpine:latest"
  }
}

target "ephemeral-job-operator" {
  inherits = ["go-image-common"]
  target   = "ephemeral-job-operator"
  tags     = image_tags("ephemeral-job-operator")
  args = {
    TARGET       = "operators/ephemeral-job-operator/cmd"
    BIN          = "manager"
    EXTRA_TARGET = "operators/ephemeral-job-operator/cmd/preview-access"
    EXTRA_BIN    = "preview-access"
    BASE_IMAGE   = "gcr.io/distroless/static:nonroot"
  }
}

target "ephemeral-vm-provisioner" {
  inherits = ["go-image-common"]
  target   = "ephemeral-vm-provisioner"
  tags     = image_tags("ephemeral-vm-provisioner")
  args = {
    MODULE_DIR = "operators/ephemeral-vm-provisioner"
    TARGET     = "cmd/main.go"
    BIN        = "provisioner"
    BASE_IMAGE = "gcr.io/distroless/static:nonroot"
  }
}

target "workspace-sync" {
  inherits = ["go-image-common"]
  target   = "workspace-sync"
  tags     = image_tags("workspace-sync")
  args = {
    MODULE_DIR = "operators/workspace-sync"
    TARGET     = "cmd"
    BIN        = "workspace-sync"
    BASE_IMAGE = "debian:bookworm-slim"
  }
}

# ADR-123: the analytics capability's images on managed clusters.
target "analytics-controller" {
  inherits = ["go-image-common"]
  target   = "analytics-controller"
  tags     = image_tags("analytics-controller")
  args = {
    TARGET     = "cmd/analytics-controller"
    BIN        = "analytics-controller"
    BASE_IMAGE = "gcr.io/distroless/static:nonroot"
  }
}

target "analytics-images-common" {
  context   = "."
  platforms = ["linux/amd64", "linux/arm64"]
  labels = {
    "org.opencontainers.image.source" = SOURCE_URL
  }
}

target "analytics-dbt" {
  inherits   = ["analytics-images-common"]
  dockerfile = "images/analytics-dbt/Dockerfile"
  tags       = image_tags("analytics-dbt")
  contexts = {
    controller = "target:analytics-controller"
  }
}

target "analytics-cube" {
  inherits   = ["analytics-images-common"]
  dockerfile = "images/analytics-cube/Dockerfile"
  tags       = image_tags("analytics-cube")
}

target "analytics-cubestore" {
  inherits   = ["analytics-images-common"]
  dockerfile = "images/analytics-cubestore/Dockerfile"
  tags       = image_tags("analytics-cubestore")
}

