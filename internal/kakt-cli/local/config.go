// Package local implements Cluster Parity Mode (`kakt local`) on kind with Cilium.
package local

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/versions"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

const (
	// PinnedNodeImage pins kindest/node to the bundle's Kubernetes minor (1.36)
	// by immutable digest so every local parity run tests the same control plane.
	PinnedNodeImage = "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"

	// KindMinVersion enforces the kind binary floor needed for Kubernetes 1.36+
	// kubeadm config compatibility (setup-kind.sh §3a).
	KindMinVersion = "0.33.0"

	// NodePortCount is the number of host-mapped NodePorts per instance.
	NodePortCount = 10
)

// ClusterConfigParams parameterizes the kind cluster YAML generated for an instance.
type ClusterConfigParams struct {
	InstanceName      string
	NodeImage         string
	StorageHostDir    string
	EscrowHostDir     string
	HTTPPort          int
	HTTPSPort         int
	NodePortStart     int
	APIHostPort       int
	DisableDefaultCNI bool
	KubeProxyNone     bool
}

// DefaultNodePortRange returns the NodePort range string (e.g. "30000-30009").
func (p ClusterConfigParams) NodePortRange() string {
	start := p.NodePortStart
	if start == 0 {
		start = 30000
	}
	return fmt.Sprintf("%d-%d", start, start+NodePortCount-1)
}

// ExpectedK8sMinor parses the minor version from versions.KubernetesVersion.
func ExpectedK8sMinor() (int, error) {
	v := strings.TrimPrefix(versions.KubernetesVersion, "v")
	parts := strings.Split(v, ".")
	if len(parts) < 2 {
		return 0, fmt.Errorf("unexpected versions.KubernetesVersion %q", versions.KubernetesVersion)
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, fmt.Errorf("parse minor version from %q: %w", versions.KubernetesVersion, err)
	}
	return minor, nil
}

// RenderKindConfig produces the kind Cluster YAML for a local parity instance:
// - disableDefaultCNI: true, kubeProxyMode: none (Cilium replaces kube-proxy)
// - kubeadm NodePort range + kubelet laptop disk eviction thresholds
// - hostPath mount to /var/local-path-provisioner for restart persistence
// - extraPortMappings for HTTP/HTTPS ingress and the instance NodePort range
// - containerd certs.d config_path for the kind-attached local registry
func RenderKindConfig(p ClusterConfigParams) (string, error) {
	if strings.TrimSpace(p.StorageHostDir) == "" {
		return "", fmt.Errorf("StorageHostDir is required so PVCs survive Docker restarts")
	}
	if strings.TrimSpace(p.EscrowHostDir) == "" {
		return "", fmt.Errorf("EscrowHostDir is required so hub-operator mounts %s", escrow.NodeEscrowDir)
	}
	nodeImage := p.NodeImage
	if nodeImage == "" {
		nodeImage = PinnedNodeImage
	}
	httpPort := p.HTTPPort
	if httpPort == 0 {
		httpPort = 80
	}
	httpsPort := p.HTTPSPort
	if httpsPort == 0 {
		httpsPort = 443
	}
	npStart := p.NodePortStart
	if npStart == 0 {
		npStart = 30000
	}

	var b strings.Builder
	b.WriteString("kind: Cluster\n")
	b.WriteString("apiVersion: kind.x-k8s.io/v1alpha4\n")
	b.WriteString("networking:\n")
	b.WriteString("  disableDefaultCNI: true\n")
	b.WriteString("  kubeProxyMode: none\n")
	if p.APIHostPort > 0 {
		fmt.Fprintf(&b, "  apiServerPort: %d\n", p.APIHostPort)
	}
	b.WriteString("containerdConfigPatches:\n")
	b.WriteString("- |\n")
	b.WriteString("  [plugins.\"io.containerd.grpc.v1.cri\".registry]\n")
	b.WriteString("    config_path = \"/etc/containerd/certs.d\"\n")
	b.WriteString("kubeadmConfigPatches:\n")
	b.WriteString("- |\n")
	b.WriteString("  kind: ClusterConfiguration\n")
	b.WriteString("  apiServer:\n")
	b.WriteString("    extraArgs:\n")
	fmt.Fprintf(&b, "      service-node-port-range: %s\n", p.NodePortRange())
	b.WriteString("- |\n")
	b.WriteString("  kind: KubeletConfiguration\n")
	b.WriteString("  serializeImagePulls: false\n")
	b.WriteString("  maxParallelImagePulls: 2\n")
	b.WriteString("  evictionHard:\n")
	b.WriteString("    imagefs.available: \"5%\"\n")
	b.WriteString("    nodefs.available: \"5%\"\n")
	b.WriteString("nodes:\n")
	b.WriteString("- role: control-plane\n")
	fmt.Fprintf(&b, "  image: %s\n", nodeImage)
	b.WriteString("  extraMounts:\n")
	fmt.Fprintf(&b, "  - hostPath: %s\n", p.StorageHostDir)
	b.WriteString("    containerPath: /var/local-path-provisioner\n")
	fmt.Fprintf(&b, "  - hostPath: %s\n", p.EscrowHostDir)
	fmt.Fprintf(&b, "    containerPath: %s\n", escrow.NodeEscrowDir)
	b.WriteString("  - hostPath: /var/run/docker.sock\n")
	b.WriteString("    containerPath: /var/run/docker.sock\n")
	b.WriteString("  extraPortMappings:\n")
	fmt.Fprintf(&b, "  - containerPort: 80\n    hostPort: %d\n    listenAddress: \"127.0.0.1\"\n    protocol: TCP\n", httpPort)
	fmt.Fprintf(&b, "  - containerPort: 443\n    hostPort: %d\n    listenAddress: \"127.0.0.1\"\n    protocol: TCP\n", httpsPort)
	for i := 0; i < NodePortCount; i++ {
		port := npStart + i
		fmt.Fprintf(&b, "  - containerPort: %d\n    hostPort: %d\n    listenAddress: \"127.0.0.1\"\n    protocol: TCP\n", port, port)
	}
	return b.String(), nil
}
