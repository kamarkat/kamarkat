// Package embedded exports the real EphemeralJob and PreviewAccess
// controllers, admission webhook, and HTTP surface so kakt emu can run them
// in-process against an envtest Kubernetes API server without duplicating
// operator logic.
package embedded

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	operatorcrds "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator"
	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
	"github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/internal/controller"
	"github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/internal/previewaccess"
)

// AddToScheme registers compute.nutgraf.in/v1alpha1 types on s.
func AddToScheme(s *runtime.Scheme) error {
	return computev1alpha1.AddToScheme(s)
}

// CRDManifests returns the raw YAML bytes of every CRD defined by
// ephemeral-job-operator (EphemeralJob and PreviewAccess).
func CRDManifests() (map[string][]byte, error) {
	out := map[string][]byte{}
	err := fs.WalkDir(operatorcrds.CRDs, "config/crd/bases", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := operatorcrds.CRDs.ReadFile(path)
		if err != nil {
			return err
		}
		out[d.Name()] = b
		return nil
	})
	return out, err
}

// Options configures the embedded EphemeralJob + PreviewAccess operators.
// ActorRoutes and PreviewTarget let the host reach previews that target a
// Substrate Actor (ADR-108 amendment 2026-12-25).
type (
	ActorRoutes   = previewaccess.ActorRoutes
	PreviewTarget = previewaccess.Target
	// StaticObjects reads published exports; StaticObject is one, ErrNoObject a key the bucket lacks.
	StaticObjects = previewaccess.StaticObjects
	StaticObject  = previewaccess.StaticObject
)

// ErrNoObject is a StaticObjects answer for a key the bucket does not hold.
var ErrNoObject = previewaccess.ErrNoObject

type Options struct {
	// Actors reaches records that target an Actor; nil where the host runs no
	// Actor router, and such a record's target lookup then fails.
	Actors             ActorRoutes
	ProvisioningBudget time.Duration
	NetworkPolicy      string // "cilium" or "none"
	PreviewDomain      string
	// StaticObjects reads published exports (staticRef records); nil when the host has no object storage.
	StaticObjects StaticObjects
	// PreviewBase is the URL a preview is opened at, with {host} for the record's host.
	PreviewBase       string
	PlatformNamespace string
	OIDCIssuer        string
	OIDCJWKSURL       string
	HTTPClient        *http.Client
	Callers           previewaccess.Callers
	Logger            logr.Logger
}

// PreviewSurface exposes the real platform-mode PreviewAccess HTTP handlers.
type PreviewSurface struct {
	AppAPI   http.Handler
	Previews http.Handler
	Index    *previewaccess.Index
}

