package emulator

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/analytics"
	"os"
	"path/filepath"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	platformv1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	ejoembedded "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/pkg/embedded"
)

const ciliumNetworkPolicyCRDYAML = `apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: ciliumnetworkpolicies.cilium.io
spec:
  group: cilium.io
  names:
    kind: CiliumNetworkPolicy
    listKind: CiliumNetworkPolicyList
    plural: ciliumnetworkpolicies
    shortNames: ["cnp"]
    singular: ciliumnetworkpolicy
  scope: Namespaced
  versions:
    - name: v2
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
          x-kubernetes-preserve-unknown-fields: true
`

// NewScheme returns a runtime.Scheme registered with core K8s and Kamarkat CRDs.
func NewScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(s))
	utilruntime.Must(apiextensionsv1.AddToScheme(s))
	utilruntime.Must(ejoembedded.AddToScheme(s))
	utilruntime.Must(platformv1alpha1.AddToScheme(s))
	return s
}

func buildCRDs() ([]*apiextensionsv1.CustomResourceDefinition, error) {
	rawMap, err := ejoembedded.CRDManifests()
	if err != nil {
		return nil, fmt.Errorf("loading embedded CRDs: %w", err)
	}
	var out []*apiextensionsv1.CustomResourceDefinition
	for name, data := range rawMap {
		var c apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("parsing CRD %s: %w", name, err)
		}
		out = append(out, &c)
	}
	platformMap, err := platformv1alpha1.CRDManifests()
	if err != nil {
		return nil, fmt.Errorf("loading platform CRDs: %w", err)
	}
	for name, data := range platformMap {
		var c apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("parsing platform CRD %s: %w", name, err)
		}
		out = append(out, &c)
	}
	var cnp apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal([]byte(ciliumNetworkPolicyCRDYAML), &cnp); err != nil {
		return nil, fmt.Errorf("parsing CiliumNetworkPolicy CRD: %w", err)
	}
	out = append(out, &cnp)
	cnpgCRDs, err := LoadCNPGReplicationCRDs()
	if err != nil {
		return nil, fmt.Errorf("loading CNPG replication CRDs: %w", err)
	}
	out = append(out, cnpgCRDs...)
	var ams apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(analytics.ModelSetCRD, &ams); err != nil {
		return nil, fmt.Errorf("parsing AnalyticsModelSet CRD: %w", err)
	}
	out = append(out, &ams)
	return out, nil
}

func previewValidatingWebhook() *admissionv1.ValidatingWebhookConfiguration {
	fail := admissionv1.Fail
	sideNone := admissionv1.SideEffectClassNone
	path := ejoembedded.PreviewValidatePath()
	return &admissionv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: "preview-access-validating"},
		Webhooks: []admissionv1.ValidatingWebhook{{
			Name:                    "validate-previewaccess.compute.nutgraf.in",
			AdmissionReviewVersions: []string{"v1"},
			SideEffects:             &sideNone,
			FailurePolicy:           &fail,
			ClientConfig: admissionv1.WebhookClientConfig{
				Service: &admissionv1.ServiceReference{
					Path: &path,
				},
			},
			Rules: []admissionv1.RuleWithOperations{{
				Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
				Rule: admissionv1.Rule{
					APIGroups:   []string{"compute.nutgraf.in"},
					APIVersions: []string{"v1alpha1"},
					Resources:   []string{"previewaccesses"},
				},
			}},
		}},
	}
}

// StartEnvtest boots an isolated kube-apiserver + etcd instance on 127.0.0.1:0,
// installs Kamarkat CRDs and PreviewAccess validating webhook, and writes a kubeconfig.
func StartEnvtest(assetsDir, kubeconfigPath string) (*envtest.Environment, *rest.Config, error) {
	return StartEnvtestWithExtraCRDs(assetsDir, kubeconfigPath, "", nil)
}

