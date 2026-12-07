package bootstrap

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/kamarkat/kamarkat/internal/assets"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/capi"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/cluster"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/config"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/local"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/preflight"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/tenant"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/versions"
	"github.com/kamarkat/kamarkat/internal/platform"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

const (
	localCiliumAddonPath  = "manifests/spoke/spoke-bootstrap/cilium-addon-template.yaml"
	localCiliumConfigPath = "manifests/providers/local/k8s/cilium-config-base.yaml"
	localStorageClassPath = "manifests/providers/local/k8s/storage-local-path.yaml"
	localSandboxPath      = "manifests/providers/local/k8s/sandbox-runtime-cilium.yaml"
)

// LocalProvider implements Provider for Phase 1 Cluster Parity Mode (`kakt local`).
//
// One kind cluster serves as both bootstrap environment and management (hub)
// cluster:
//   - No cloud credentials or VMs
//   - No CAPI infrastructure/bootstrap/control-plane controllers or pivot (Phase 1)
//   - Cilium v1.20.4 with kubeProxyMode: none and API endpoint injected dynamically
//   - Every mutating method refuses any cluster whose nodes lack `kind://` providerID
type LocalProvider struct {
	clusterName string
	debug       bool
}

// NewLocalProvider builds a Provider for the single-cluster local parity flow.
func NewLocalProvider(clusterName string, debug bool) *LocalProvider {
	return &LocalProvider{
		clusterName: clusterName,
		debug:       debug,
	}
}

func (p *LocalProvider) Name() string { return constants.ProviderLocal }

// SingleNodeSchedulable reports that local parity untaints its single kind node
// and labels it with worker capacity so platform workloads schedule directly on it.
func (p *LocalProvider) SingleNodeSchedulable() bool { return true }

func (p *LocalProvider) Capabilities() CapabilityContract {
	return CapabilityContract{
		Version:      "local",
		StorageClass: "local-path",
		BlockStorage: true,
		LoadBalancer: false,
		GPU:          false,
		MaxNodes:     1,
	}
}

func (p *LocalProvider) PreflightValidators() []preflight.Validator {
	return []preflight.Validator{
		&preflight.DockerValidator{},
		&preflight.KindValidator{},
	}
}

// KindConfigPath returns empty: `kakt local up` renders and creates the pinned
// kind cluster before invoking bootstrap, and orchestrator reuses that cluster.
func (p *LocalProvider) KindConfigPath() string { return "" }

// ProvisionDayZero enforces the `kind://` cluster guard, installs Cilium v1.20.4
// (single cilium-operator replica + Gateway API CRDs + injected local control-plane
// API endpoint per C6), and applies the local-path / home StorageClasses and
// sandbox-runtime RuntimeClass.
func (p *LocalProvider) ProvisionDayZero(ctx context.Context, kubeconfig string) error {
	if err := escrow.RequireKindCluster(ctx, kubeconfig); err != nil {
		return err
	}

	ciliumManifest, err := p.RenderCiliumManifest(ctx, kubeconfig)
	if err != nil {
		return err
	}

	fmt.Println("[day0] Installing Cilium v1.20.4 + Gateway API CRDs onto kind cluster...")
	if err := applyManifestServerSide(ctx, kubeconfig, ciliumManifest); err != nil {
		return fmt.Errorf("apply Cilium onto kind cluster: %w", err)
	}
	if err := waitCiliumReady(ctx, kubeconfig); err != nil {
		return err
	}
	fmt.Println("[day0] ✓ Cilium CNI Ready")

	if err := p.applyLocalStorageAndRuntime(ctx, kubeconfig); err != nil {
		return err
	}
	return local.PrepareLocalNode(ctx, kubeconfig)
}

// RenderCiliumManifest builds the full Day-0 Cilium stream for the local kind
// cluster: Gateway API CRDs, single-replica Cilium workloads, and the local
// cilium-config ConfigMap with k8s-service-host/port dynamically injected (C6).
func (p *LocalProvider) RenderCiliumManifest(ctx context.Context, kubeconfig string) (string, error) {
	apiHost, apiPort, err := ResolveLocalAPIServerEndpoint(ctx, kubeconfig, p.clusterName)
	if err != nil {
		return "", err
	}
	return BuildLocalCiliumManifest(apiHost, apiPort)
}

