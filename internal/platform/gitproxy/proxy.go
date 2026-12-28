package gitproxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CallerIdentity identifies the authenticated kagent Agent making a git proxy request.
type CallerIdentity struct {
	Namespace string
	Name      string
	UID       string
	Labels    map[string]string
}

// CallerResolver verifies a platform-injected Actor JWT and returns the owning Agent.
type CallerResolver interface {
	ResolveCaller(ctx context.Context, actorJWT string) (*CallerIdentity, error)
}

// Proxy routes Git Smart HTTP requests to an upstream Git host while enforcing
// per-caller entitlement and injecting per-repository credentials from declared
// RepositoryToken Secrets.
type Proxy struct {
	// Upstreams is each repository host's git origin (ADR-126 §1), by the host a repository's credential names.
	Upstreams map[string]Upstream
	K8s       client.Client
	Clientset kubernetes.Interface
	Namespace string
	// Resolver resolves an Actor token to the kagent Agent it belongs to.
	Resolver CallerResolver
	// Actors verifies the platform-minted Actor token every request carries.
	Actors ActorVerifier
	// Authorizer is the application's authorizer each request is checked against (ADR-121, ADR-126 §2).
	Authorizer Authorizer
}

// Handler returns an http.Handler enforcing caller entitlement and
// per-repository RepositoryToken authorization.
func (p *Proxy) Handler() http.Handler {

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		owner, repo, ok := parseGitRepoFromPath(r.URL.Path)
		if !ok {
			http.Error(w, "invalid git repository path", http.StatusBadRequest)
			return
		}
		needsWrite := strings.HasSuffix(r.URL.Path, "/git-receive-pack") ||
			r.URL.Query().Get("service") == "git-receive-pack"

		actorJWT := extractActorJWT(r)
		if actorJWT == "" || p.Actors == nil || p.Authorizer == nil {
			http.Error(w, fmt.Sprintf("caller identity required for repository %s/%s", owner, repo), http.StatusForbidden)
			return
		}
		// The caller's identities: the Actor its token names, always, and its Agent when it belongs to one.
		actor, err := p.Actors.Verify(r.Context(), actorJWT)
		if err != nil {
			http.Error(w, fmt.Sprintf("caller identity rejected for repository %s/%s: %v", owner, repo, err), http.StatusForbidden)
			return
		}
		subjects := []string{actor.Subject()}
		if p.Resolver != nil {
			caller, rErr := p.Resolver.ResolveCaller(r.Context(), actorJWT)
			switch {
			case rErr == nil && caller != nil:
				subjects = append(subjects, AgentSubject(caller))
			case rErr != nil && !isNoAgent(rErr):
				http.Error(w, fmt.Sprintf("resolving the caller's Agent for repository %s/%s: %v", owner, repo, rErr), http.StatusBadGateway)
				return
			}
		}

		var opts []client.ListOption
		if p.Namespace != "" {
			opts = append(opts, client.InNamespace(p.Namespace))
		}
		var list computev1alpha1.RepositoryTokenList
		if err := p.K8s.List(r.Context(), &list, opts...); err != nil {
			http.Error(w, fmt.Sprintf("listing repository credentials: %v", err), http.StatusBadGateway)
			return
		}
		// The repository's credential for exactly this permission: a fetch uses its read credential, a push its
		// write credential.
		want, relation := "read", "reader"
		if needsWrite {
			want, relation = "write", "writer"
		}
		var chosen *computev1alpha1.RepositoryToken
		for i := range list.Items {
			item := &list.Items[i]
			if strings.EqualFold(strings.TrimSpace(item.Spec.Repository.Owner), owner) &&
				strings.EqualFold(strings.TrimSpace(item.Spec.Repository.Name), repo) &&
				strings.ToLower(strings.TrimSpace(item.Spec.Permissions.Contents)) == want {
				chosen = item
				break
			}
		}
		if chosen == nil {
			http.Error(w, fmt.Sprintf("repository %s/%s has no %s credential", owner, repo, want), http.StatusForbidden)
			return
		}
		object := "repository:" + owner + "/" + repo
		allowed := false
		for _, subject := range subjects {
			ok, cErr := p.Authorizer.Check(r.Context(), chosen.Spec.Authorizer.StoreID, chosen.Spec.Authorizer.ModelID, subject, relation, object)
			if cErr != nil {
				http.Error(w, fmt.Sprintf("authorizing %s on repository %s/%s: %v", relation, owner, repo, cErr), http.StatusForbidden)
				return
			}
			if ok {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, fmt.Sprintf("%s is not a %s of repository %s/%s", strings.Join(subjects, " or "), relation, owner, repo), http.StatusForbidden)
			return
		}

		ns := chosen.Namespace
		if ns == "" {
			ns = "default"
		}
		sec, err := p.Clientset.CoreV1().Secrets(ns).Get(r.Context(), chosen.Spec.SecretName, metav1.GetOptions{})
		if err != nil {
			http.Error(w, fmt.Sprintf("reading RepositoryToken secret %s/%s: %v", ns, chosen.Spec.SecretName, err), http.StatusForbidden)
			return
		}

		basic := strings.TrimSpace(string(sec.Data["basic"]))
		if basic == "" {
			if tok := strings.TrimSpace(string(sec.Data["token"])); tok != "" {
				basic = base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))
			}
		}
		if basic == "" {
			http.Error(w, fmt.Sprintf("RepositoryToken secret %s/%s has no token", ns, chosen.Spec.SecretName), http.StatusForbidden)
			return
		}

		outReq := r.Clone(r.Context())
		outReq.Header.Del("X-Actor-Identity")
		outReq.Header.Set("Authorization", "Basic "+basic)
		up, ok := p.Upstreams[chosen.Spec.Host]
		if !ok || up.URL == nil {
			http.Error(w, fmt.Sprintf("repository %s/%s is on host %q, which this proxy does not serve", owner, repo, chosen.Spec.Host), http.StatusBadGateway)
			return
		}
		up.reverseProxy().ServeHTTP(w, outReq)
	})
}

