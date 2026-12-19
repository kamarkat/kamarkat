package environment

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/version"
	"k8s.io/client-go/rest"
)

func TestCloudEnvironmentConnectAndContract(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/version":
			_ = json.NewEncoder(w).Encode(version.Info{Major: "1", Minor: "35", GitVersion: "v1.35.0"})
		case "/api/v1/namespaces/team-a":
			_ = json.NewEncoder(w).Encode(corev1.Namespace{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: "team-a"},
			})
		case "/api/v1/namespaces/team-a/configmaps/tenant-public-endpoint":
			_ = json.NewEncoder(w).Encode(corev1.ConfigMap{
				TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"},
				ObjectMeta: metav1.ObjectMeta{Name: "tenant-public-endpoint", Namespace: "team-a"},
				Data: map[string]string{
					"PUBLIC_BASE_URL": "https://gw.example.test",
					"OIDC_ISSUER_URL": "https://auth.example.test",
					"OIDC_JWKS_URL":   "https://auth.example.test/jwks.json",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	env, err := ConnectCloud(context.Background(), CloudConfig{
		Name:       "prod-spoke",
		Namespace:  "team-a",
		RESTConfig: &rest.Config{Host: srv.URL},
		Endpoints: Endpoints{
			KagentAPI:   "https://kagent.example.test:8443",
			GitHubProxy: "http://git-egress-proxy.team-a.svc:8080",
		},
	})
	if err != nil {
		t.Fatalf("ConnectCloud: %v", err)
	}
	defer func() { _ = env.Close() }()

	if err := VerifyContract(context.Background(), env); err != nil {
		t.Fatalf("VerifyContract failed: %v", err)
	}
	if env.Target() != TargetCloud {
		t.Fatalf("expected TargetCloud, got %q", env.Target())
	}
	ep := env.Endpoints()
	if ep.Gateway != "https://gw.example.test" || ep.OIDCIssuer != "https://auth.example.test" || ep.GitHubProxy != "http://git-egress-proxy.team-a.svc:8080" {
		t.Fatalf("unexpected discovered endpoints: %+v", ep)
	}
}
