package environment

import (
	"context"
	"fmt"
	"os"
	"strings"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CloudConfig configures a CloudEnvironment backed by a live Kubernetes cluster.
type CloudConfig struct {
	Name       string
	Namespace  string
	Kubeconfig string
	RESTConfig *rest.Config
	Endpoints  Endpoints
}

// CloudEnvironment implements Environment against a live Kubernetes cluster
// (hub or spoke), discovering published endpoints from cluster ConfigMaps
// and validating required platform CRDs.
type CloudEnvironment struct {
	name       string
	namespace  string
	restCfg    *rest.Config
	k8sClient  client.Client
	clientset  kubernetes.Interface
	endpoints  Endpoints
}

// ConnectCloud builds a CloudEnvironment from RESTConfig, Kubeconfig, or the
// standard Kubernetes client config chain.
func ConnectCloud(ctx context.Context, cfg CloudConfig) (*CloudEnvironment, error) {
	rc := cfg.RESTConfig
	if rc == nil {
		var err error
		if strings.TrimSpace(cfg.Kubeconfig) != "" {
			rc, err = clientcmd.BuildConfigFromFlags("", cfg.Kubeconfig)
		} else if kcEnv := strings.TrimSpace(os.Getenv("KUBECONFIG")); kcEnv != "" {
			rc, err = clientcmd.BuildConfigFromFlags("", kcEnv)
		} else {
			rc, err = rest.InClusterConfig()
		}
		if err != nil {
			return nil, fmt.Errorf("loading cloud kubeconfig: %w", err)
		}
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = computev1alpha1.AddToScheme(scheme)

	k8sClient, err := client.New(rc, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("creating cloud controller-runtime client: %w", err)
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("creating cloud clientset: %w", err)
	}

	ns := strings.TrimSpace(cfg.Namespace)
	if ns == "" {
		ns = "default"
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "cloud"
	}
	ep := cfg.Endpoints
	if ep.K8sAPI == "" {
		ep.K8sAPI = rc.Host
	}
	if ep.KagentNamespace == "" {
		ep.KagentNamespace = ns
	}
	if cm, err := cs.CoreV1().ConfigMaps(ns).Get(ctx, "tenant-public-endpoint", metav1.GetOptions{}); err == nil && cm != nil {
		if ep.Gateway == "" {
			ep.Gateway = cm.Data["PUBLIC_BASE_URL"]
		}
		if ep.OIDCIssuer == "" {
			ep.OIDCIssuer = cm.Data["OIDC_ISSUER_URL"]
		}
		if ep.JWKS == "" {
			ep.JWKS = cm.Data["OIDC_JWKS_URL"]
		}
	}

	return &CloudEnvironment{
		name:      name,
		namespace: ns,
		restCfg:   rc,
		k8sClient: k8sClient,
		clientset: cs,
		endpoints: ep,
	}, nil
}

func (c *CloudEnvironment) Name() string                         { return c.name }
func (c *CloudEnvironment) Target() Target                       { return TargetCloud }
func (c *CloudEnvironment) KubeClient() (client.Client, error)      { return c.k8sClient, nil }
func (c *CloudEnvironment) KubeClientset() (kubernetes.Interface, error) { return c.clientset, nil }
func (c *CloudEnvironment) KubeRESTConfig() *rest.Config              { return c.restCfg }
func (c *CloudEnvironment) Endpoints() Endpoints                 { return c.endpoints }
func (c *CloudEnvironment) Backup() BackupProvider               { return UnsupportedBackupProvider{Target: TargetCloud} }
func (c *CloudEnvironment) Close() error                         { return nil }

// Ready checks Kubernetes API reachability and verifies the namespace exists.
func (c *CloudEnvironment) Ready(ctx context.Context) error {
	if c.clientset == nil {
		return fmt.Errorf("cloud clientset not initialized")
	}
	if _, err := c.clientset.Discovery().ServerVersion(); err != nil {
		return fmt.Errorf("apiserver unreachable: %w", err)
	}
	if _, err := c.clientset.CoreV1().Namespaces().Get(ctx, c.namespace, metav1.GetOptions{}); err != nil && !apierrors.IsForbidden(err) {
		return fmt.Errorf("namespace %q check failed: %w", c.namespace, err)
	}
	return nil
}

var _ Environment = (*CloudEnvironment)(nil)
