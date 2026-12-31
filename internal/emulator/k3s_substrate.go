package emulator

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsclientset "k8s.io/apiextensions-apiserver/pkg/client/clientset/clientset"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// MeasuredIdlePlatformRSSBytes is the Phase 1 measured guest RSS with 0 workers (k3s + containerd + Substrate + kagent + kakt-emu + Postgres + versitygw).
	MeasuredIdlePlatformRSSBytes int64 = 1417 << 20
	// MeasuredIdleWorkerRSSBytes is the Phase 1 measured RSS of one idle ateworker-gvisor pod.
	MeasuredIdleWorkerRSSBytes int64 = 48 << 20
	// PlatformBaselineBytes is the measured non-worker baseline + Waypoint bundle + page-cache headroom inside the 3 GiB VM (yields 4 x 150Mi workers).
	PlatformBaselineBytes int64 = 2472 << 20
	// SubstrateMemoryReserveBytes matches ateworker-gvisor's fixed 64 MiB reserve (ADR-124 / §1).
	SubstrateMemoryReserveBytes int64 = 64 << 20
	// MaxGuestVMMemoryBytes is the 3 GiB hard cap per §1.
	MaxGuestVMMemoryBytes int64 = 3 << 30

	DefaultK3sKubeconfigPath = "/etc/rancher/k3s/k3s.yaml"
	GuestKamarkatPlatformDir = "/opt/kamarkat"
)

// K3sWorkerSizing captures derived WorkerPool sizing from §1 / §A3.3.
type K3sWorkerSizing struct {
	VMMemoryBytes      int64
	WorkerRequestBytes int64
	WorkerLimitBytes   int64
	SessionCeiling     string
	SessionCeilingRaw  int64
	WorkerReplicas     int64
}

func validateK3sKagentSizing(cfg Config) error {
	_, err := ComputeK3sWorkerSizing(cfg, PlatformBaselineBytes)
	return err
}

func parseMemoryQuantity(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	for _, suf := range []string{"KiB", "MiB", "GiB", "TiB"} {
		if strings.HasSuffix(s, suf) {
			s = strings.TrimSuffix(s, "B")
			break
		}
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, err
	}
	return q.Value(), nil
}

// ComputeK3sWorkerSizing validates required §B4 fields and computes §1 WorkerPool replicas and §A3.3 runtimeDefaults.
func ComputeK3sWorkerSizing(cfg Config, baselineBytes int64) (K3sWorkerSizing, error) {
	if strings.TrimSpace(cfg.Kagent.WorkerPoolName) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerPoolName is required")
	}
	if strings.TrimSpace(cfg.VM.Memory) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: vm.memory is required in substrate: k3s mode")
	}
	if strings.TrimSpace(cfg.Kagent.WorkerMemoryRequest) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerMemoryRequest is required")
	}
	if strings.TrimSpace(cfg.Kagent.WorkerMemoryLimit) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerMemoryLimit is required")
	}
	if strings.TrimSpace(cfg.Kagent.WorkerCPURequest) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerCpuRequest is required")
	}
	if strings.TrimSpace(cfg.Kagent.WorkerCPULimit) == "" {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerCpuLimit is required")
	}

	vmBytes, err := parseMemoryQuantity(cfg.VM.Memory)
	if err != nil {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: invalid vm.memory %q: %w", cfg.VM.Memory, err)
	}
	reqBytes, err := parseMemoryQuantity(cfg.Kagent.WorkerMemoryRequest)
	if err != nil {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: invalid kagent.workerMemoryRequest %q: %w", cfg.Kagent.WorkerMemoryRequest, err)
	}
	limBytes, err := parseMemoryQuantity(cfg.Kagent.WorkerMemoryLimit)
	if err != nil {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: invalid kagent.workerMemoryLimit %q: %w", cfg.Kagent.WorkerMemoryLimit, err)
	}
	if _, err := resource.ParseQuantity(strings.TrimSpace(cfg.Kagent.WorkerCPURequest)); err != nil {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: invalid kagent.workerCpuRequest %q: %w", cfg.Kagent.WorkerCPURequest, err)
	}
	if _, err := resource.ParseQuantity(strings.TrimSpace(cfg.Kagent.WorkerCPULimit)); err != nil {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: invalid kagent.workerCpuLimit %q: %w", cfg.Kagent.WorkerCPULimit, err)
	}

	if vmBytes > MaxGuestVMMemoryBytes {
		return K3sWorkerSizing{}, fmt.Errorf("VMMemoryInsufficient: vm.memory %s exceeds hard 3 GiB ceiling", cfg.VM.Memory)
	}
	if reqBytes <= 0 {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: workerMemoryRequest must be positive")
	}
	if limBytes <= SubstrateMemoryReserveBytes {
		return K3sWorkerSizing{}, fmt.Errorf("KagentConfigIncomplete: kagent.workerMemoryLimit (%s) must exceed Substrate's 64Mi reserve", cfg.Kagent.WorkerMemoryLimit)
	}
	avail := vmBytes - baselineBytes
	if avail < reqBytes {
		return K3sWorkerSizing{}, fmt.Errorf(
			"VMMemoryInsufficient: platform baseline (%d MiB) + one workerMemoryRequest (%d MiB) exceeds vm.memory (%d MiB)",
			baselineBytes>>20, reqBytes>>20, vmBytes>>20,
		)
	}
	replicas := avail / reqBytes
	if replicas < 1 {
		replicas = 1
	}
	ceilingBytes := limBytes - SubstrateMemoryReserveBytes
	ceilingMi := ceilingBytes >> 20
	return K3sWorkerSizing{
		VMMemoryBytes:      vmBytes,
		WorkerRequestBytes: reqBytes,
		WorkerLimitBytes:   limBytes,
		SessionCeiling:     fmt.Sprintf("%dMi", ceilingMi),
		SessionCeilingRaw:  ceilingBytes,
		WorkerReplicas:     replicas,
	}, nil
}

