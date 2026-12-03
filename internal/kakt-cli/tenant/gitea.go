package tenant

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"sort"
	"strings"
	"time"
)

// GiteaHost implements RepoHost against a local Gitea instance (WP5).
type GiteaHost struct {
	// BaseURL is the host-reachable Gitea URL (e.g. http://127.0.0.1:3100).
	BaseURL string
	// ClusterURL is the in-cluster URL recorded in box.yaml / instanceRepoURL
	// when different from BaseURL (e.g. http://kakt-local-gitea-default:3000).
	ClusterURL string
	Username   string
	Token      string
	HTTP       *http.Client
}

func (g *GiteaHost) client() *http.Client {
	if g.HTTP != nil {
		return g.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (g *GiteaHost) base() string {
	return strings.TrimSuffix(strings.TrimSpace(g.BaseURL), "/")
}

func (g *GiteaHost) clusterBase() string {
	if strings.TrimSpace(g.ClusterURL) != "" {
		return strings.TrimSuffix(strings.TrimSpace(g.ClusterURL), "/")
	}
	return g.base()
}

// RepoURL returns the URL recorded in box.yaml and values.yaml (for ArgoCD).
func (g *GiteaHost) RepoURL(s Spec) string {
	return fmt.Sprintf("%s/%s/%s", g.clusterBase(), s.GitOrg, s.RepoName())
}

func (g *GiteaHost) authGitURL(s Spec) (string, error) {
	u, err := url.Parse(g.base())
	if err != nil {
		return "", fmt.Errorf("parse gitea base url %q: %w", g.BaseURL, err)
	}
	user := g.Username
	if user == "" {
		user = "kakt"
	}
	u.User = url.UserPassword(user, g.Token)
	u.Path = fmt.Sprintf("/%s/%s.git", s.GitOrg, s.RepoName())
	return u.String(), nil
}

func (g *GiteaHost) cleanGitURL(s Spec) string {
	return fmt.Sprintf("%s/%s/%s.git", g.base(), s.GitOrg, s.RepoName())
}

func (g *GiteaHost) doJSON(ctx context.Context, method, path string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.base()+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "token "+g.Token)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	return resp.StatusCode, data, err
}

func (g *GiteaHost) ensureOrg(ctx context.Context, org string) error {
	status, _, err := g.doJSON(ctx, http.MethodGet, "/api/v1/orgs/"+url.PathEscape(org), nil)
	if err != nil {
		return fmt.Errorf("check gitea org %s: %w", org, err)
	}
	if status == http.StatusOK {
		return nil
	}
	status, body, err := g.doJSON(ctx, http.MethodPost, "/api/v1/orgs", map[string]any{
		"username":   org,
		"visibility": "private",
	})
	if err != nil {
		return fmt.Errorf("create gitea org %s: %w", org, err)
	}
	if status == http.StatusCreated || status == http.StatusOK {
		return nil
	}
	return fmt.Errorf("create gitea org %s: HTTP %d: %s", org, status, strings.TrimSpace(string(body)))
}

func (g *GiteaHost) isCurrentUser(ctx context.Context, name string) bool {
	status, body, err := g.doJSON(ctx, http.MethodGet, "/api/v1/user", nil)
	if err != nil || status != http.StatusOK {
		return false
	}
	var u struct {
		Username string `json:"username"`
		Login    string `json:"login"`
	}
	if err := json.Unmarshal(body, &u); err != nil {
		return false
	}
	return u.Username == name || u.Login == name
}

// CreateRepo creates the organization (if needed) and <org>/<repo> in Gitea.
func (g *GiteaHost) CreateRepo(ctx context.Context, s Spec) (bool, error) {
	repoPath := fmt.Sprintf("/api/v1/repos/%s/%s", url.PathEscape(s.GitOrg), url.PathEscape(s.RepoName()))
	status, _, err := g.doJSON(ctx, http.MethodGet, repoPath, nil)
	if err != nil {
		return false, fmt.Errorf("check gitea repo %s/%s: %w", s.GitOrg, s.RepoName(), err)
	}
	if status == http.StatusOK {
		return true, nil
	}

	if err := g.ensureOrg(ctx, s.GitOrg); err != nil {
		// If the target name belongs to the authenticated user rather than a
		// Gitea organization, create directly under `/api/v1/user/repos`.
		if g.isCurrentUser(ctx, s.GitOrg) {
			status, body, uerr := g.doJSON(ctx, http.MethodPost, "/api/v1/user/repos", map[string]any{
				"name":        s.RepoName(),
				"private":     s.Private,
				"description": fmt.Sprintf("Infrastructure for the %s box, maintained by proposal", s.TenantID),
				"auto_init":   false,
			})
			if uerr != nil {
				return false, fmt.Errorf("create gitea user repo %s/%s: %w", s.GitOrg, s.RepoName(), uerr)
			}
			if status >= 200 && status < 300 {
				return false, nil
			}
			if status == http.StatusConflict {
				return true, nil
			}
			return false, fmt.Errorf("create gitea user repo %s/%s: HTTP %d: %s",
				s.GitOrg, s.RepoName(), status, strings.TrimSpace(string(body)))
		}
		return false, err
	}

	createPath := fmt.Sprintf("/api/v1/orgs/%s/repos", url.PathEscape(s.GitOrg))
	status, body, err := g.doJSON(ctx, http.MethodPost, createPath, map[string]any{
		"name":        s.RepoName(),
		"private":     s.Private,
		"description": fmt.Sprintf("Infrastructure for the %s box, maintained by proposal", s.TenantID),
		"auto_init":   false,
	})
	if err != nil {
		return false, fmt.Errorf("create gitea repo %s/%s: %w", s.GitOrg, s.RepoName(), err)
	}
	if status >= 200 && status < 300 {
		return false, nil
	}
	if status == http.StatusConflict {
		return true, nil
	}
	return false, fmt.Errorf("create gitea repo %s/%s: HTTP %d: %s",
		s.GitOrg, s.RepoName(), status, strings.TrimSpace(string(body)))
}

// RemoteHasCommits reports whether the Gitea repository already has branches.
func (g *GiteaHost) RemoteHasCommits(ctx context.Context, s Spec) (bool, error) {
	remote, err := g.authGitURL(s)
	if err != nil {
		return false, err
	}
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", remote).CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("git ls-remote: %w: %s", err, redactSecret(string(out), g.Token))
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// RemoteBoxID reads registry/box.yaml from Gitea and returns its declared boxId.
func (g *GiteaHost) RemoteBoxID(ctx context.Context, s Spec) (string, error) {
	p := fmt.Sprintf("/api/v1/repos/%s/%s/contents/%s/%s",
		url.PathEscape(s.GitOrg), url.PathEscape(s.RepoName()), RegistryDir, BoxDeclFile)
	status, body, err := g.doJSON(ctx, http.MethodGet, p, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return "", nil
	}
	if status != http.StatusOK {
		return "", fmt.Errorf("read %s/%s from gitea %s/%s: HTTP %d",
			RegistryDir, BoxDeclFile, s.GitOrg, s.RepoName(), status)
	}
	var payload struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", fmt.Errorf("decode gitea contents response: %w", err)
	}
	raw := []byte(payload.Content)
	if payload.Encoding == "base64" || payload.Encoding == "" {
		decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(payload.Content, "\n", ""))
		if err == nil {
			raw = decoded
		}
	}
	m := boxIDLine.FindSubmatch(raw)
	if m == nil {
		return "", nil
	}
	return string(m[1]), nil
}