// SetupWithManager registers the real EphemeralJobReconciler,
// previewaccess.Reconciler, previewaccess.Admission webhook, and constructs
// the platform-mode PreviewAccess HTTP handlers against mgr.
func SetupWithManager(ctx context.Context, mgr ctrl.Manager, clientset kubernetes.Interface, opts Options) (*PreviewSurface, error) {
	mode, err := controller.ParseNetworkPolicyMode(opts.NetworkPolicy)
	if err != nil {
		return nil, err
	}
	if opts.ProvisioningBudget == 0 {
		opts.ProvisioningBudget = 30 * time.Second
	}
	if !strings.Contains(opts.PreviewBase, "{host}") {
		return nil, fmt.Errorf("PreviewBase %q must contain {host}", opts.PreviewBase)
	}
	if opts.PreviewDomain == "" {
		return nil, errors.New("PreviewDomain is required")
	}
	if opts.PlatformNamespace == "" {
		opts.PlatformNamespace = "platform-ops"
	}

	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Event{}, "involvedObject.name",
		func(o client.Object) []string {
			e, ok := o.(*corev1.Event)
			if !ok {
				return nil
			}
			return []string{e.InvolvedObject.Name}
		},
	); err != nil {
		return nil, fmt.Errorf("indexing events by involvedObject.name: %w", err)
	}

	if err := (&controller.EphemeralJobReconciler{
		Client:             mgr.GetClient(),
		Scheme:             mgr.GetScheme(),
		APIReader:          mgr.GetAPIReader(),
		Clientset:          clientset,
		ProvisioningBudget: opts.ProvisioningBudget,
		NetworkPolicy:      mode,
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("setting up EphemeralJobReconciler: %w", err)
	}

	index := &previewaccess.Index{Client: mgr.GetClient(), Actors: opts.Actors}
	if err := (&previewaccess.Reconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Index:          index,
		Domain:         opts.PreviewDomain,
		Namespace:      opts.PlatformNamespace,
		PodLabels:      map[string]string{"app": "preview-access"},
		RenderPolicies: mode == controller.NetworkPolicyCilium,
		ServesStatic:   opts.StaticObjects != nil,
	}).SetupWithManager(mgr); err != nil {
		return nil, fmt.Errorf("setting up previewaccess.Reconciler: %w", err)
	}

	if mgr.GetWebhookServer() != nil {
		mgr.GetWebhookServer().Register(previewaccess.PathValidate,
			&webhook.Admission{Handler: &previewaccess.Admission{Reader: mgr.GetClient()}})
	}

	key, err := ensureSigningKey(ctx, mgr.GetAPIReader(), mgr.GetClient(), opts.PlatformNamespace)
	if err != nil {
		return nil, err
	}
	signer, err := previewaccess.NewSigner(key)
	if err != nil {
		return nil, err
	}

	hc := opts.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	callers := opts.Callers
	if callers == nil {
		callers = staticCallerNS(opts.PlatformNamespace)
	}

	identity := &previewaccess.GatewayIdentity{
		Reader:  mgr.GetClient(),
		Callers: callers,
		Verify: &previewaccess.Verifier{
			Issuer:  opts.OIDCIssuer,
			JWKSURL: opts.OIDCJWKSURL,
			HTTP:    hc,
		},
		Log: opts.Logger,
	}
	session := &previewaccess.CookieSession{
		Index:       index,
		Codes:       &previewaccess.Codes{},
		Signer:      signer,
		Log:         opts.Logger,
		PreviewBase: opts.PreviewBase,
	}
	srv := &previewaccess.Server{
		Reader:   mgr.GetClient(),
		Index:    index,
		Identity: identity,
		Session:  session,
		Log:      opts.Logger,
		Static:   opts.StaticObjects,
	}
	return &PreviewSurface{
		AppAPI:   srv.AppAPI(),
		Previews: srv.Previews(),
		Index:    index,
	}, nil
}

// StaticCallers maps every gateway caller to one application namespace: the host's single application.
func StaticCallers(namespace string) previewaccess.Callers { return staticCallerNS(namespace) }

type staticCallerNS string

func (s staticCallerNS) NamespaceFor(string) (string, bool) { return string(s), true }

// PreviewValidatePath returns the admission webhook path for PreviewAccess.
func PreviewValidatePath() string { return previewaccess.PathValidate }

func ensureSigningKey(ctx context.Context, r client.Reader, w client.Client, ns string) ([]byte, error) {
	const name = "preview-access-signing-key"
	var nsObj corev1.Namespace
	if err := r.Get(ctx, client.ObjectKey{Name: ns}, &nsObj); apierrors.IsNotFound(err) {
		if cErr := w.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); cErr != nil && !apierrors.IsAlreadyExists(cErr) {
			return nil, fmt.Errorf("creating platform namespace %s: %w", ns, cErr)
		}
	}
	var s corev1.Secret
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &s); err == nil && len(s.Data["key"]) >= 32 {
		return s.Data["key"], nil
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	s = corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Data:       map[string][]byte{"key": b},
	}
	if err := w.Create(ctx, &s); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating %s/%s: %w", ns, name, err)
	}
	if err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &s); err != nil {
		return nil, err
	}
	return s.Data["key"], nil
}