// StartEnvtestWithExtraCRDs behaves like StartEnvtest while also registering additional
// verified upstream CRDs (such as kagent + substrate CRDs when capabilities.kagent is enabled).
// When etcdDataDir is non-empty, etcd stores its state there so Kubernetes resources survive restarts.
func StartEnvtestWithExtraCRDs(assetsDir, kubeconfigPath, etcdDataDir string, extraCRDs []*apiextensionsv1.CustomResourceDefinition) (*envtest.Environment, *rest.Config, error) {
	crds, err := buildCRDs()
	if err != nil {
		return nil, nil, err
	}
	crds = append(crds, extraCRDs...)
	env := &envtest.Environment{
		BinaryAssetsDirectory:    assetsDir,
		CRDs:                     crds,
		ControlPlaneStartTimeout: 60 * time.Second,
		ControlPlaneStopTimeout:  30 * time.Second,
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			ValidatingWebhooks: []*admissionv1.ValidatingWebhookConfiguration{previewValidatingWebhook()},
		},
	}
	if etcdDataDir != "" {
		if err := os.MkdirAll(etcdDataDir, 0o700); err != nil {
			return nil, nil, fmt.Errorf("creating etcd data dir: %w", err)
		}
		if env.ControlPlane.Etcd == nil {
			env.ControlPlane.Etcd = &envtest.Etcd{}
		}
		env.ControlPlane.Etcd.DataDir = etcdDataDir
	}
	encConfig, encNew, err := secretEncryptionConfig(etcdDataDir)
	if err != nil {
		return nil, nil, err
	}
	// Secrets are encrypted at rest with the instance's key (ADR-119 amendment 2026-12-25 §3a).
	env.ControlPlane.GetAPIServer().Configure().Set("encryption-provider-config", encConfig)
	env.ControlPlane.GetAPIServer().Configure().Set("service-node-port-range", "31000-32767")
	env.ControlPlane.GetAPIServer().Configure().Disable("disable-admission-plugins")
	cfg, err := env.Start()
	if err != nil {
		return nil, nil, fmt.Errorf("starting envtest (kube-apiserver + etcd): %w", err)
	}
	if err := writeKubeconfig(cfg, kubeconfigPath); err != nil {
		_ = env.Stop()
		return nil, nil, fmt.Errorf("writing kubeconfig: %w", err)
	}
	if encNew {
		if err := rewriteSecrets(cfg); err != nil {
			_ = env.Stop()
			return nil, nil, fmt.Errorf("encrypting existing Secrets at rest: %w", err)
		}
	}
	return env, cfg, nil
}

// SecretEncryptionFile is the instance's encryption configuration, beside its etcd data: it holds the key the
// API server encrypts Secrets with, so it is durable state backed up with etcd (ADR-125 §3).
const SecretEncryptionFile = "apiserver-encryption.yaml"

// secretEncryptionConfig returns the API server's EncryptionConfiguration for Secrets, creating it with a new
// 32-byte secretbox key when absent; created reports a new key, so Secrets written before it are rewritten.
// A persistent instance keeps it beside its etcd data; an ephemeral one in a private temporary directory.
func secretEncryptionConfig(etcdDataDir string) (path string, created bool, err error) {
	dir := filepath.Dir(etcdDataDir)
	if etcdDataDir == "" {
		if dir, err = os.MkdirTemp("", "kakt-apiserver-"); err != nil {
			return "", false, fmt.Errorf("creating the encryption configuration directory: %w", err)
		}
	}
	path = filepath.Join(dir, SecretEncryptionFile)
	if _, statErr := os.Stat(path); statErr == nil {
		return path, false, nil
	} else if !os.IsNotExist(statErr) {
		return "", false, fmt.Errorf("reading %s: %w", path, statErr)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", false, fmt.Errorf("generating the Secret encryption key: %w", err)
	}
	doc := fmt.Sprintf(`apiVersion: apiserver.config.k8s.io/v1
kind: EncryptionConfiguration
resources:
  - resources: [secrets]
    providers:
      - secretbox:
          keys:
            - name: kakt-instance-1
              secret: %s
      - identity: {}
`, base64.StdEncoding.EncodeToString(key))
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(doc), 0o600); err != nil {
		return "", false, fmt.Errorf("writing %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", false, fmt.Errorf("installing %s: %w", path, err)
	}
	return path, true, nil
}

// rewriteSecrets writes every Secret back unchanged, so the API server stores each encrypted with the new key.
func rewriteSecrets(cfg *rest.Config) error {
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return err
	}
	ctx := context.Background()
	list, err := cs.CoreV1().Secrets("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	for i := range list.Items {
		sec := &list.Items[i]
		if _, err := cs.CoreV1().Secrets(sec.Namespace).Update(ctx, sec, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("rewriting Secret %s/%s: %w", sec.Namespace, sec.Name, err)
		}
	}
	return nil
}

func writeKubeconfig(rc *rest.Config, path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	kc := clientcmdapi.NewConfig()
	kc.Clusters["kakt-emu"] = &clientcmdapi.Cluster{
		Server:                   rc.Host,
		CertificateAuthorityData: rc.CAData,
		InsecureSkipTLSVerify:    rc.Insecure,
	}
	kc.AuthInfos["kakt-emu-admin"] = &clientcmdapi.AuthInfo{
		ClientCertificateData: rc.CertData,
		ClientKeyData:         rc.KeyData,
		Token:                 rc.BearerToken,
	}
	kc.Contexts["kakt-emu"] = &clientcmdapi.Context{
		Cluster:  "kakt-emu",
		AuthInfo: "kakt-emu-admin",
	}
	kc.CurrentContext = "kakt-emu"
	return clientcmd.WriteToFile(*kc, path)
}

