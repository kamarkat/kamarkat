package gitproxy

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type stubResolver struct {
	tokens map[string]*CallerIdentity
}

func (s *stubResolver) ResolveCaller(_ context.Context, actorJWT string) (*CallerIdentity, error) {
	if id, ok := s.tokens[actorJWT]; ok {
		return id, nil
	}
	return nil, fmt.Errorf("unknown actor token")
}

type stubActors struct {
	tokens map[string]ActorIdentity
}

func (s *stubActors) Verify(_ context.Context, token string) (ActorIdentity, error) {
	if id, ok := s.tokens[token]; ok {
		return id, nil
	}
	return ActorIdentity{}, fmt.Errorf("unknown actor token")
}

// stubAuthorizer answers from a fixed relationship set; reader is implied by writer, as the model defines.
type stubAuthorizer struct {
	tuples map[string]bool
}

func (s *stubAuthorizer) Check(_ context.Context, _, _, user, relation, object string) (bool, error) {
	if s.tuples[user+"|"+relation+"|"+object] {
		return true, nil
	}
	return relation == "reader" && s.tuples[user+"|writer|"+object], nil
}

func TestProxyCallerEntitlementAndTokenSelection(t *testing.T) {
	var mu sync.Mutex
	seenAuth := map[string]string{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth[r.URL.Path] = r.Header.Get("Authorization")
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	upURL, _ := url.Parse(upstream.URL)

	scheme := runtime.NewScheme()
	if err := computev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}

	projAAppWrite := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "proj-a-app-write", Namespace: "ns1"},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "proj-a-app"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "proj-a-app-sec",
			Authorizer:  computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}
	projABizWrite := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-write", Namespace: "ns1"},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "proj-a-biz"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "proj-a-biz-write-sec",
			Authorizer:  computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}
	projABizRead := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-read", Namespace: "ns1"},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "proj-a-biz"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
			SecretName:  "proj-a-biz-read-sec",
			Authorizer:  computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}
	projBBizRead := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "proj-b-biz-read", Namespace: "ns1"},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "proj-b-biz"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
			SecretName:  "proj-b-biz-read-sec",
			Authorizer:  computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}

	k8s := ctrlfake.NewClientBuilder().WithScheme(scheme).WithObjects(
		projAAppWrite, projABizWrite, projABizRead, projBBizRead,
	).Build()

	b64 := func(tok string) []byte {
		return []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))
	}
	cs := k8sfake.NewSimpleClientset(
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "proj-a-app-sec", Namespace: "ns1"}, Data: map[string][]byte{"basic": b64("tok-a-app")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-write-sec", Namespace: "ns1"}, Data: map[string][]byte{"basic": b64("tok-a-biz-w")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-read-sec", Namespace: "ns1"}, Data: map[string][]byte{"basic": b64("tok-a-biz-r")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "proj-b-biz-read-sec", Namespace: "ns1"}, Data: map[string][]byte{"basic": b64("tok-b-biz-r")}},
	)

	resolver := &stubResolver{
		tokens: map[string]*CallerIdentity{
			"jwt-a-builder": {Namespace: "ns1", Name: "a-builder", Labels: map[string]string{"app-id": "proj-a", "pack": "business-builders"}},
			"jwt-a-reader":  {Namespace: "ns1", Name: "a-reader", Labels: map[string]string{"app-id": "proj-a", "pack": "channel"}},
		},
	}

	actors := &stubActors{tokens: map[string]ActorIdentity{
		"jwt-a-builder": {Atespace: "ns1", Name: "a-builder-session", UID: "u-builder"},
		"jwt-a-reader":  {Atespace: "ns1", Name: "a-reader-session", UID: "u-reader"},
	}}
	authz := &stubAuthorizer{tuples: map[string]bool{
		"kagent_agent:ns1/a-builder|writer|repository:acme/proj-a-biz": true,
		"kagent_agent:ns1/a-builder|writer|repository:acme/proj-a-app": true,
		"kagent_agent:ns1/a-reader|reader|repository:acme/proj-a-biz":  true,
		"kagent_agent:ns1/a-reader|writer|repository:acme/proj-a-app":  true,
	}}
	p := &Proxy{Upstreams: map[string]Upstream{"github": {URL: upURL}}, K8s: k8s, Clientset: cs, Namespace: "ns1", Resolver: resolver, Actors: actors, Authorizer: authz}
	srv := httptest.NewServer(p.Handler())
	defer srv.Close()

	doReq := func(jwt, path, body string) (int, string) {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
		if jwt != "" {
			req.Header.Set("Authorization", "Bearer "+jwt)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("HTTP %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 1. Project A Business Builders pushes to A's business & app repos -> 200.
	if code, body := doReq("jwt-a-builder", "/acme/proj-a-biz.git/git-receive-pack", "pack"); code != http.StatusOK {
		t.Fatalf("builder push biz-a: %d %s", code, body)
	}
	if code, body := doReq("jwt-a-builder", "/acme/proj-a-app.git/git-receive-pack", "pack"); code != http.StatusOK {
		t.Fatalf("builder push app-a: %d %s", code, body)
	}

	// 2. Project A reader fetches A's business repo -> 200; push -> 403; pushes A's app repo -> 200.
	if code, body := doReq("jwt-a-reader", "/acme/proj-a-biz.git/git-upload-pack", "want"); code != http.StatusOK {
		t.Fatalf("reader fetch biz-a: %d %s", code, body)
	}
	if code, body := doReq("jwt-a-reader", "/acme/proj-a-biz.git/git-receive-pack", "pack"); code != http.StatusForbidden || !strings.Contains(body, "acme/proj-a-biz") {
		t.Fatalf("expected 403 naming acme/proj-a-biz on reader push, got %d %q", code, body)
	}
	if code, body := doReq("jwt-a-reader", "/acme/proj-a-app.git/git-receive-pack", "pack"); code != http.StatusOK {
		t.Fatalf("reader push app-a: %d %s", code, body)
	}

	// 3. Project A Agent fetching Project B's business repo (token exists for B) -> 403 naming acme/proj-b-biz.
	if code, body := doReq("jwt-a-reader", "/acme/proj-b-biz.git/git-upload-pack", "want"); code != http.StatusForbidden || !strings.Contains(body, "acme/proj-b-biz") || !strings.Contains(body, "is not a reader") {
		t.Fatalf("expected 403 entitlement refusal naming acme/proj-b-biz, got %d %q", code, body)
	}

	// 4. Unauthenticated request (no Actor JWT) -> 403.
	if code, body := doReq("", "/acme/proj-a-biz.git/git-upload-pack", "want"); code != http.StatusForbidden || !strings.Contains(body, "acme/proj-a-biz") {
		t.Fatalf("expected 403 for missing actor JWT, got %d %q", code, body)
	}

	mu.Lock()
	if got := seenAuth["/acme/proj-a-biz.git/git-receive-pack"]; got != "Basic "+string(b64("tok-a-biz-w")) {
		t.Fatalf("unexpected biz-a write auth header: %q", got)
	}
	if got := seenAuth["/acme/proj-a-biz.git/git-upload-pack"]; got != "Basic "+string(b64("tok-a-biz-r")) {
		t.Fatalf("unexpected biz-a read auth header: %q", got)
	}
	mu.Unlock()
}
