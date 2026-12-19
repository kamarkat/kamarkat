package emulator

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/kamarkat/kamarkat/internal/platform/environment"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// SubstrateProvider abstracts the environment-specific differences between
// host-process envtest (`envtest`) and Linux VM / cluster (`k3s`).
type SubstrateProvider interface {
	Target() environment.Target
	IsK3s() bool
	BindHost(nodeIP string) string
	StartControlPlane(ctx context.Context, cfg Config, stateDir, assetsDir string, extraCRDs []*apiextensionsv1.CustomResourceDefinition) (kubeconfigPath string, testEnv *envtest.Environment, restCfg *rest.Config, err error)
	SeedVirtualNodes() bool
	S3ListenAddr(port int) string
	PostgresListenHost() string
	PostgresBounded() bool
}

// NewSubstrateProvider returns the SubstrateProvider for cfg.EffectiveSubstrate().
func NewSubstrateProvider(cfg Config) (SubstrateProvider, error) {
	switch cfg.EffectiveSubstrate() {
	case SubstrateEnvtest:
		return envtestProvider{}, nil
	case SubstrateK3s:
		return k3sProvider{}, nil
	default:
		return nil, fmt.Errorf("EmuSubstrateMismatch: unsupported substrate %q", cfg.Substrate)
	}
}

type envtestProvider struct{}

func (envtestProvider) Target() environment.Target     { return environment.TargetEnvtest }
func (envtestProvider) IsK3s() bool                    { return false }
func (envtestProvider) BindHost(_ string) string       { return "" }
func (envtestProvider) SeedVirtualNodes() bool         { return true }
func (envtestProvider) S3ListenAddr(port int) string   { return fmt.Sprintf("127.0.0.1:%d", port) }
func (envtestProvider) PostgresListenHost() string     { return "127.0.0.1" }
func (envtestProvider) PostgresBounded() bool          { return false }
func (envtestProvider) StartControlPlane(_ context.Context, _ Config, stateDir, assetsDir string, extraCRDs []*apiextensionsv1.CustomResourceDefinition) (string, *envtest.Environment, *rest.Config, error) {
	kc := filepath.Join(stateDir, "kubeconfig")
	etcdDir := filepath.Join(stateDir, "etcd")
	te, rc, err := StartEnvtestWithExtraCRDs(assetsDir, kc, etcdDir, extraCRDs)
	return kc, te, rc, err
}

type k3sProvider struct{}

func (k3sProvider) Target() environment.Target     { return environment.TargetK3s }
func (k3sProvider) IsK3s() bool                    { return true }
func (k3sProvider) BindHost(nodeIP string) string  { return nodeIP }
func (k3sProvider) SeedVirtualNodes() bool         { return false }
func (k3sProvider) S3ListenAddr(port int) string   { return fmt.Sprintf(":%d", port) }
func (k3sProvider) PostgresListenHost() string     { return "*" }
func (k3sProvider) PostgresBounded() bool          { return true }
func (k3sProvider) StartControlPlane(ctx context.Context, cfg Config, _ string, _ string, _ []*apiextensionsv1.CustomResourceDefinition) (string, *envtest.Environment, *rest.Config, error) {
	kc := strings.TrimSpace(cfg.Kubeconfig)
	if kc == "" {
		kc = DefaultK3sKubeconfigPath
	}
	denyEJ := cfg.EphemeralJobs != nil && !*cfg.EphemeralJobs
	rc, err := connectK3sCluster(ctx, kc, denyEJ)
	return kc, nil, rc, err
}

// --- environment.Environment implementation on *Emulator ---

func (e *Emulator) Name() string {
	return e.Config.Name
}

func (e *Emulator) Target() environment.Target {
	if e.Config.EffectiveSubstrate() == SubstrateK3s {
		return environment.TargetK3s
	}
	return environment.TargetEnvtest
}

func (e *Emulator) Ready(_ context.Context) error {
	if e.Clientset == nil {
		return fmt.Errorf("emulator clientset not initialized")
	}
	_, err := e.Clientset.Discovery().ServerVersion()
	return err
}

func (e *Emulator) KubeClient() (client.Client, error) {
	if e.Client == nil {
		return nil, fmt.Errorf("emulator client not initialized")
	}
	return e.Client, nil
}

func (e *Emulator) KubeClientset() (kubernetes.Interface, error) {
	if e.Clientset == nil {
		return nil, fmt.Errorf("emulator clientset not initialized")
	}
	return e.Clientset, nil
}

func (e *Emulator) KubeRESTConfig() *rest.Config {
	return e.RESTConfig
}

func (e *Emulator) Endpoints() environment.Endpoints {
	ep := e.Descriptor.Endpoints
	return environment.Endpoints{
		K8sAPI:          ep.K8sAPI,
		Gateway:         ep.Gateway,
		OIDCIssuer:      ep.OIDCIssuer,
		JWKS:            ep.JWKS,
		S3:              ep.S3,
		S3Region:        ep.S3Region,
		GitHubProxy:     ep.GitHubProxy,
		OCIRegistry:     ep.OCIRegistry,
		KagentAPI:       ep.KagentAPI,
		KagentGateway:   ep.KagentGateway,
		KagentNamespace: ep.KagentNamespace,
	}
}

func (e *Emulator) Close() error {
	return e.Stop()
}

var _ environment.Environment = (*Emulator)(nil)