// BuildLocalCiliumManifest assembles the pure local Cilium manifest stream for a
// known API server host and port (split from cluster lookup for unit testing).
func BuildLocalCiliumManifest(apiHost, apiPort string) (string, error) {
	gatewayCRDs, err := assets.ReadManifest("addons/gateway-api-crds.yaml")
	if err != nil {
		return "", fmt.Errorf("read Gateway API CRDs: %w", err)
	}

	ciliumRaw, err := readTemplateManifest(
		filepath.Dir(localCiliumAddonPath)+string(filepath.Separator),
		filepath.Base(localCiliumAddonPath),
		"cilium.yaml",
	)
	if err != nil {
		return "", fmt.Errorf("read local Cilium addon template: %w", err)
	}
	// Single-node kind cluster cannot schedule two cilium-operator hostPort pods.
	scaledCilium := useRecreateStrategyForCiliumOperator(cluster.ScaleCiliumOperator(string(ciliumRaw), 1))

	cfgRaw, err := platform.ReadFile(localCiliumConfigPath)
	if err != nil {
		return "", fmt.Errorf("read local cilium-config base at %s: %w", localCiliumConfigPath, err)
	}
	var cfgCM map[string]interface{}
	if err := yaml.Unmarshal(cfgRaw, &cfgCM); err != nil {
		return "", fmt.Errorf("parse local cilium-config base: %w", err)
	}
	meta, ok := cfgCM["metadata"].(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("%s has no metadata block", localCiliumConfigPath)
	}
	meta["name"] = "cilium-config"
	meta["namespace"] = constants.NamespaceKubeSystem
	delete(meta, "labels")
	cfgOut, err := yaml.Marshal(cfgCM)
	if err != nil {
		return "", fmt.Errorf("render local cilium-config ConfigMap: %w", err)
	}

	combined := string(gatewayCRDs) + "\n---\n" + scaledCilium + "\n---\n" + string(cfgOut)
	return cluster.InjectAPIServerEndpoint(combined, apiHost, apiPort)
}

var ciliumOperatorStrategyRe = regexp.MustCompile(`(?m)^([ \t]*)strategy:\n[ \t]*rollingUpdate:\n(?:[ \t]*max(?:Surge|Unavailable):[^\n]*\n)+[ \t]*type:\s*RollingUpdate\n`)

// useRecreateStrategyForCiliumOperator switches the single-replica
// cilium-operator Deployment from RollingUpdate to Recreate on local kind
// clusters. Without Recreate, `kubectl rollout restart deployment/cilium-operator`
// hangs forever on 1 node because hostPort 9963 prevents scheduling a surge pod
// while the running pod holds the port.
func useRecreateStrategyForCiliumOperator(manifest string) string {
	idx := strings.Index(manifest, "name: cilium-operator")
	for idx >= 0 {
		lookback := idx - 512
		if lookback < 0 {
			lookback = 0
		}
		if strings.Contains(manifest[lookback:idx], "kind: Deployment") {
			break
		}
		next := strings.Index(manifest[idx+1:], "name: cilium-operator")
		if next < 0 {
			return manifest
		}
		idx = idx + 1 + next
	}
	if idx < 0 {
		return manifest
	}
	end := idx + 3000
	if end > len(manifest) {
		end = len(manifest)
	}
	window := ciliumOperatorStrategyRe.ReplaceAllString(manifest[idx:end], "${1}strategy:\n${1}  type: Recreate\n")
	return manifest[:idx] + window + manifest[end:]
}

// ResolveLocalAPIServerEndpoint determines the internal IP and port of the kind
// control-plane node for Cilium agent API access without hardcoded profile IPs.
func ResolveLocalAPIServerEndpoint(ctx context.Context, kubeconfig, clusterName string) (string, string, error) {
	if kubeconfig != "" {
		nodeName := clusterName + "-control-plane"
		out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig,
			"get", "node", nodeName,
			"-o", "jsonpath={.status.addresses[?(@.type==\"InternalIP\")].address}",
		).Output()
		if err == nil {
			if ip := strings.TrimSpace(string(out)); ip != "" {
				return ip, "6443", nil
			}
		}
		// Fallback to first node's InternalIP if node name differs.
		out, err = exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig,
			"get", "nodes",
			"-o", "jsonpath={.items[0].status.addresses[?(@.type==\"InternalIP\")].address}",
		).Output()
		if err == nil {
			if ip := strings.TrimSpace(string(out)); ip != "" {
				return ip, "6443", nil
			}
		}
	}
	if cp := local.ControlPlaneContainer(clusterName); cp != "" {
		return cp, "6443", nil
	}
	return "", "", fmt.Errorf("cannot determine kind control-plane API endpoint for %q", clusterName)
}