// detectGuestNodeIP returns explicit NodeIP or picks a non-loopback UP IPv4 interface on the guest.
func detectGuestNodeIP(explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		if ip := net.ParseIP(s); ip != nil {
			return ip.String(), nil
		}
		return "", fmt.Errorf("EmuSubstrateMismatch: invalid nodeIp %q", explicit)
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		if ifc.Name == "cni0" || strings.HasPrefix(ifc.Name, "flannel") || strings.HasPrefix(ifc.Name, "lxc") || strings.HasPrefix(ifc.Name, "veth") || strings.HasPrefix(ifc.Name, "docker") {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil {
				if v4 := ipnet.IP.To4(); v4 != nil && !v4.IsLoopback() && !v4.IsLinkLocalUnicast() {
					return v4.String(), nil
				}
			}
		}
	}
	return "", fmt.Errorf("EmuSubstrateMismatch: cannot detect non-loopback IPv4 guest nodeIp for k3s EndpointSlices")
}

// startHTTPSExact binds an exact loopback port with TLS, failing closed if the port cannot be bound (§A1.3).
func startHTTPSExact(h http.Handler, certPath, keyPath string, port int) (string, *http.Server, error) {
	if port <= 0 {
		return "", nil, fmt.Errorf("EmuSubstrateMismatch: exact TLS port must be positive (got %d)", port)
	}
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return "", nil, err
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("EmuSubstrateMismatch: failed binding fixed TLS port %s: %w", addr, err)
	}
	tlsLn := tls.NewListener(ln, &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	})
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(tlsLn) }()
	return fmt.Sprintf("https://127.0.0.1:%d", port), srv, nil
}

// startHTTPExact binds an exact loopback port, failing closed if the port cannot be bound (§A1.3).
func startHTTPExact(h http.Handler, port int) (string, *http.Server, error) {
	if port <= 0 {
		return "", nil, fmt.Errorf("EmuSubstrateMismatch: exact port must be positive (got %d)", port)
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, fmt.Errorf("EmuSubstrateMismatch: failed binding fixed port %s: %w", addr, err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return fmt.Sprintf("http://127.0.0.1:%d", port), srv, nil
}

// startHTTPDualBind binds 127.0.0.1:<port> AND (when nodeIP != "") <nodeIP>:<port> on the same port
// so loopback processes and in-cluster pods (via EndpointSlice) reach the same HTTP server (§A3.2).
func startHTTPDualBind(h http.Handler, preferred int, reserved map[int]bool, nodeIP string) (string, int, *http.Server, error) {
	if strings.TrimSpace(nodeIP) == "" {
		return startHTTPPreferred(h, preferred, reserved)
	}
	tryPort := preferred
	if tryPort > 0 && reserved[tryPort] {
		tryPort = 0
	}
	var lnLoop, lnNode net.Listener
	for attempt := 0; attempt < 32; attempt++ {
		cand := tryPort
		if cand <= 0 {
			var err error
			cand, err = allocFreePort()
			if err != nil {
				return "", 0, nil, err
			}
			if reserved[cand] {
				continue
			}
		}
		l1, err1 := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cand))
		if err1 != nil {
			if tryPort > 0 {
				tryPort = 0
				continue
			}
			continue
		}
		l2, err2 := net.Listen("tcp", fmt.Sprintf("%s:%d", nodeIP, cand))
		if err2 != nil {
			_ = l1.Close()
			if tryPort > 0 {
				tryPort = 0
				continue
			}
			continue
		}
		lnLoop = l1
		lnNode = l2
		preferred = cand
		break
	}
	if lnLoop == nil || lnNode == nil {
		return "", 0, nil, fmt.Errorf("failed dual-binding loopback + nodeIP (%s) HTTP server", nodeIP)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(lnLoop) }()
	go func() { _ = srv.Serve(lnNode) }()
	return fmt.Sprintf("http://127.0.0.1:%d", preferred), preferred, srv, nil
}

// connectK3sCluster loads the k3s kubeconfig, checks apiserver health, ensures Kamarkat CRDs and ephemeralJobs policy.
func connectK3sCluster(ctx context.Context, kubeconfigPath string, denyEphemeralJobs bool) (*rest.Config, error) {
	if strings.TrimSpace(kubeconfigPath) == "" {
		kubeconfigPath = DefaultK3sKubeconfigPath
	}
	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("EmuSubstrateMismatch: cannot load k3s kubeconfig %s: %w", kubeconfigPath, err)
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return nil, fmt.Errorf("EmuSubstrateMismatch: cannot build k3s clientset: %w", err)
	}
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		return nil, fmt.Errorf("EmuSubstrateMismatch: k3s kube-apiserver unreachable via %s: %w", kubeconfigPath, err)
	}
	for _, virtualNode := range []string{"kakt-emu-home", "kakt-emu-burst"} {
		_ = cs.CoreV1().Nodes().Delete(ctx, virtualNode, metav1.DeleteOptions{})
	}
	if err := ensureKamarkatCRDs(ctx, restCfg); err != nil {
		return nil, err
	}
	if denyEphemeralJobs {
		if err := ensureEphemeralJobsDeniedPolicy(ctx, cs); err != nil {
			return nil, err
		}
	}
	return restCfg, nil
}

