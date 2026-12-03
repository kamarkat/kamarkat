package tenant

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestGiteaHostRepoURLAndClusterURL(t *testing.T) {
	h := &GiteaHost{
		BaseURL:    "http://127.0.0.1:13000",
		ClusterURL: "http://kakt-local-gitea-default:3000",
		Username:   "kamarkat",
		Token:      "tok",
	}
	s := Spec{
		GitOrg:     "kamarkat",
		GitopsRepo: "acme-gitops-1",
	}
	if got := h.RepoURL(s); got != "http://kakt-local-gitea-default:3000/kamarkat/acme-gitops-1" {
		t.Fatalf("RepoURL = %q, want cluster URL", got)
	}
	if s2 := (Spec{
		GitOrg:         "kamarkat",
		GitopsRepo:     "acme-gitops-1",
		RepoHostURL:    "http://127.0.0.1:13000",
		RepoClusterURL: "http://kakt-local-gitea-default:3000",
	}); s2.repoURL() != "http://kakt-local-gitea-default:3000/kamarkat/acme-gitops-1" {
		t.Fatalf("Spec.repoURL() = %q", s2.repoURL())
	}
}

func TestGiteaHostLifecycle(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
	)
	boxYAML := base64.StdEncoding.EncodeToString([]byte("boxId: acme-123\n"))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path+" "+strings.TrimSpace(string(body)))
		mu.Unlock()

		if r.Header.Get("Authorization") != "token gitea-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/acme-gitops-1":
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/orgs/acme":
			http.NotFound(w, r)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/orgs/acme/repos":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/acme/acme-gitops-1/contents/registry/box.yaml":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64",
				"content":  boxYAML,
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/repos/acme/acme-gitops-1/actions/secrets/"):
			w.WriteHeader(http.StatusCreated)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	h := &GiteaHost{BaseURL: srv.URL, Username: "kamarkat", Token: "gitea-tok", HTTP: srv.Client()}
	s := Spec{TenantID: "acme", GitOrg: "acme", GitopsRepo: "acme-gitops-1", Private: true}

	existed, err := h.CreateRepo(ctx, s)
	if err != nil {
		t.Fatalf("CreateRepo: %v", err)
	}
	if existed {
		t.Fatal("expected existed=false on first creation")
	}

	boxID, err := h.RemoteBoxID(ctx, s)
	if err != nil || boxID != "acme-123" {
		t.Fatalf("RemoteBoxID = %q (err=%v), want acme-123", boxID, err)
	}

	sec := Secrets{
		GitopsToken:        "gitea-tok",
		EscrowURL:          "file:///tmp/escrow",
		EscrowClientID:     "local",
		EscrowClientSecret: "local",
		EscrowProjectID:    "acme-123",
	}
	if err := h.SetSecrets(ctx, s, sec); err != nil {
		t.Fatalf("SetSecrets: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(requests, "\n")
	for _, want := range []string{
		"POST /api/v1/orgs",
		"POST /api/v1/orgs/acme/repos",
		"PUT /api/v1/repos/acme/acme-gitops-1/actions/secrets/GITOPS_REPO_WRITE_TOKEN",
		"PUT /api/v1/repos/acme/acme-gitops-1/actions/secrets/ESCROW_PROVIDER_URL",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing request %q in:\n%s", want, joined)
		}
	}
}