// SeedBaselineResources creates the burst-tenant PriorityClass, tenant and
// platform namespaces (with PSA enforce=restricted), Kyverno-equivalent
// ValidatingAdmissionPolicy for @sha256: digests, and materialized Secrets/ConfigMaps.
func SeedBaselineResources(ctx context.Context, c client.Client, cfg Config, ep Endpoints) error {
	// 1. PriorityClass: burst-tenant (required by EphemeralJob pods)
	pc := &schedulingv1.PriorityClass{
		ObjectMeta: metav1.ObjectMeta{Name: "burst-tenant"},
		Value:      100000,
	}
	if err := ensureCreate(ctx, c, pc); err != nil {
		return fmt.Errorf("seeding PriorityClass burst-tenant: %w", err)
	}

	// 2. Platform namespace
	platNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: cfg.PlatformNamespace,
			Labels: map[string]string{
				"pod-security.kubernetes.io/enforce": "restricted",
			},
		},
	}
	if err := ensureCreate(ctx, c, platNS); err != nil {
		return fmt.Errorf("seeding platform namespace: %w", err)
	}

	// 3. Consumer application namespace with ADR-088, ADR-108 & PSA restricted labels
	appNS := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: cfg.Namespace,
			Labels: map[string]string{
				"tenant-id":                          cfg.TenantID,
				"app-id":                             cfg.AppID,
				"pod-security.kubernetes.io/enforce": "restricted",
				"pod-security.kubernetes.io/warn":    "restricted",
				"pod-security.kubernetes.io/audit":   "restricted",
			},
			Annotations: map[string]string{
				"preview-access.kamarkat.io/app-origin": cfg.AppOrigin,
			},
		},
	}
	if err := ensureNamespace(ctx, c, appNS); err != nil {
		return fmt.Errorf("seeding app namespace: %w", err)
	}

	// 4. Default ServiceAccount inside app namespace (for TokenRequest / TokenReview)
	sa := &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: cfg.Namespace},
	}
	if err := ensureCreate(ctx, c, sa); err != nil {
		return fmt.Errorf("seeding default ServiceAccount: %w", err)
	}

	// 4b. Seed virtual worker Nodes matching Kamarkat placement.go selectors (home & burst) when the provider requires virtual nodes.
	if prov, pErr := NewSubstrateProvider(cfg); pErr == nil && prov.SeedVirtualNodes() {
		for _, n := range []struct {
			name string
			loc  string
		}{
			{"kakt-emu-home", "on-prem"},
			{"kakt-emu-burst", "hetzner"},
		} {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{
					Name: n.name,
					Labels: map[string]string{
						"node-role.kubernetes.io/worker": "",
						"workload-location":              n.loc,
					},
				},
				Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{
						Type:   corev1.NodeReady,
						Status: corev1.ConditionTrue,
					}},
				},
			}
			if err := ensureCreate(ctx, c, node); err != nil {
				return fmt.Errorf("seeding virtual node %s: %w", n.name, err)
			}
		}
	}

	// 5. Kyverno-equivalent ValidatingAdmissionPolicy enforcing @sha256: on EphemeralJob
	fail := admissionv1.Fail
	vap := &admissionv1.ValidatingAdmissionPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "kamarkat-require-image-digest"},
		Spec: admissionv1.ValidatingAdmissionPolicySpec{
			FailurePolicy: &fail,
			MatchConstraints: &admissionv1.MatchResources{
				ResourceRules: []admissionv1.NamedRuleWithOperations{{
					RuleWithOperations: admissionv1.RuleWithOperations{
						Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
						Rule: admissionv1.Rule{
							APIGroups:   []string{"compute.nutgraf.in"},
							APIVersions: []string{"v1alpha1"},
							Resources:   []string{"ephemeraljobs"},
						},
					},
				}},
			},
			Validations: []admissionv1.Validation{{
				Expression: `object.spec.image.matches('^[a-zA-Z0-9_./-]+@sha256:[a-fA-F0-9]{64}$')`,
				Message:    "EphemeralJob spec.image must be digest-pinned (<repo>@sha256:<64-hex>)",
			}},
		},
	}
	if err := ensureCreate(ctx, c, vap); err != nil {
		return fmt.Errorf("seeding ValidatingAdmissionPolicy: %w", err)
	}
	vapb := &admissionv1.ValidatingAdmissionPolicyBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "kamarkat-require-image-digest-binding"},
		Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
			PolicyName:        vap.Name,
			ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
		},
	}
	if err := ensureCreate(ctx, c, vapb); err != nil {
		return fmt.Errorf("seeding ValidatingAdmissionPolicyBinding: %w", err)
	}

	// 6. Materialize universal-tenant ConfigMaps and Secrets
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "tenant-public-endpoint", Namespace: cfg.Namespace},
		Data: map[string]string{
			"PUBLIC_BASE_URL": ep.Gateway,
			"OIDC_ISSUER_URL": ep.OIDCIssuer,
			"OIDC_JWKS_URL":   ep.JWKS,
		},
	}
	if err := ensureCreate(ctx, c, cm); err != nil {
		return err
	}
	if fleetID := strings.ToLower(strings.TrimSpace(cfg.AppID)); fleetID != "" {
		s3AccessKey := "emu-s3-access"
		s3SecretKey := "emu-s3-secret"
		if ep.S3CredentialsFile != "" {
			if raw, rErr := os.ReadFile(ep.S3CredentialsFile); rErr == nil {
				for _, line := range strings.Split(string(raw), "\n") {
					if k, v, ok := strings.Cut(line, "="); ok {
						switch strings.TrimSpace(k) {
						case "aws_access_key_id":
							s3AccessKey = strings.TrimSpace(v)
						case "aws_secret_access_key":
							s3SecretKey = strings.TrimSpace(v)
						}
					}
				}
			}
		}
		bucketName := fleetID + "-s3-dev"
		if len(cfg.S3.Buckets) > 0 && strings.TrimSpace(cfg.S3.Buckets[0]) != "" {
			bucketName = strings.TrimSpace(cfg.S3.Buckets[0])
		}
		cfgData := map[string]string{
			"S3_ENDPOINT_URL":     ep.S3,
			"S3_BUCKET_NAME":      bucketName,
			"S3_FORCE_PATH_STYLE": "true",
		}
		if ep.S3Region != "" {
			cfgData["S3_REGION"] = ep.S3Region
		}
		if ep.OpenFGA != "" {
			cfgData["OPENFGA_API_URL"] = ep.OpenFGA
			cfgData["FGA_API_URL"] = ep.OpenFGA
		}
		s3Cfg := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: fleetID + "-config", Namespace: cfg.Namespace},
			Data:       cfgData,
		}
		if err := ensureConfigMapData(ctx, c, s3Cfg); err != nil {
			return err
		}
		secData := map[string]string{
			"S3_ACCESS_KEY_ID":     s3AccessKey,
			"S3_SECRET_ACCESS_KEY": s3SecretKey,
		}
		s3Sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: fleetID + "-sdk-secrets", Namespace: cfg.Namespace},
			StringData: secData,
		}
		if err := ensureCreate(ctx, c, s3Sec); err != nil {
			return err
		}
	}
	for secName, kv := range cfg.Secrets {
		if err := upsertSecret(ctx, c, cfg.Namespace, secName, kv); err != nil {
			return err
		}
	}
	return nil
}