func ensureKamarkatCRDs(ctx context.Context, restCfg *rest.Config) error {
	crds, err := buildCRDs()
	if err != nil {
		return err
	}
	extCS, err := apiextensionsclientset.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("creating apiextensions client for k3s: %w", err)
	}
	for _, crd := range crds {
		existing, getErr := extCS.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crd.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(getErr) {
			if _, cErr := extCS.ApiextensionsV1().CustomResourceDefinitions().Create(ctx, crd, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
				return fmt.Errorf("installing CRD %s on k3s: %w", crd.Name, cErr)
			}
		} else if getErr == nil {
			crdCopy := crd.DeepCopy()
			crdCopy.ResourceVersion = existing.ResourceVersion
			if _, uErr := extCS.ApiextensionsV1().CustomResourceDefinitions().Update(ctx, crdCopy, metav1.UpdateOptions{}); uErr != nil {
				return fmt.Errorf("updating CRD %s on k3s: %w", crd.Name, uErr)
			}
		} else {
			return getErr
		}
	}
	// Wait briefly until EphemeralJob/PreviewAccess CRDs report Established.
	deadline := time.Now().Add(30 * time.Second)
	for _, crd := range crds {
		for time.Now().Before(deadline) {
			cur, gErr := extCS.ApiextensionsV1().CustomResourceDefinitions().Get(ctx, crd.Name, metav1.GetOptions{})
			if gErr == nil {
				ready := false
				for _, cond := range cur.Status.Conditions {
					if cond.Type == apiextensionsv1.Established && cond.Status == apiextensionsv1.ConditionTrue {
						ready = true
						break
					}
				}
				if ready {
					break
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	return nil
}

func ensureEphemeralJobsDeniedPolicy(ctx context.Context, cs kubernetes.Interface) error {
	const (
		vapName  = "kamarkat-deny-ephemeraljobs"
		bindName = "kamarkat-deny-ephemeraljobs-binding"
	)
	fail := admissionv1.Fail
	vap := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: vapName},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Create},
						Rule: admissionv1.Rule{
							APIGroups:   []string{"compute.nutgraf.in"},
							APIVersions: []string{"v1alpha1"},
							Resources:   []string{"ephemeraljobs"},
						},
					},
				}},
			},
			Validations: []admissionv1.Validation{{
				Expression: "false",
				Message:    "EphemeralJobsNotDeclared: ephemeralJobs is false in kamarkat-emu.yaml",
			}},
		},
	}
	cur, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Get(ctx, vapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, cErr := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, vap, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return fmt.Errorf("creating ValidatingAdmissionPolicy %s: %w", vapName, cErr)
		}
	} else if err == nil {
		vapCopy := vap.DeepCopy()
		vapCopy.ResourceVersion = cur.ResourceVersion
		if _, uErr := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Update(ctx, vapCopy, metav1.UpdateOptions{}); uErr != nil {
			return fmt.Errorf("updating ValidatingAdmissionPolicy %s: %w", vapName, uErr)
		}
	} else {
		return fmt.Errorf("inspecting ValidatingAdmissionPolicy %s: %w", vapName, err)
	}

	vapb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: bindName},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        vapName,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	curB, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Get(ctx, bindName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if _, cErr := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, vapb, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return fmt.Errorf("creating ValidatingAdmissionPolicyBinding %s: %w", bindName, cErr)
		}
	} else if err == nil {
		bCopy := vapb.DeepCopy()
		bCopy.ResourceVersion = curB.ResourceVersion
		if _, uErr := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Update(ctx, bCopy, metav1.UpdateOptions{}); uErr != nil {
			return fmt.Errorf("updating ValidatingAdmissionPolicyBinding %s: %w", bindName, uErr)
		}
	} else {
		return fmt.Errorf("inspecting ValidatingAdmissionPolicyBinding %s: %w", bindName, err)
	}
	return nil
}

// publishClusterServiceEndpoint publishes a selectorless Service + EndpointSlice pointing at nodeIP:port (§A3.2).
func publishClusterServiceEndpoint(ctx context.Context, cs kubernetes.Interface, ns, name, nodeIP string, ports []corev1.ServicePort) error {
	if strings.TrimSpace(ns) == "" || strings.TrimSpace(name) == "" || strings.TrimSpace(nodeIP) == "" || len(ports) == 0 {
		return nil
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
			Labels:    map[string]string{"kakt.io/platform-endpoint": "true"},
		},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeClusterIP,
			Ports: ports,
		},
	}
	existing, err := cs.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		existing.Spec.Selector = nil
		existing.Spec.Ports = ports
		if _, uErr := cs.CoreV1().Services(ns).Update(ctx, existing, metav1.UpdateOptions{}); uErr != nil {
			return fmt.Errorf("updating selectorless Service %s/%s: %w", ns, name, uErr)
		}
	} else if apierrors.IsNotFound(err) {
		if _, cErr := cs.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{}); cErr != nil {
			return fmt.Errorf("creating selectorless Service %s/%s: %w", ns, name, cErr)
		}
	} else {
		return err
	}

	epPorts := make([]discoveryv1.EndpointPort, 0, len(ports))
	for _, p := range ports {
		proto := p.Protocol
		if proto == "" {
			proto = corev1.ProtocolTCP
		}
		targetPort := p.TargetPort.IntVal
		if targetPort <= 0 {
			targetPort = p.Port
		}
		pn := p.Name
		epPorts = append(epPorts, discoveryv1.EndpointPort{
			Name:     &pn,
			Port:     &targetPort,
			Protocol: &proto,
		})
	}
	ready := true
	esName := name + "-node"
	es := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Name:      esName,
			Namespace: ns,
			Labels: map[string]string{
				discoveryv1.LabelServiceName: name,
				discoveryv1.LabelManagedBy:   "kakt-emu.kamarkat.io",
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{{
			Addresses:  []string{nodeIP},
			Conditions: discoveryv1.EndpointConditions{Ready: &ready},
		}},
		Ports: epPorts,
	}
	curES, esErr := cs.DiscoveryV1().EndpointSlices(ns).Get(ctx, esName, metav1.GetOptions{})
	if esErr == nil {
		es.ResourceVersion = curES.ResourceVersion
		if _, uErr := cs.DiscoveryV1().EndpointSlices(ns).Update(ctx, es, metav1.UpdateOptions{}); uErr != nil {
			return fmt.Errorf("updating EndpointSlice %s/%s: %w", ns, esName, uErr)
		}
	} else if apierrors.IsNotFound(esErr) {
		if _, cErr := cs.DiscoveryV1().EndpointSlices(ns).Create(ctx, es, metav1.CreateOptions{}); cErr != nil {
			return fmt.Errorf("creating EndpointSlice %s/%s: %w", ns, esName, cErr)
		}
	} else {
		return esErr
	}
	return nil
}

