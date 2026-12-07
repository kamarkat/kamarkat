package local

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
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

	// LocalHubGatewayServiceName is the Service name on CAPD spoke clusters
	// bridging *.hubDomain to the hub kind node's hostNetwork Gateway ports.
	LocalHubGatewayServiceName = "kakt-local-hub-gateway"

	// LocalSeaweedS3ServiceName is the Service name bridging SeaweedFS S3 into spokes.
	LocalSeaweedS3ServiceName = "seaweedfs-s3"

	// LocalSeaweedS3ServicePort is the cluster port for SeaweedFS S3 inside spokes.
	LocalSeaweedS3ServicePort = 8333

	// LocalSpokeBridgeSecretName is the CRS Secret in platform-capi carrying the bridge manifests.
	LocalSpokeBridgeSecretName = "local-spoke-bridges"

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
				"kubernetes.io/service-name":             serviceName,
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

// BuildSpokeBridgeCRSSecret renders the platform-capi ClusterResourceSet Secret
// that delivers selectorless Services and EndpointSlices for the hub Gateway,
// SeaweedFS S3, local OCI registry, and Gitea into CAPD managed clusters.
func BuildSpokeBridgeCRSSecret(hubNodeIP, regIP, giteaIP string, seaweedNodePort int) (string, error) {
	if strings.TrimSpace(hubNodeIP) == "" {
		return "", fmt.Errorf("local spoke bridge: hub node IP is empty")
	}
	if strings.TrimSpace(regIP) == "" {
		return "", fmt.Errorf("local spoke bridge: registry IP is empty")
	}
	if strings.TrimSpace(giteaIP) == "" {
		return "", fmt.Errorf("local spoke bridge: gitea IP is empty")
	}
	if seaweedNodePort <= 0 {
		return "", fmt.Errorf("local spoke bridge: seaweedfs NodePort must be > 0, got %d", seaweedNodePort)
	}

	multiPortService := func(name string, ports ...[]any) map[string]any {
		plist := make([]map[string]any, 0, len(ports))
		for _, p := range ports {
			plist = append(plist, map[string]any{
				"name":       p[0],
				"port":       p[1],
				"targetPort": p[2],
				"protocol":   "TCP",
			})
		}
		return map[string]any{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata": map[string]any{
				"name":      name,
				"namespace": LocalServiceNamespace,
			},
			"spec": map[string]any{
				"type":  "ClusterIP",
				"ports": plist,
			},
		}
	}
	multiPortSlice := func(svcName, ip string, ports ...[]any) map[string]any {
		plist := make([]map[string]any, 0, len(ports))
		for _, p := range ports {
			plist = append(plist, map[string]any{
				"name":     p[0],
				"port":     p[1],
				"protocol": "TCP",
			})
		}
		return map[string]any{
			"apiVersion": "discovery.k8s.io/v1",
			"kind":       "EndpointSlice",
			"metadata": map[string]any{
				"name":      svcName + "-1",
				"namespace": LocalServiceNamespace,
				"labels": map[string]string{
					"kubernetes.io/service-name":             svcName,
					"endpointslice.kubernetes.io/managed-by": localServiceFieldManager,
				},
			},
			"addressType": "IPv4",
			"endpoints": []map[string]any{
				{
					"addresses":  []string{strings.TrimSpace(ip)},
					"conditions": map[string]any{"ready": true},
				},
			},
			"ports": plist,
		}
	}

	payloadObjs := []map[string]any{
		{
			"apiVersion": "v1",
			"kind":       "Namespace",
			"metadata": map[string]any{
				"name": LocalServiceNamespace,
				"labels": map[string]string{
					"topology.platform.io/role": "spoke",
				},
			},
		},
		multiPortService(LocalHubGatewayServiceName, []any{"https", 443, 443}, []any{"http", 80, 80}),
		multiPortSlice(LocalHubGatewayServiceName, hubNodeIP, []any{"https", 443}, []any{"http", 80}),
		multiPortService(LocalSeaweedS3ServiceName, []any{"s3", LocalSeaweedS3ServicePort, seaweedNodePort}),
		multiPortSlice(LocalSeaweedS3ServiceName, hubNodeIP, []any{"s3", seaweedNodePort}),
		selectorlessService(LocalRegistryServiceName, "oci", LocalRegistryServicePort),
		manualEndpointSlice(LocalRegistryServiceName, "oci", LocalRegistryServicePort, regIP),
		selectorlessService(LocalGiteaServiceName, "http", LocalGiteaServicePort),
		manualEndpointSlice(LocalGiteaServiceName, "http", LocalGiteaServicePort, giteaIP),
	}

	var payloadDocs []string
	for _, obj := range payloadObjs {
		raw, err := yaml.Marshal(obj)
		if err != nil {
			return "", fmt.Errorf("marshal spoke bridge payload: %w", err)
		}
		payloadDocs = append(payloadDocs, strings.TrimSpace(string(raw)))
	}

	secretObj := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": map[string]any{
			"name":      LocalSpokeBridgeSecretName,
			"namespace": constants.NamespaceCAPI,
		},
		"type": "addons.cluster.x-k8s.io/resource-set",
		"stringData": map[string]string{
			"bridges.yaml": strings.Join(payloadDocs, "\n---\n") + "\n",
		},
	}
	nsCAPI := map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name": constants.NamespaceCAPI,
			"labels": map[string]string{
				"name":                      constants.NamespaceCAPI,
				"topology.platform.io/role": "hub",
			},
		},
	}

	var outDocs []string
	for _, obj := range []any{nsCAPI, secretObj} {
		raw, err := yaml.Marshal(obj)
		if err != nil {
			return "", fmt.Errorf("marshal spoke bridge CRS Secret: %w", err)
		}
		outDocs = append(outDocs, strings.TrimSpace(string(raw)))
	}
	return strings.Join(outDocs, "\n---\n") + "\n", nil
}

// ReconcileLocalSpokeBridgeCRS reconciles the platform-capi/local-spoke-bridges
// ClusterResourceSet Secret with live kind-network container IPs so CAPD managed
// clusters reach the hub Gateway and SeaweedFS S3 through provider-values bridges.
func ReconcileLocalSpokeBridgeCRS(ctx context.Context, kubeconfigPath, instanceName, clusterName string, seaweedNodePort int) error {
	if strings.TrimSpace(kubeconfigPath) == "" {
		return fmt.Errorf("reconcile local spoke bridges: kubeconfigPath is empty")
	}
	hubNodeIP, err := containerKindIP(ctx, clusterName+"-control-plane")
	if err != nil {
		return err
	}
	regIP, err := containerKindIP(ctx, RegistryContainerName(instanceName))
	if err != nil {
		return err
	}
	giteaIP, err := containerKindIP(ctx, GiteaContainerName(instanceName))
	if err != nil {
		return err
	}
	manifest, err := BuildSpokeBridgeCRSSecret(hubNodeIP, regIP, giteaIP, seaweedNodePort)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "kubectl", "--kubeconfig", kubeconfigPath,
		"apply", "--server-side", "--force-conflicts", "--field-manager="+localServiceFieldManager, "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("apply spoke bridge CRS for %s: %w\n%s", instanceName, err, strings.TrimSpace(string(out)))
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
			if err := ReconcileLocalExternalServices(ctx, kubeconfigPath, st.Name); err != nil {
				return err
			}
			return ReconcileLocalSpokeBridgeCRS(ctx, kubeconfigPath, st.Name, st.ClusterName, st.Ports.SeaweedS3NodePort)
		}
	}
	return nil
}