func extractActorJWT(r *http.Request) string {
	for _, hdr := range []string{"X-Actor-Identity", "Authorization"} {
		val := strings.TrimSpace(r.Header.Get(hdr))
		if len(val) > 7 && strings.EqualFold(val[:7], "Bearer ") {
			if tok := strings.TrimSpace(val[7:]); tok != "" {
				return tok
			}
		}
	}
	return ""
}

func parseGitRepoFromPath(rawPath string) (owner, repo string, ok bool) {
	p := strings.TrimPrefix(rawPath, "/")
	parts := strings.Split(p, "/")
	if len(parts) < 2 {
		return "", "", false
	}
	owner = strings.TrimSpace(parts[0])
	repo = strings.TrimSuffix(strings.TrimSpace(parts[1]), ".git")
	if owner == "" || repo == "" {
		return "", "", false
	}
	return owner, repo, true
}

// KagentIdentityResolver resolves Actor JWTs via kagent's AgentIdentityService/ResolveAgentIdentity.
type KagentIdentityResolver struct {
	Endpoint string
	CAPEM    []byte
}

// ResolveCaller calls AgentIdentityService/ResolveAgentIdentity with the Actor JWT.
func (k *KagentIdentityResolver) ResolveCaller(ctx context.Context, actorJWT string) (*CallerIdentity, error) {
	ep := strings.TrimSpace(k.Endpoint)
	if ep == "" {
		return nil, fmt.Errorf("kagent API endpoint is not configured")
	}
	target := ep
	useTLS := false
	if u, err := url.Parse(ep); err == nil && u.Host != "" {
		target = u.Host
		useTLS = strings.EqualFold(u.Scheme, "https")
	}

	credsOpt := grpc.WithTransportCredentials(insecure.NewCredentials())
	if useTLS {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		if len(k.CAPEM) > 0 {
			pool := x509.NewCertPool()
			pool.AppendCertsFromPEM(k.CAPEM)
			tlsCfg.RootCAs = pool
		}
		credsOpt = grpc.WithTransportCredentials(credentials.NewTLS(tlsCfg))
	}

	cc, err := grpc.NewClient(target, credsOpt, grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})))
	if err != nil {
		return nil, err
	}
	defer cc.Close()

	callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+actorJWT))
	var respBytes []byte
	if err := cc.Invoke(callCtx, "/kagent.api.v1.AgentIdentityService/ResolveAgentIdentity", []byte{}, &respBytes); err != nil {
		return nil, err
	}
	return decodeResolveAgentIdentityResponse(respBytes)
}

type rawBytesCodec struct{}

func (rawBytesCodec) Name() string { return "raw" }
func (rawBytesCodec) Marshal(v any) ([]byte, error) {
	b, _ := v.([]byte)
	return b, nil
}
func (rawBytesCodec) Unmarshal(data []byte, v any) error {
	p, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("unexpected target %T", v)
	}
	*p = append([]byte(nil), data...)
	return nil
}

func decodeResolveAgentIdentityResponse(b []byte) (*CallerIdentity, error) {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		if num == 1 && typ == protowire.BytesType {
			msg, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			return decodeAgentIdentity(msg)
		}
		m := protowire.ConsumeFieldValue(num, typ, b)
		if m < 0 {
			return nil, protowire.ParseError(m)
		}
		b = b[m:]
	}
	return nil, fmt.Errorf("ResolveAgentIdentityResponse missing agent")
}

func decodeAgentIdentity(b []byte) (*CallerIdentity, error) {
	out := &CallerIdentity{Labels: map[string]string{}}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return nil, protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			s, m := protowire.ConsumeString(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			out.Namespace = s
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			s, m := protowire.ConsumeString(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			out.Name = s
			b = b[m:]
		case num == 3 && typ == protowire.BytesType:
			s, m := protowire.ConsumeString(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			out.UID = s
			b = b[m:]
		case num == 4 && typ == protowire.BytesType:
			entry, m := protowire.ConsumeBytes(b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			k, v, err := decodeMapEntry(entry)
			if err != nil {
				return nil, err
			}
			if k != "" {
				out.Labels[k] = v
			}
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return nil, protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	if out.Name == "" {
		return nil, fmt.Errorf("AgentIdentity missing name")
	}
	return out, nil
}

func decodeMapEntry(b []byte) (string, string, error) {
	var k, v string
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return "", "", protowire.ParseError(n)
		}
		b = b[n:]
		switch {
		case num == 1 && typ == protowire.BytesType:
			s, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			k = s
			b = b[m:]
		case num == 2 && typ == protowire.BytesType:
			s, m := protowire.ConsumeString(b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			v = s
			b = b[m:]
		default:
			m := protowire.ConsumeFieldValue(num, typ, b)
			if m < 0 {
				return "", "", protowire.ParseError(m)
			}
			b = b[m:]
		}
	}
	return k, v, nil
}

// Upstream is one repository host's git origin and the transport that reaches it.
type Upstream struct {
	URL       *url.URL
	Transport http.RoundTripper
}

func (u Upstream) reverseProxy() *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			req.URL.Scheme = u.URL.Scheme
			req.URL.Host = u.URL.Host
			req.Host = u.URL.Host
		},
		Transport:     u.Transport,
		FlushInterval: -1,
	}
}
