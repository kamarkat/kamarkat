package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// EnsureCluster creates or safely reuses the instance's kind cluster.
// Reusing an existing cluster refreshes its kubeconfig, restarts a stopped
// control-plane container, waits for API reachability, verifies the Kubernetes
// minor floor and Cilium (no kindnet), and refuses mismatches with an explicit
// remedy instead of silently recreating.
func EnsureCluster(ctx context.Context, kindBin, clusterName, kubeconfigPath string, cfg ClusterConfigParams) error {
	if err := CheckKindMinVersion(ctx, kindBin, KindMinVersion); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(kubeconfigPath), 0o700); err != nil {
		return fmt.Errorf("create kubeconfig dir: %w", err)
	}
	if err := os.MkdirAll(cfg.StorageHostDir, 0o755); err != nil {
		return fmt.Errorf("create storage host dir: %w", err)
	}

	exists, err := ClusterExists(ctx, kindBin, clusterName)
	if err != nil {
		return err
	}

	if exists {
		if err := refreshExistingCluster(ctx, kindBin, clusterName, kubeconfigPath, cfg.InstanceName); err != nil {
			return err
		}
	} else {
		configYAML, err := RenderKindConfig(cfg)
		if err != nil {
			return err
		}
		cfgPath := filepath.Join(filepath.Dir(kubeconfigPath), "kind-config.yaml")
		if err := os.WriteFile(cfgPath, []byte(configYAML), 0o600); err != nil {
			return fmt.Errorf("write kind config: %w", err)
		}
		cmd := exec.CommandContext(ctx, kindBin, "create", "cluster",
			"--name", clusterName,
			"--kubeconfig", kubeconfigPath,
			"--config", cfgPath,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("kind create cluster %s: %w\n%s", clusterName, err, strings.TrimSpace(string(out)))
		}
	}

	minMinor, err := ExpectedK8sMinor()
	if err != nil {
		return err
	}
	if err := CheckKubernetesFloor(ctx, kubeconfigPath, clusterName, cfg.InstanceName, minMinor); err != nil {
		return err
	}
	if err := CheckNoKindnet(ctx, kubeconfigPath, clusterName, cfg.InstanceName); err != nil {
		return err
	}
	if err := ApplyConntrackTimeout(ctx, clusterName); err != nil {
		fmt.Printf("[local] warning: %v\n", err)
	}
	if err := PrepareLocalNode(ctx, kubeconfigPath); err != nil {
		return err
	}
	return nil
}