func publishK3sPlatformServices(ctx context.Context, cs kubernetes.Interface, cfg Config, ep Endpoints, nodeIP string) error {
	if ns := strings.TrimSpace(cfg.PlatformNamespace); ns != "" {
		if _, gErr := cs.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); apierrors.IsNotFound(gErr) {
			if _, cErr := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
				return fmt.Errorf("creating platform namespace %s: %w", ns, cErr)
			}
		}
	}
	publishURL := func(ns, svcName, rawURL string, logicalPort int32) error {
		p := urlPort(rawURL)
		if p <= 0 {
			return nil
		}
		lp := logicalPort
		if lp <= 0 {
			lp = int32(p)
		}
		return publishClusterServiceEndpoint(ctx, cs, ns, svcName, nodeIP, []corev1.ServicePort{{
			Name:       "http",
			Port:       lp,
			TargetPort: intstr.FromInt(p),
			Protocol:   corev1.ProtocolTCP,
		}})
	}
	if err := publishURL(cfg.PlatformNamespace, "oidc", ep.OIDCIssuer, 80); err != nil {
		return err
	}
	if err := publishURL(cfg.PlatformNamespace, "agent-vault", ep.AgentVault, 80); err != nil {
		return err
	}
	if err := publishURL(cfg.PlatformNamespace, "s3", ep.S3, 9000); err != nil {
		return err
	}
	if ep.OCIRegistry != "" {
		if err := publishURL(cfg.PlatformNamespace, "oci-registry", "http://"+ep.OCIRegistry, 5000); err != nil {
			return err
		}
	}
	if err := publishURL(cfg.PlatformNamespace, "otlp", ep.OTLP, 4317); err != nil {
		return err
	}
	if err := publishURL(cfg.PlatformNamespace, "workspace-sync", ep.WorkspaceSync, 80); err != nil {
		return err
	}
	if ep.OpenFGA != "" {
		if err := publishURL(cfg.PlatformNamespace, "openfga", ep.OpenFGA, 8080); err != nil {
			return err
		}
	}
	if ep.GitHubAPI != "" {
		if err := publishURL(cfg.PlatformNamespace, "github-api", ep.GitHubAPI, 80); err != nil {
			return err
		}
	}
	if ep.GitHubWeb != "" {
		if err := publishURL(cfg.PlatformNamespace, "github-web", ep.GitHubWeb, 80); err != nil {
			return err
		}
	}
	return nil
}

// K3sKagentResult holds k3s-hosted kagent endpoints and caller credentials exposed to apps.
type K3sKagentResult struct {
	APIURL          string
	GatewayURL      string
	CallerTokenFile string
	ActorIssuer     string
	ActorJWKS       string
}