func upsertSecret(ctx context.Context, c client.Client, ns, name string, kv map[string]string) error {
	var cur corev1.Secret
	err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &cur)
	if err == nil {
		cur.StringData = kv
		cur.Data = nil
		return c.Update(ctx, &cur)
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	return ensureCreate(ctx, c, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		StringData: kv,
	})
}

func ensureNamespace(ctx context.Context, c client.Client, want *corev1.Namespace) error {
	err := c.Create(ctx, want)
	if err == nil {
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var cur corev1.Namespace
	if gErr := c.Get(ctx, client.ObjectKey{Name: want.Name}, &cur); gErr != nil {
		return gErr
	}
	if cur.Labels == nil {
		cur.Labels = map[string]string{}
	}
	for k, v := range want.Labels {
		cur.Labels[k] = v
	}
	if cur.Annotations == nil {
		cur.Annotations = map[string]string{}
	}
	for k, v := range want.Annotations {
		cur.Annotations[k] = v
	}
	return c.Update(ctx, &cur)
}

func ensureCreate(ctx context.Context, c client.Client, obj client.Object) error {
	err := c.Create(ctx, obj)
	if apierrors.IsAlreadyExists(err) {
		return nil
	}
	return err
}

func ensureConfigMapData(ctx context.Context, c client.Client, desired *corev1.ConfigMap) error {
	err := c.Create(ctx, desired)
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	var existing corev1.ConfigMap
	if gErr := c.Get(ctx, client.ObjectKeyFromObject(desired), &existing); gErr != nil {
		return gErr
	}
	if existing.Data == nil {
		existing.Data = make(map[string]string, len(desired.Data))
	}
	for k, v := range desired.Data {
		existing.Data[k] = v
	}
	return c.Update(ctx, &existing)
}