// Publish commits the rendered box into dir and pushes main to Gitea.
func (g *GiteaHost) Publish(ctx context.Context, dir string, s Spec) error {
	authRemote, err := g.authGitURL(s)
	if err != nil {
		return err
	}
	return publishToRemote(ctx, dir, s, authRemote, g.cleanGitURL(s), g.Token, false)
}

// SetSecrets writes the Actions/bootstrap secrets on the Gitea repository.
func (g *GiteaHost) SetSecrets(ctx context.Context, s Spec, sec Secrets) error {
	values := map[string]string{
		"GITOPS_REPO_WRITE_TOKEN": sec.GitopsToken,
	}
	if sec.hasEscrow() {
		values["ESCROW_PROVIDER_URL"] = strings.TrimSpace(sec.EscrowURL)
		values["ESCROW_PROVIDER_CLIENT_ID"] = strings.TrimSpace(sec.EscrowClientID)
		values["ESCROW_PROVIDER_CLIENT_SECRET"] = strings.TrimSpace(sec.EscrowClientSecret)
		values["ESCROW_PROVIDER_PROJECT_ID"] = strings.TrimSpace(sec.EscrowProjectID)
	}
	names := make([]string, 0, len(values))
	for k := range values {
		names = append(names, k)
	}
	sort.Strings(names)

	for _, name := range names {
		p := fmt.Sprintf("/api/v1/repos/%s/%s/actions/secrets/%s",
			url.PathEscape(s.GitOrg), url.PathEscape(s.RepoName()), url.PathEscape(name))
		status, body, err := g.doJSON(ctx, http.MethodPut, p, map[string]string{"data": values[name]})
		if err != nil {
			return fmt.Errorf("set gitea secret %s: %w", name, err)
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("set gitea secret %s: HTTP %d: %s", name, status, strings.TrimSpace(string(body)))
		}
	}
	return nil
}