// reconcileK3sKagentSecretsAndHelm provisions kagent + Substrate Postgres roles/Secrets, S3 assets, CA ConfigMap,
// applies Substrate/kagent manifests, configures HelmChart values, NodePort access, and caller tokens (§A3.3).
func reconcileK3sKagentSecretsAndHelm(ctx context.Context, kubeconfigPath string, restCfg *rest.Config, cs kubernetes.Interface, cfg Config, pg *PostgresSupervisor, s3 *S3Supervisor, ociReg *OCIRegistry, pki *LocalPKI, _ Endpoints, nodeIP, stateDir string) (*K3sKagentResult, error) {
	if !cfg.Capabilities.Kagent || pg == nil || pg.AdminURL == "" {
		return nil, nil
	}
	if ociReg != nil {
		for _, tarPath := range []string{
			filepath.Join(GuestKamarkatPlatformDir, "images", "counter.tar"),
			"/opt/waypoint/images/agent-sdk-v2.tar",
		} {
			if st, err := os.Stat(tarPath); err == nil && !st.IsDir() {
				if iErr := ociReg.ImportDockerArchive(tarPath); iErr != nil {
					return nil, fmt.Errorf("importing OCI image %s: %w", tarPath, iErr)
				}
			}
		}
	}
	sizing, err := ComputeK3sWorkerSizing(cfg, PlatformBaselineBytes)
	if err != nil {
		return nil, err
	}
	secDir := filepath.Join(stateDir, "k3s-kagent-secrets")
	if err := os.MkdirAll(secDir, 0o700); err != nil {
		return nil, err
	}
	ownerURL, rwURL, ownerRole, rwRole, err := provisionKagentDatabase(ctx, pg.AdminURL, cfg, secDir)
	if err != nil {
		return nil, err
	}
	// Rewrite localhost PG host to nodeIP so in-cluster pods reach host PostgreSQL cleanly.
	if nodeIP != "" {
		ownerURL = strings.ReplaceAll(ownerURL, "127.0.0.1", nodeIP)
		rwURL = strings.ReplaceAll(rwURL, "127.0.0.1", nodeIP)
	}

	// Ensure namespaces (including ate.dev/api-access=true on tenant namespace).
	for _, ns := range []string{"ate-system", "podcertificate-controller-system"} {
		if _, gErr := cs.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{}); apierrors.IsNotFound(gErr) {
			if _, cErr := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
				return nil, fmt.Errorf("creating namespace %s: %w", ns, cErr)
			}
		}
	}
	desiredNSLabels := map[string]string{
		"ate.dev/api-access":                "true",
		"pod-security.kubernetes.io/enforce": "privileged",
		"pod-security.kubernetes.io/audit":   "privileged",
		"pod-security.kubernetes.io/warn":    "privileged",
	}
	tenantNS, nsErr := cs.CoreV1().Namespaces().Get(ctx, cfg.Namespace, metav1.GetOptions{})
	if apierrors.IsNotFound(nsErr) {
		if _, cErr := cs.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:   cfg.Namespace,
				Labels: desiredNSLabels,
			},
		}, metav1.CreateOptions{}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return nil, fmt.Errorf("creating tenant namespace %s: %w", cfg.Namespace, cErr)
		}
	} else if nsErr == nil {
		if tenantNS.Labels == nil {
			tenantNS.Labels = map[string]string{}
		}
		changed := false
		for k, v := range desiredNSLabels {
			if tenantNS.Labels[k] != v {
				tenantNS.Labels[k] = v
				changed = true
			}
		}
		if changed {
			if _, uErr := cs.CoreV1().Namespaces().Update(ctx, tenantNS, metav1.UpdateOptions{}); uErr != nil {
				return nil, fmt.Errorf("labeling namespace %s: %w", cfg.Namespace, uErr)
			}
		}
	} else {
		return nil, nsErr
	}

	if err := upsertK3sSecret(ctx, cs, cfg.Namespace, "kagent-pg-owner", map[string][]byte{"ownerConnectionString": []byte(ownerURL)}); err != nil {
		return nil, err
	}
	if err := upsertK3sSecret(ctx, cs, cfg.Namespace, "kagent-pg-rw", map[string][]byte{"readWriteConnectionString": []byte(rwURL)}); err != nil {
		return nil, err
	}
	if err := ensureKagentPushSigningSecret(ctx, cs, cfg.Namespace, "kagent-push-signing", filepath.Join(secDir, "push-ed25519.pem")); err != nil {
		return nil, err
	}

	if s3 != nil {
		if err := upsertK3sSecret(ctx, cs, "ate-system", "kamarkat-s3-creds", map[string][]byte{
			"AWS_ACCESS_KEY_ID":     []byte(s3.AccessKeyID),
			"AWS_SECRET_ACCESS_KEY": []byte(s3.SecretKey),
		}); err != nil {
			return nil, err
		}
		if err := ensureK3sS3Assets(ctx, s3, pki); err != nil {
			return nil, err
		}
	}
	if pki != nil && len(pki.CABundlePEM) > 0 {
		if err := upsertK3sConfigMap(ctx, cs, "ate-system", "kamarkat-ca-bundle", map[string]string{
			"ca-bundle.crt": string(pki.CABundlePEM),
		}); err != nil {
			return nil, err
		}
	}
	ateOwnerURL, ateRWURL, ateOwnerRole, ateRWRole, aErr := provisionSubstrateDatabase(ctx, pg.AdminURL, cfg, secDir)
	if aErr != nil {
		return nil, fmt.Errorf("provisioning substrate database: %w", aErr)
	}
	if nodeIP != "" {
		ateOwnerURL = strings.ReplaceAll(ateOwnerURL, "127.0.0.1", nodeIP)
		ateRWURL = strings.ReplaceAll(ateRWURL, "127.0.0.1", nodeIP)
	}
	if err := upsertK3sConfigMap(ctx, cs, "ate-system", "ate-api-server-envvars", map[string]string{
		"ATE_API_POSTGRES_READ_WRITE_ROLE":          ateRWRole,
		"ATE_API_POSTGRES_OWNER_ROLE":               ateOwnerRole,
		"ATE_API_POSTGRES_SCHEMA":                   "substrate",
		"ATE_API_ACTOR_JWT_ISSUER":                  "https://idp.ate-system.svc",
		"ATE_API_SNAPSHOT_LOCATION":                 "s3://ate-snapshots/actors/",
		"ATE_API_SNAPSHOT_TRANSFER_SERVICE_ACCOUNT": "",
	}); err != nil {
		return nil, err
	}
	if err := upsertK3sSecret(ctx, cs, "ate-system", "ate-api-server-secret-envvars", map[string][]byte{
		"ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING": []byte(ateRWURL),
		"ATE_API_POSTGRES_OWNER_CONNECTION_STRING":      []byte(ateOwnerURL),
	}); err != nil {
		return nil, err
	}

	// Ensure Substrate crypto pools/configs via ate-setup + derive public JWKS key for snapshot exchange.
	if err := ensureK3sSubstrateCryptoAndManifests(ctx, cs, kubeconfigPath); err != nil {
		return nil, err
	}

	// Render kagent HelmChart values.
	const controllerNodePort int32 = 30083
	controllerURL := fmt.Sprintf("http://127.0.0.1:%d", controllerNodePort)
	dyn, dErr := dynamic.NewForConfig(restCfg)
	if dErr != nil {
		return nil, dErr
	}
	helmChartGVR := schema.GroupVersionResource{Group: "helm.cattle.io", Version: "v1", Resource: "helmcharts"}
	hc, gErr := dyn.Resource(helmChartGVR).Namespace("kube-system").Get(ctx, "kagent", metav1.GetOptions{})
	if gErr == nil {
		valsYAML := fmt.Sprintf(`database:
  postgres:
    ownerConnectionStringSecretRef:
      name: kagent-pg-owner
      key: ownerConnectionString
    readWriteConnectionStringSecretRef:
      name: kagent-pg-rw
      key: readWriteConnectionString
config:
  database:
    owner:
      role: %q
    readWrite:
      role: %q
  gateway:
    publicUrl: %q
  sessions:
    automaticRecovery: true
    idleTtl: 604800s
  runtimeDefaults:
    cpu: %q
    memory: %q
  substrate:
    apiEndpoint: dns:///api.ate-system.svc:443
    routerUrl: https://atenet-router.ate-system.svc:443
    actorJwtIssuer: https://idp.ate-system.svc
substrateWorkerPool:
  create: true
  name: %q
  sandboxClass: gvisor
  workerImage: localhost:5000/substrate/ateworker-gvisor:v1
  replicas: %d
  template:
    resources:
      requests:
        memory: %q
        cpu: %q
      limits:
        memory: %q
        cpu: %q
controller:
  substrateClientCertificate:
    enabled: true
  push:
    signing:
      secretName: kagent-push-signing
  image:
    registry: localhost:5000
    repository: kagent/controller
    tag: v1
ui:
  replicas: 0
harnesses:
  enabled: false
kagent-tools:
  enabled: false
oauth2-proxy:
  enabled: false
`, ownerRole, rwRole, controllerURL, cfg.Kagent.WorkerCPULimit, sizing.SessionCeiling, cfg.Kagent.WorkerPoolName, sizing.WorkerReplicas,
			cfg.Kagent.WorkerMemoryRequest, cfg.Kagent.WorkerCPURequest, cfg.Kagent.WorkerMemoryLimit, cfg.Kagent.WorkerCPULimit)
		_ = unstructured.SetNestedField(hc.Object, valsYAML, "spec", "valuesContent")
		_ = unstructured.SetNestedField(hc.Object, cfg.Namespace, "spec", "targetNamespace")
		if _, uErr := dyn.Resource(helmChartGVR).Namespace("kube-system").Update(ctx, hc, metav1.UpdateOptions{}); uErr != nil {
			return nil, fmt.Errorf("updating kagent HelmChart: %w", uErr)
		}
	}

	if err := ensureK3sControllerNodePort(ctx, cs, cfg.Namespace, controllerNodePort); err != nil {
		return nil, err
	}
	callerTokenFile, err := ensureK3sCallerServiceAccountToken(ctx, cs, cfg.Namespace, secDir)
	if err != nil {
		return nil, err
	}

	return &K3sKagentResult{
		APIURL:          controllerURL,
		GatewayURL:      controllerURL,
		CallerTokenFile: callerTokenFile,
		ActorIssuer:     "https://idp.ate-system.svc",
		ActorJWKS:       "https://idp.ate-system.svc/.well-known/jwks.json",
	}, nil
}