// DeleteCluster deletes the named kind cluster if it exists.
func DeleteCluster(ctx context.Context, kindBin, clusterName, kubeconfigPath string) error {
	args := []string{"delete", "cluster", "--name", clusterName}
	if kubeconfigPath != "" {
		args = append(args, "--kubeconfig", kubeconfigPath)
	}
	out, err := exec.CommandContext(ctx, kindBin, args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("kind delete cluster %s: %w\n%s", clusterName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ClusterExists reports whether a kind cluster with the given name exists.
func ClusterExists(ctx context.Context, kindBin, clusterName string) (bool, error) {
	out, err := exec.CommandContext(ctx, kindBin, "get", "clusters").Output()
	if err != nil {
		return false, fmt.Errorf("kind get clusters: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == clusterName {
			return true, nil
		}
	}
	return false, nil
}

// ControlPlaneContainer returns the Docker container name for a kind cluster's
// primary control-plane node.
func ControlPlaneContainer(clusterName string) string {
	return clusterName + "-control-plane"
}

// CheckKindMinVersion ensures the installed kind binary meets KindMinVersion.
func CheckKindMinVersion(ctx context.Context, kindBin, minVersion string) error {
	out, err := exec.CommandContext(ctx, kindBin, "version").Output()
	if err != nil {
		return fmt.Errorf("run %s version: %w", kindBin, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) < 2 {
		return fmt.Errorf("unexpected %s version output: %q", kindBin, strings.TrimSpace(string(out)))
	}
	got := strings.TrimPrefix(fields[1], "v")
	if compareSemver(got, minVersion) < 0 {
		return fmt.Errorf("kind v%s is older than required v%s; upgrade kind or let `kakt local` download v%s",
			got, minVersion, minVersion)
	}
	return nil
}

func refreshExistingCluster(ctx context.Context, kindBin, clusterName, kubeconfigPath, instanceName string) error {
	writeKubeconfig := func() error {
		out, err := exec.CommandContext(ctx, kindBin, "get", "kubeconfig", "--name", clusterName).Output()
		if err != nil {
			return err
		}
		return os.WriteFile(kubeconfigPath, out, 0o600)
	}

	if err := writeKubeconfig(); err != nil {
		cp := ControlPlaneContainer(clusterName)
		if containerExists(ctx, cp) {
			_ = exec.CommandContext(ctx, "docker", "start", cp).Run()
			time.Sleep(3 * time.Second)
		}
		if err := writeKubeconfig(); err != nil {
			return fmt.Errorf("existing kind cluster %q is unreachable. Reset it with:\n  kakt local reset --name %s",
				clusterName, instanceName)
		}
	}

	for attempt := 0; attempt < 12; attempt++ {
		if err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"cluster-info", "--request-timeout=10s").Run(); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("cluster %q API server did not respond within 60s. Reset it with:\n  kakt local reset --name %s",
		clusterName, instanceName)
}

func containerExists(ctx context.Context, name string) bool {
	out, err := exec.CommandContext(ctx, "docker", "ps", "-a", "--format", "{{.Names}}").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) == name {
			return true
		}
	}
	return false
}

// CheckKubernetesFloor refuses an existing cluster whose server minor is below
// minMinor so callers never hit mysterious API incompatibilities mid-bootstrap.
func CheckKubernetesFloor(ctx context.Context, kubeconfigPath, clusterName, instanceName string, minMinor int) error {
	out, err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "version", "-o", "json").Output()
	if err != nil {
		return fmt.Errorf("read server version for %s: %w", clusterName, err)
	}
	var payload struct {
		ServerVersion struct {
			Minor string `json:"minor"`
		} `json:"serverVersion"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return fmt.Errorf("parse server version: %w", err)
	}
	digits := strings.TrimRight(payload.ServerVersion.Minor, "+")
	minor, err := strconv.Atoi(digits)
	if err != nil || minor == 0 {
		return fmt.Errorf("could not parse Kubernetes minor version %q", payload.ServerVersion.Minor)
	}
	if minor < minMinor {
		return fmt.Errorf("existing cluster %q runs Kubernetes 1.%d, but this bundle requires >= 1.%d.\n"+
			"A kind cluster cannot be upgraded in place; recreate it with:\n  kakt local reset --name %s",
			clusterName, minor, minMinor, instanceName)
	}
	return nil
}

// CheckNoKindnet refuses an existing cluster that uses kindnet (disableDefaultCNI=false),
// because CNI mode cannot be toggled on a live kind cluster.
func CheckNoKindnet(ctx context.Context, kubeconfigPath, clusterName, instanceName string) error {
	err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"-n", "kube-system", "get", "daemonset", "kindnet").Run()
	if err == nil {
		return fmt.Errorf("existing cluster %q uses kindnet instead of Cilium (disableDefaultCNI cannot be toggled in place).\n"+
			"Recreate it with:\n  kakt local reset --name %s", clusterName, instanceName)
	}
	return nil
}

// ApplyConntrackTimeout raises nf_conntrack TCP established timeout on the kind
// control-plane node to 86400s to match production and prevent idle SSE/HTTP resets.
func ApplyConntrackTimeout(ctx context.Context, clusterName string) error {
	cp := ControlPlaneContainer(clusterName)
	cmd := exec.CommandContext(ctx, "docker", "exec", cp, "sysctl", "-w",
		"net.netfilter.nf_conntrack_tcp_timeout_established=86400",
		"net.netfilter.nf_conntrack_tcp_timeout_time_wait=30",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("conntrack sysctl on %s skipped (%s): %w", cp, strings.TrimSpace(string(out)), err)
	}
	return nil
}

// PrepareLocalNode labels the single kind node with workload-location=on-prem,
// node-role.kubernetes.io/worker="", and sandbox.kamarkat.io/runtime=sandboxed,
// removes the control-plane NoSchedule taint so workloads schedule alongside
// hostNetwork ingress, and clears the default StorageClass annotation from
// kind's built-in `standard` class so `local-path` owns the default cleanly.
func PrepareLocalNode(ctx context.Context, kubeconfigPath string) error {
	for _, args := range [][]string{
		{"label", "nodes", "--all", "workload-location=on-prem", "node-role.kubernetes.io/worker=", "sandbox.kamarkat.io/runtime=sandboxed", "--overwrite"},
		{"taint", "nodes", "--all", "node-role.kubernetes.io/control-plane:NoSchedule-"},
	} {
		cmd := exec.CommandContext(ctx, "kubectl", append([]string{"--kubeconfig", kubeconfigPath}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil && !strings.Contains(string(out), "not found") {
			return fmt.Errorf("kubectl %s: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
	}
	// If kind created its built-in `standard` StorageClass as default, unset the
	// default annotation so `local-path` is the sole default StorageClass.
	_ = exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"annotate", "storageclass", "standard",
		"storageclass.kubernetes.io/is-default-class=false", "--overwrite").Run()
	return nil
}

// ConfigureRegistryOnNodes writes containerd certs.d hosts.toml and the CA
// certificate on every kind node, and publishes the `local-registry-hosting`
// ConfigMap in `kube-public`.
func ConfigureRegistryOnNodes(ctx context.Context, kindBin, clusterName, kubeconfigPath, registryContainer string, registryHostPort int, caCertPEM []byte) error {
	out, err := exec.CommandContext(ctx, kindBin, "get", "nodes", "--name", clusterName).Output()
	if err != nil {
		return fmt.Errorf("kind get nodes %s: %w", clusterName, err)
	}
	if len(caCertPEM) == 0 {
		return fmt.Errorf("configure containerd registry: CA certificate PEM is empty")
	}

	caPathOnNode := fmt.Sprintf("/etc/containerd/certs.d/%s:5000/ca.crt", registryContainer)
	localhostDir := fmt.Sprintf("/etc/containerd/certs.d/localhost:%d", registryHostPort)
	clusterDir := fmt.Sprintf("/etc/containerd/certs.d/%s:5000", registryContainer)
	localhostHosts := fmt.Sprintf("server = \"https://localhost:%d\"\n\n[host.\"https://%s:5000\"]\n  ca = %q\n", registryHostPort, registryContainer, caPathOnNode)
	clusterHosts := fmt.Sprintf("[host.\"https://%s:5000\"]\n  ca = %q\n", registryContainer, caPathOnNode)

	for _, node := range strings.Fields(string(out)) {
		writes := []struct {
			dir     string
			file    string
			content []byte
		}{
			{clusterDir, "ca.crt", caCertPEM},
			{clusterDir, "hosts.toml", []byte(clusterHosts)},
			{localhostDir, "hosts.toml", []byte(localhostHosts)},
		}
		for _, w := range writes {
			script := fmt.Sprintf("mkdir -p %s && cat > %s/%s", w.dir, w.dir, w.file)
			cmd := exec.CommandContext(ctx, "docker", "exec", "-i", node, "sh", "-c", script)
			cmd.Stdin = bytes.NewReader(w.content)
			if cmdOut, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("configure containerd registry (%s/%s) on %s: %w\n%s", w.dir, w.file, node, err, strings.TrimSpace(string(cmdOut)))
			}
		}
	}

	cm := fmt.Sprintf(`apiVersion: v1
kind: ConfigMap
metadata:
  name: local-registry-hosting
  namespace: kube-public
data:
  localRegistryHosting.v1: |
    host: "localhost:%d"
    help: "https://kind.sigs.k8s.io/docs/user/local-registry/"
`, registryHostPort)
	apply := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath, "apply", "-f", "-")
	apply.Stdin = bytes.NewBufferString(cm)
	if applyOut, err := apply.CombinedOutput(); err != nil {
		return fmt.Errorf("apply local-registry-hosting ConfigMap: %w\n%s", err, strings.TrimSpace(string(applyOut)))
	}
	return nil
}

func compareSemver(a, b string) int {
	pa := strings.Split(strings.TrimPrefix(a, "v"), ".")
	pb := strings.Split(strings.TrimPrefix(b, "v"), ".")
	for i := 0; i < 3; i++ {
		var va, vb int
		if i < len(pa) {
			va, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			vb, _ = strconv.Atoi(pb[i])
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}