func (p *LocalProvider) applyLocalStorageAndRuntime(ctx context.Context, kubeconfig string) error {
	for _, relPath := range []string{localStorageClassPath, localSandboxPath} {
		data, err := platform.ReadFile(relPath)
		if err != nil {
			return fmt.Errorf("read %s: %w", relPath, err)
		}
		cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig, "apply", "-f", "-")
		cmd.Stdin = bytes.NewReader(data)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("apply %s: %w\n%s", relPath, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// CAPIProviders returns the core CAPI, kubeadm bootstrap, kubeadm control-plane,
// and CAPD docker infrastructure providers at Kamarkat's pinned versions.
func (p *LocalProvider) CAPIProviders() []capi.CAPIProvider {
	return []capi.CAPIProvider{
		{Kind: "CoreProvider", Name: "cluster-api", Version: versions.CAPIVersion, Manifest: "core/capi-operator/providers/core-provider.yaml"},
		{Kind: "BootstrapProvider", Name: "kubeadm", Version: versions.KubeadmBootstrapProviderVersion, Manifest: "core/capi-operator/providers/bootstrap-provider-kubeadm.yaml"},
		{Kind: "ControlPlaneProvider", Name: "kubeadm", Version: versions.KubeadmControlPlaneProviderVersion, Manifest: "core/capi-operator/providers/controlplane-provider-kubeadm.yaml"},
		{Kind: "InfrastructureProvider", Name: constants.ProviderDocker, Version: versions.DockerInfraProviderVersion, Manifest: "core/capi-operator/providers/infrastructure-provider-docker.yaml"},
	}
}

func (p *LocalProvider) OnCAPIInit(_ context.Context, _, _, _ string) error { return nil }

// ProvisionManagementCluster validates that the target is kind://, verifies the
// escrow client is configured, records topology to GitOps, and stages the cluster's
// kubeconfig Secret in `platform-capi` so downstream phases match cloud parity.
func (p *LocalProvider) ProvisionManagementCluster(ctx context.Context, cfg *ProvisionConfig) error {
	if err := escrow.RequireKindCluster(ctx, cfg.BootstrapKubeconfig); err != nil {
		return err
	}
	if _, err := escrow.NewEscrowClient(ctx, ""); err != nil {
		return fmt.Errorf("the local cluster's escrow must be configured before provisioning: %w", err)
	}
	if err := p.EnsureTopologyRecorded(cfg.GitopsDir); err != nil {
		return fmt.Errorf("record local hub topology: %w", err)
	}
	if err := p.ensureHubKubeconfigSecret(ctx, cfg.BootstrapKubeconfig); err != nil {
		return err
	}
	fmt.Println("[cluster-provision] ✓ Local kind cluster ready as Management Cluster")
	return nil
}

func (p *LocalProvider) ensureHubKubeconfigSecret(ctx context.Context, kubeconfigPath string) error {
	raw, err := os.ReadFile(kubeconfigPath)
	if err != nil || len(raw) == 0 {
		return fmt.Errorf("read bootstrap kubeconfig %s: %w", kubeconfigPath, err)
	}
	tmpFile, err := os.CreateTemp("", "kakt-local-kc-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmpFile.Name())
	if _, err := tmpFile.Write(raw); err != nil {
		tmpFile.Close()
		return err
	}
	tmpFile.Close()

	nsCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"create", "namespace", constants.NamespaceCAPI, "--dry-run=client", "-o", "yaml")
	if nsOut, err := nsCmd.Output(); err == nil {
		apply := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "apply", "-f", "-")
		apply.Stdin = bytes.NewReader(nsOut)
		_, _ = apply.CombinedOutput()
	}

	secCmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"create", "secret", "generic", p.clusterName+"-kubeconfig",
		"-n", constants.NamespaceCAPI,
		"--from-file=value="+tmpFile.Name(),
		"--dry-run=client", "-o", "yaml",
	)
	secYAML, err := secCmd.Output()
	if err != nil {
		return fmt.Errorf("render %s-kubeconfig secret: %w", p.clusterName, err)
	}
	apply := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "apply", "-f", "-")
	apply.Stdin = bytes.NewReader(secYAML)
	if out, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("apply %s-kubeconfig secret: %w\n%s", p.clusterName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// PivotMove is a no-op in Phase 1 because one kind cluster hosts both roles;
// it still escrows the kubeconfig so recovery behaves identically to cloud boxes.
func (p *LocalProvider) PivotMove(ctx context.Context, cfg *PivotConfig) (string, error) {
	if err := escrow.RequireKindCluster(ctx, cfg.BootstrapKubeconfig); err != nil {
		return "", err
	}
	escrowMgmtKubeconfig(ctx, cfg.GitopsDir, p.clusterName, cfg.BootstrapKubeconfig)
	fmt.Println("[pivot] ✓ Local single-cluster mode — no CAPI pivot required")
	return cfg.BootstrapKubeconfig, nil
}

// PivotReady is a no-op in Phase 1 after verifying the cluster is kind://.
func (p *LocalProvider) PivotReady(ctx context.Context, mgmtKubeconfig string) error {
	return escrow.RequireKindCluster(ctx, mgmtKubeconfig)
}

// ClusterClassPaths returns nil in Phase 1 (C7: no ClusterClasses until Phase 3).
func (p *LocalProvider) ClusterClassPaths() []string { return nil }

func (p *LocalProvider) OnPlatformPreReqs(ctx context.Context, kubeconfig string) error {
	if err := escrow.RequireKindCluster(ctx, kubeconfig); err != nil {
		return err
	}
	return p.applyLocalStorageAndRuntime(ctx, kubeconfig)
}

func (p *LocalProvider) Finalize(ctx context.Context, cfg *FinalizeConfig) (string, error) {
	if err := escrow.RequireKindCluster(ctx, cfg.MgmtKubeconfig); err != nil {
		return "", err
	}
	configMgr := &config.Manager{
		BootstrapKubeconfig: cfg.MgmtKubeconfig,
		ClusterName:         cfg.ClusterName,
		Namespace:           cfg.Namespace,
	}
	kubeconfigPath, err := configMgr.SaveKubeconfig(ctx)
	if err != nil {
		return "", fmt.Errorf("save local kubeconfig: %w", err)
	}
	fmt.Printf("[finalize] ✓ Kubeconfig saved to %s\n", kubeconfigPath)

	if cfg.MergeKubeconfig {
		if err := configMgr.MergeKubeconfig(ctx, kubeconfigPath); err != nil {
			fmt.Printf("[finalize] Warning: failed to merge kubeconfig: %v\n", err)
		} else {
			fmt.Println("[finalize] ✓ Kubeconfig merged into ~/.kube/config")
		}
	}
	return kubeconfigPath, nil
}

// EnsureTopologyRecorded writes registry/clusters/<name>/generated/hub-cluster.yaml
// in the tenant GitOps repository when it does not already exist (C7).
func (p *LocalProvider) EnsureTopologyRecorded(gitopsDir string) error {
	if strings.TrimSpace(gitopsDir) == "" || strings.TrimSpace(p.clusterName) == "" {
		return nil
	}
	dir := filepath.Join(gitopsDir, tenant.RegistryDir, "clusters", p.clusterName, "generated")
	target := filepath.Join(dir, "hub-cluster.yaml")
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	content := fmt.Sprintf(`# Local parity node layout written by Day-0 (C7).
# No CAPI ClusterClass resources exist in Phase 1; recorded as a core ConfigMap
# so the ADR-045 <cluster>-generated Application reconciles without custom CRDs.
apiVersion: v1
kind: ConfigMap
metadata:
  name: %s-local-topology
  namespace: platform-ops
  labels:
    kamarkat.io/provider: local
    kamarkat.io/cluster: %s
data:
  topology: |
    provider: local
    controlPlane:
      replicas: 1
      schedulable: true
    workers:
      replicas: 0
`, p.clusterName, p.clusterName)
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", target, err)
	}
	fmt.Printf("[cluster-provision] ✓ local topology recorded at %s/clusters/%s/generated/hub-cluster.yaml\n",
		tenant.RegistryDir, p.clusterName)
	return nil
}

func (p *LocalProvider) OperatorWebhookPatterns() []string { return []string{"capd"} }

func applyManifestServerSide(ctx context.Context, kubeconfig, manifest string) error {
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig,
		"apply", "--server-side", "--force-conflicts", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func waitCiliumReady(ctx context.Context, kubeconfig string) error {
	deadline := time.Now().Add(4 * time.Minute)
	for {
		dsErr := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig,
			"-n", constants.NamespaceKubeSystem, "rollout", "status", "daemonset/cilium", "--timeout=30s").Run()
		opErr := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfig,
			"-n", constants.NamespaceKubeSystem, "rollout", "status", "deployment/cilium-operator", "--timeout=30s").Run()
		if dsErr == nil && opErr == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for Cilium DaemonSet and operator on kind cluster (dsErr=%v, opErr=%v)", dsErr, opErr)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}