func ensureKagentPushSigningSecret(ctx context.Context, cs kubernetes.Interface, ns, name, keyPath string) error {
	pemBytes, err := os.ReadFile(keyPath)
	if err != nil {
		_, priv, gErr := ed25519.GenerateKey(rand.Reader)
		if gErr != nil {
			return fmt.Errorf("generating ed25519 push key: %w", gErr)
		}
		der, mErr := x509.MarshalPKCS8PrivateKey(priv)
		if mErr != nil {
			return fmt.Errorf("marshaling push key: %w", mErr)
		}
		pemBytes = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
		if wErr := os.WriteFile(keyPath, pemBytes, 0o600); wErr != nil {
			return wErr
		}
	}
	return upsertK3sSecret(ctx, cs, ns, name, map[string][]byte{"private-key.pem": pemBytes})
}

func ensureK3sS3Assets(ctx context.Context, s3 *S3Supervisor, pki *LocalPKI) error {
	if s3 == nil || strings.TrimSpace(s3.URL) == "" {
		return nil
	}
	endpoint := strings.TrimPrefix(strings.TrimPrefix(s3.URL, "https://"), "http://")
	secure := strings.HasPrefix(s3.URL, "https://")
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if pki != nil && len(pki.CACertPEM) > 0 {
		pool := x509.NewCertPool()
		if pool.AppendCertsFromPEM(pki.CACertPEM) {
			tr.TLSClientConfig = &tls.Config{RootCAs: pool}
		}
	}
	mc, err := minio.New(endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(s3.AccessKeyID, s3.SecretKey, ""),
		Secure:       secure,
		Region:       s3.Region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    tr,
	})
	if err != nil {
		return fmt.Errorf("creating S3 client for %s: %w", s3.URL, err)
	}
	for _, b := range []string{"kakt-assets", "ate-snapshots"} {
		exists, bErr := mc.BucketExists(ctx, b)
		if bErr != nil {
			return fmt.Errorf("checking S3 bucket %s: %w", b, bErr)
		}
		if !exists {
			if mErr := mc.MakeBucket(ctx, b, minio.MakeBucketOptions{Region: s3.Region}); mErr != nil {
				return fmt.Errorf("creating S3 bucket %s: %w", b, mErr)
			}
		}
	}
	localAsset := filepath.Join(GuestKamarkatPlatformDir, "assets", "gvisor", "2026-12-02-aarch64-gvisor.tar.zstd")
	if st, statErr := os.Stat(localAsset); statErr == nil && !st.IsDir() {
		const objKey = "gvisor/2026-12-02-aarch64-gvisor.tar.zstd"
		if _, objErr := mc.StatObject(ctx, "kakt-assets", objKey, minio.StatObjectOptions{}); objErr != nil {
			if _, pErr := mc.FPutObject(ctx, "kakt-assets", objKey, localAsset, minio.PutObjectOptions{ContentType: "application/zstd"}); pErr != nil {
				return fmt.Errorf("uploading %s to s3://kakt-assets/%s: %w", localAsset, objKey, pErr)
			}
		}
	}
	return nil
}

