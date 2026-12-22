package environment

import (
	"context"
	"fmt"

	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Target identifies the runtime environment implementation.
type Target string

const (
	TargetEnvtest Target = "envtest"
	TargetK3s     Target = "k3s"
	TargetCloud   Target = "cloud"
)

// Endpoints holds the resolved platform endpoints exposed by an Environment.
type Endpoints struct {
	K8sAPI          string `json:"k8sApi,omitempty"`
	Gateway         string `json:"gatewayUrl,omitempty"`
	OIDCIssuer      string `json:"oidcIssuer,omitempty"`
	JWKS            string `json:"jwksUrl,omitempty"`
	S3              string `json:"s3Url,omitempty"`
	S3Region        string `json:"s3Region,omitempty"`
	GitHubProxy     string `json:"githubProxyUrl,omitempty"`
	OCIRegistry     string `json:"ociRegistry,omitempty"`
	KagentAPI       string `json:"kagentApiUrl,omitempty"`
	KagentGateway   string `json:"kagentGatewayUrl,omitempty"`
	KagentNamespace string `json:"kagentNamespace,omitempty"`
}

// Environment is the shared contract implemented by every Kamarkat target
// (local envtest emulator, local/VM k3s, and live cloud clusters).
type Environment interface {
	Name() string
	Target() Target
	Ready(ctx context.Context) error
	KubeClient() (client.Client, error)
	KubeClientset() (kubernetes.Interface, error)
	KubeRESTConfig() *rest.Config
	Endpoints() Endpoints
	Backup() BackupProvider
	Close() error
}

// VerifyContract checks that any Environment implementation satisfies the baseline
// Kubernetes and endpoint contract.
func VerifyContract(ctx context.Context, env Environment) error {
	if env == nil {
		return fmt.Errorf("environment is nil")
	}
	if env.Target() == "" {
		return fmt.Errorf("environment %q has empty target", env.Name())
	}
	if err := env.Ready(ctx); err != nil {
		return fmt.Errorf("environment %q (%s) not ready: %w", env.Name(), env.Target(), err)
	}
	kc, err := env.KubeClient()
	if err != nil || kc == nil {
		return fmt.Errorf("environment %q KubeClient unavailable: %v", env.Name(), err)
	}
	cs, err := env.KubeClientset()
	if err != nil || cs == nil {
		return fmt.Errorf("environment %q KubeClientset unavailable: %v", env.Name(), err)
	}
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		return fmt.Errorf("environment %q apiserver discovery failed: %w", env.Name(), err)
	}
	ep := env.Endpoints()
	if ep.K8sAPI == "" {
		return fmt.Errorf("environment %q missing K8sAPI endpoint", env.Name())
	}
	if env.Backup() == nil {
		return fmt.Errorf("environment %q Backup() provider is nil", env.Name())
	}
	return nil
}
