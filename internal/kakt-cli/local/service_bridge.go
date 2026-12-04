package local

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	// LocalServiceNamespace holds the selectorless Services that expose local
	// host/container substitutes (registry, Gitea) to in-cluster pods in the
	// local harness namespace without changing platform CoreDNS or touching
	// platform namespaces.
	LocalServiceNamespace = LocalInfraNamespace

	// LocalRegistryServiceName is the Kubernetes Service name for the local OCI registry.
	LocalRegistryServiceName = "kakt-local-registry"

	// LocalGiteaServiceName is the Kubernetes Service name for the local Gitea host.
	LocalGiteaServiceName = "kakt-local-gitea"

	// LocalRegistryServicePort is the OCI registry port inside the Service & EndpointSlice.
	LocalRegistryServicePort = 5000

	// LocalGiteaServicePort is the Gitea HTTP port inside the Service & EndpointSlice.
	LocalGiteaServicePort = 3000

	localServiceFieldManager = "kamarkat-local-service-bridge"
)

// LocalRegistryServiceHost returns the cluster-internal Service FQDN for the local OCI registry.
func LocalRegistryServiceHost() string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", LocalRegistryServiceName, LocalServiceNamespace)
}

// LocalRegistryServiceShortHost returns the cluster-local <svc>.<ns>.svc name for the local OCI registry.
func LocalRegistryServiceShortHost() string {
	return fmt.Sprintf("%s.%s.svc", LocalRegistryServiceName, LocalServiceNamespace)
}

// LocalGiteaServiceHost returns the cluster-internal Service FQDN for the local Gitea host.
func LocalGiteaServiceHost() string {
	return fmt.Sprintf("%s.%s.svc.cluster.local", LocalGiteaServiceName, LocalServiceNamespace)
}

// LocalGiteaClusterURL returns the cluster-internal HTTP base URL for the local Gitea Service.
func LocalGiteaClusterURL() string {
	return fmt.Sprintf("http://%s:%d", LocalGiteaServiceHost(), LocalGiteaServicePort)
}

// BuildExternalServiceBridgeManifests renders selectorless ClusterIP Services
// and manually managed EndpointSlices bridging external kind-network containers
// (local OCI registry and Gitea) into cluster.local DNS.
func BuildExternalServiceBridgeManifests(registryIP, giteaIP string) (string, error) {
	if strings.TrimSpace(registryIP) == "" {
		return "", fmt.Errorf("local service bridge: registry IP is empty")
	}
	if strings.TrimSpace(giteaIP) == "" {
		return "", fmt.Errorf("local service bridge: gitea IP is empty")
	}

	objs := []map[string]any{
		selectorlessService(LocalRegistryServiceName, "oci", LocalRegistryServicePort),
		manualEndpointSlice(LocalRegistryServiceName, "oci", LocalRegistryServicePort, registryIP),
		selectorlessService(LocalGiteaServiceName, "http", LocalGiteaServicePort),
		manualEndpointSlice(LocalGiteaServiceName, "http", LocalGiteaServicePort, giteaIP),
	}

	var docs []string
	for _, obj := range objs {
		raw, err := yaml.Marshal(obj)
		if err != nil {
			return "", fmt.Errorf("marshal local service bridge manifest: %w", err)
		}
		docs = append(docs, strings.TrimSpace(string(raw)))
	}
	return strings.Join(docs, "\n---\n") + "\n", nil
}

func selectorlessService(name, portName string, port int) map[string]any {
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Service",
		"metadata": map[string]any{
			"name":      name,
			"namespace": LocalServiceNamespace,
		},
		"spec": map[string]any{
			"type": "ClusterIP",
			"ports": []map[string]any{
				{
					"name":       portName,
					"port":       port,
					"targetPort": port,
					"protocol":   "TCP",
				},
			},
		},
	}
}

func manualEndpointSlice(serviceName, portName string, port int, ip string) map[string]any {
	return map[string]any{
		"apiVersion": "discovery.k8s.io/v1",
		"kind":       "EndpointSlice",
		"metadata": map[string]any{
			"name":      serviceName + "-1",
			"namespace": LocalServiceNamespace,
			"labels": map[string]string{
				"kubernetes.io/service-name":               serviceName,
				"endpointslice.kubernetes.io/managed-by": localServiceFieldManager,
			},
		},
		"addressType": "IPv4",
		"endpoints": []map[string]any{
			{
				"addresses": []string{strings.TrimSpace(ip)},
				"conditions": map[string]any{
					"ready": true,
				},
			},
		},
		"ports": []map[string]any{
			{
				"name":     portName,
				"port":     port,
				"protocol": "TCP",
			},
		},
	}
}

func containerKindIP(ctx context.Context, containerName string) (string, error) {
	out, err := exec.CommandContext(ctx, "docker", "inspect", "-f",
		`{{with index .NetworkSettings.Networks "kind"}}{{.IPAddress}}{{end}}`, containerName).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("inspect %s IP on kind network: %w\n%s", containerName, err, strings.TrimSpace(string(out)))
	}
	ip := strings.TrimSpace(string(out))
	if ip == "" {
		return "", fmt.Errorf("container %s has no IPv4 address on the kind network", containerName)
	}
	return ip, nil
}

// ReconcileLocalExternalServices reconciles the selectorless ClusterIP Services
// and EndpointSlices in platform-ops for instanceName's local OCI registry and
// Gitea containers.
func ReconcileLocalExternalServices(ctx context.Context, kubeconfigPath, instanceName string) error {
	if strings.TrimSpace(kubeconfigPath) == "" {
		return fmt.Errorf("reconcile local external services: kubeconfigPath is empty")
	}
	regIP, err := containerKindIP(ctx, RegistryContainerName(instanceName))
	if err != nil {
		return err
	}
	giteaIP, err := containerKindIP(ctx, GiteaContainerName(instanceName))
	if err != nil {
		return err
	}
	manifests, err := BuildExternalServiceBridgeManifests(regIP, giteaIP)
	if err != nil {
		return err
	}

	if err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"get", "namespace", LocalServiceNamespace).Run(); err != nil {
		if out, cerr := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
			"create", "namespace", LocalServiceNamespace).CombinedOutput(); cerr != nil &&
			!strings.Contains(string(out), "AlreadyExists") {
			return fmt.Errorf("create namespace %s: %w\n%s", LocalServiceNamespace, cerr, strings.TrimSpace(string(out)))
		}
	}

	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"apply", "--server-side", "--force-conflicts", "--field-manager="+localServiceFieldManager, "-f", "-")
	cmd.Stdin = strings.NewReader(manifests)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apply local external services for %s: %w\n%s", instanceName, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// ReconcileExternalServicesForCluster resolves the local instance matching
// clusterName and reconciles its selectorless Services and EndpointSlices.
func ReconcileExternalServicesForCluster(ctx context.Context, kubeconfigPath, clusterName string) error {
	states, err := ListStates()
	if err != nil {
		return nil
	}
	for _, st := range states {
		if st.ClusterName == clusterName || st.MgmtClusterName == clusterName {
			return ReconcileLocalExternalServices(ctx, kubeconfigPath, st.Name)
		}
	}
	return nil
}