func ensureK3sSubstrateCryptoAndManifests(ctx context.Context, cs kubernetes.Interface, kubeconfigPath string) error {
	ateSetup := filepath.Join(GuestKamarkatPlatformDir, "bin", "ate-setup")
	if _, err := os.Stat(ateSetup); err == nil {
		for _, sub := range []string{
			"jwt-authority-pool",
			"actor-id-ca-pool",
			"actor-id-ca-certs",
			"egress-mitm-ca-pool",
			"podcertificate-controller-cas",
			"api-authentication-config",
			"api-config",
		} {
			cmd := exec.CommandContext(ctx, ateSetup, "--kubeconfig", kubeconfigPath, "--no-dev-env", "create", sub)
			cmd.Dir = filepath.Join(GuestKamarkatPlatformDir, "substrate")
			if out, rErr := cmd.CombinedOutput(); rErr != nil {
				return fmt.Errorf("ate-setup create %s: %w (%s)", sub, rErr, strings.TrimSpace(string(out)))
			}
		}
	}
	if err := ensureJWTPoolPublicJWKS(ctx, cs, "ate-system", "actor-id-jwt-pool"); err != nil {
		return err
	}
	k3sBin := "k3s"
	for _, mf := range []string{
		filepath.Join(GuestKamarkatPlatformDir, "manifests", "substrate-k3s.yaml"),
		filepath.Join(GuestKamarkatPlatformDir, "manifests", "kagent-helmcharts.yaml"),
	} {
		if _, err := os.Stat(mf); err == nil {
			cmd := exec.CommandContext(ctx, k3sBin, "kubectl", "--kubeconfig", kubeconfigPath, "apply", "-f", mf)
			if out, aErr := cmd.CombinedOutput(); aErr != nil {
				return fmt.Errorf("applying %s: %w (%s)", mf, aErr, strings.TrimSpace(string(out)))
			}
		}
	}
	return nil
}

func ensureJWTPoolPublicJWKS(ctx context.Context, cs kubernetes.Interface, ns, name string) error {
	sec, err := cs.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(sec.Data["pool"]) == 0 || len(sec.Data["jwks"]) > 0 {
		return nil
	}
	var pool struct {
		Authorities []struct {
			ID              string `json:"ID"`
			Algorithm       string `json:"Algorithm"`
			SigningKeyPKCS8 []byte `json:"SigningKeyPKCS8"`
		} `json:"Authorities"`
	}
	if err := json.Unmarshal(sec.Data["pool"], &pool); err != nil {
		return fmt.Errorf("decoding %s/%s pool: %w", ns, name, err)
	}
	var keys []map[string]any
	for _, auth := range pool.Authorities {
		parsed, pErr := x509.ParsePKCS8PrivateKey(auth.SigningKeyPKCS8)
		if pErr != nil {
			return fmt.Errorf("parsing key %s in %s/%s: %w", auth.ID, ns, name, pErr)
		}
		switch k := parsed.(type) {
		case *ecdsa.PrivateKey:
			byteLen := (k.Curve.Params().BitSize + 7) / 8
			xb := k.PublicKey.X.FillBytes(make([]byte, byteLen))
			yb := k.PublicKey.Y.FillBytes(make([]byte, byteLen))
			keys = append(keys, map[string]any{
				"kty": "EC",
				"crv": "P-256",
				"alg": auth.Algorithm,
				"use": "sig",
				"kid": auth.ID,
				"x":   base64.RawURLEncoding.EncodeToString(xb),
				"y":   base64.RawURLEncoding.EncodeToString(yb),
			})
		case ed25519.PrivateKey:
			pub := k.Public().(ed25519.PublicKey)
			keys = append(keys, map[string]any{
				"kty": "OKP",
				"crv": "Ed25519",
				"alg": auth.Algorithm,
				"use": "sig",
				"kid": auth.ID,
				"x":   base64.RawURLEncoding.EncodeToString(pub),
			})
		}
	}
	jwksBytes, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		return err
	}
	sec.Data["jwks"] = jwksBytes
	_, uErr := cs.CoreV1().Secrets(ns).Update(ctx, sec, metav1.UpdateOptions{})
	return uErr
}

func ensureK3sControllerNodePort(ctx context.Context, cs kubernetes.Interface, ns string, nodePort int32) error {
	const name = "kagent-controller-nodeport"
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: corev1.ServiceSpec{
			Type: corev1.ServiceTypeNodePort,
			Selector: map[string]string{
				"app.kubernetes.io/component": "controller",
				"app.kubernetes.io/name":      "kagent",
			},
			Ports: []corev1.ServicePort{{
				Name:       "controller",
				Port:       8083,
				TargetPort: intstr.FromInt(8083),
				NodePort:   nodePort,
				Protocol:   corev1.ProtocolTCP,
			}},
		},
	}
	cur, err := cs.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, cErr := cs.CoreV1().Services(ns).Create(ctx, svc, metav1.CreateOptions{})
		return cErr
	}
	if err != nil {
		return err
	}
	cur.Spec.Selector = svc.Spec.Selector
	cur.Spec.Ports = svc.Spec.Ports
	_, uErr := cs.CoreV1().Services(ns).Update(ctx, cur, metav1.UpdateOptions{})
	return uErr
}

func ensureK3sCallerServiceAccountToken(ctx context.Context, cs kubernetes.Interface, ns, secDir string) (string, error) {
	const saName = "kagent-caller"
	if _, err := cs.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: ns},
	}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return "", err
	}
	tokenPath := filepath.Join(secDir, "caller-token")
	mint := func() (time.Time, error) {
		expSec := int64(3600 * 24)
		tr, err := cs.CoreV1().ServiceAccounts(ns).CreateToken(ctx, saName, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				Audiences:         []string{"kagent-invocation"},
				ExpirationSeconds: &expSec,
			},
		}, metav1.CreateOptions{})
		if err != nil {
			return time.Time{}, err
		}
		tmp := tokenPath + ".tmp"
		if err := os.WriteFile(tmp, []byte(tr.Status.Token), 0o600); err != nil {
			return time.Time{}, err
		}
		if err := os.Rename(tmp, tokenPath); err != nil {
			return time.Time{}, err
		}
		return tr.Status.ExpirationTimestamp.Time, nil
	}
	exp, err := mint()
	if err != nil {
		return "", err
	}
	go func() {
		for {
			wait := time.Until(exp.Add(-12 * time.Hour))
			if wait < time.Minute {
				wait = 30 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			if next, mErr := mint(); mErr == nil {
				exp = next
			} else {
				exp = time.Now().Add(time.Minute)
			}
		}
	}()
	return tokenPath, nil
}

func upsertK3sConfigMap(ctx context.Context, cs kubernetes.Interface, ns, name string, data map[string]string) error {
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Data:       data,
	}
	cur, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		cur.Data = data
		_, uErr := cs.CoreV1().ConfigMaps(ns).Update(ctx, cur, metav1.UpdateOptions{})
		return uErr
	}
	if apierrors.IsNotFound(err) {
		_, cErr := cs.CoreV1().ConfigMaps(ns).Create(ctx, cm, metav1.CreateOptions{})
		return cErr
	}
	return err
}

func provisionSubstrateDatabase(ctx context.Context, adminURL string, cfg Config, secDir string) (ownerURL, rwURL, ownerRole, rwRole string, err error) {
	subCfg := cfg
	subCfg.AppID = cfg.AppID + "-ate"
	subSecDir := filepath.Join(secDir, "substrate-db")
	if mkErr := os.MkdirAll(subSecDir, 0o700); mkErr != nil {
		return "", "", "", "", mkErr
	}
	ownerURL, rwURL, ownerRole, rwRole, err = provisionKagentDatabase(ctx, adminURL, subCfg, subSecDir)
	if err != nil {
		return "", "", "", "", err
	}
	dbName := emuDatabaseName(subCfg.TenantID, subCfg.AppID, "kagent")
	dbAdminURL, uErr := replaceURLDatabase(adminURL, dbName)
	if uErr != nil {
		return "", "", "", "", uErr
	}
	for _, stmt := range []string{
		fmt.Sprintf(`CREATE SCHEMA IF NOT EXISTS substrate AUTHORIZATION %s`, quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT ALL ON SCHEMA substrate TO %s`, quotePGIdent(ownerRole)),
		fmt.Sprintf(`GRANT USAGE ON SCHEMA substrate TO %s`, quotePGIdent(rwRole)),
		fmt.Sprintf(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA substrate TO %s`, quotePGIdent(rwRole)),
		fmt.Sprintf(`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA substrate TO %s`, quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA substrate GRANT SELECT, INSERT, UPDATE, DELETE ON TABLES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
		fmt.Sprintf(`ALTER DEFAULT PRIVILEGES FOR ROLE %s IN SCHEMA substrate GRANT USAGE, SELECT ON SEQUENCES TO %s`, quotePGIdent(ownerRole), quotePGIdent(rwRole)),
	} {
		if sErr := execPostgresSQL(ctx, dbAdminURL, stmt); sErr != nil {
			return "", "", "", "", sErr
		}
	}
	return ownerURL, rwURL, ownerRole, rwRole, nil
}

func upsertK3sSecret(ctx context.Context, cs kubernetes.Interface, ns, name string, data map[string][]byte) error {
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Type:       corev1.SecretTypeOpaque,
		Data:       data,
	}
	cur, err := cs.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
	if err == nil {
		cur.Data = data
		_, uErr := cs.CoreV1().Secrets(ns).Update(ctx, cur, metav1.UpdateOptions{})
		return uErr
	}
	if apierrors.IsNotFound(err) {
		_, cErr := cs.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{})
		return cErr
	}
	return err
}

func writeGuestInstanceDescriptor(stateDir, id, name string) error {
	path := filepath.Join(stateDir, "instance.json")
	b, err := json.MarshalIndent(map[string]string{
		"id":   id,
		"name": name,
	}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

var _ = authenticationv1.TokenRequest{}
var _ = time.Second
