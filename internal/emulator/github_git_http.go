package emulator

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const preReceiveHookScript = `#!/bin/sh
RULES_FILE="$KAKT_GH_RULES_FILE"
ZERO_OID="0000000000000000000000000000000000000000"
while read oldrev newrev refname; do
  if [ "$newrev" != "$ZERO_OID" ] && [ "$KAKT_GH_WORKFLOWS_PERM" != "write" ]; then
    if [ "$oldrev" = "$ZERO_OID" ]; then
      changed_files=$(git ls-tree -r --name-only "$newrev" 2>/dev/null)
    else
      changed_files=$(git diff-tree --no-commit-id --name-only -r "$oldrev" "$newrev" 2>/dev/null)
    fi
    if printf '%s\n' "$changed_files" | grep -q '^\.github/workflows/'; then
      echo "remote: refusing to create or update workflow without 'workflows' permission" >&2
      exit 1
    fi
  fi
  if [ ! -f "$RULES_FILE" ]; then
    continue
  fi
  case "$refname" in
    refs/heads/*) branch="${refname#refs/heads/}" ;;
    *) continue ;;
  esac
  while IFS='|' read -r pattern allow_force allow_delete push_perm allowed_apps; do
    [ -z "$pattern" ] && continue
    case "$branch" in
      $pattern)
        if [ "$newrev" = "$ZERO_OID" ] && [ "$allow_delete" != "true" ]; then
          echo "remote: GH006: Protected branch update failed for $refname: deletion denied" >&2
          exit 1
        fi
        if [ "$oldrev" != "$ZERO_OID" ] && [ "$newrev" != "$ZERO_OID" ] && [ "$allow_force" != "true" ]; then
          if ! git merge-base --is-ancestor "$oldrev" "$newrev" >/dev/null 2>&1; then
            echo "remote: GH006: Protected branch update failed for $refname: non-fast-forward force-push denied" >&2
            exit 1
          fi
        fi
        if [ -n "$push_perm" ] && [ "$KAKT_GH_CONTENTS_PERM" != "$push_perm" ]; then
          echo "remote: GH006: Protected branch update failed for $refname: token lacks required permission ($push_perm)" >&2
          exit 1
        fi
        if [ -n "$allowed_apps" ]; then
          case ",$allowed_apps," in
            *,"$KAKT_GH_TOKEN_APP_ID",*) ;;
            *)
              echo "remote: GH006: Protected branch update failed for $refname: app $KAKT_GH_TOKEN_APP_ID is not allowed to push" >&2
              exit 1
              ;;
          esac
        fi
        ;;
    esac
  done < "$RULES_FILE"
done
exit 0
`

func ensureBareRepoHookAndRules(bareDir string, rules []GitHubBranchProtectionRule) error {
	if bareDir == "" {
		return nil
	}
	hooksDir := filepath.Join(bareDir, "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		return err
	}
	hookPath := filepath.Join(hooksDir, "pre-receive")
	if err := os.WriteFile(hookPath, []byte(preReceiveHookScript), 0o755); err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, r := range rules {
		pat := strings.TrimSpace(r.Pattern)
		if pat == "" {
			continue
		}
		var cleanApps []string
		for _, a := range r.AllowedApps {
			a = strings.TrimSpace(a)
			if a != "" {
				cleanApps = append(cleanApps, a)
			}
		}
		fmt.Fprintf(&buf, "%s|%t|%t|%s|%s\n", pat, r.AllowForcePush, r.AllowDeletion, strings.TrimSpace(r.PushPermissions), strings.Join(cleanApps, ","))
	}
	return os.WriteFile(filepath.Join(bareDir, "kakt-protected-branches.rules"), buf.Bytes(), 0o600)
}

func extractGitHTTPBasicToken(r *http.Request) string {
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if authz == "" {
		return ""
	}
	b64, ok := strings.CutPrefix(authz, "Basic ")
	if !ok {
		return ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return ""
	}
	user, pass, hasColon := strings.Cut(string(raw), ":")
	if !hasColon || user != "x-access-token" || pass == "" {
		return ""
	}
	return pass
}

func (g *GitHubServer) authorizeGitHTTPToken(r *http.Request, repo *ghRepository, write bool) (ghTokenRecord, bool) {
	tok := extractGitHTTPBasicToken(r)
	if tok == "" {
		return ghTokenRecord{}, false
	}
	reqClone := r.Clone(r.Context())
	reqClone.Header = r.Header.Clone()
	reqClone.Header.Set("Authorization", "Bearer "+tok)
	rec, ok := g.authorizeToken(reqClone, repo)
	if !ok {
		return rec, false
	}
	if write {
		perm := strings.ToLower(strings.TrimSpace(rec.Permissions["contents"]))
		if perm == "read" || perm == "none" {
			return rec, false
		}
	}
	return rec, true
}

func (g *GitHubServer) tokenContentsPerm(rec ghTokenRecord) string {
	if perm := strings.ToLower(strings.TrimSpace(rec.Permissions["contents"])); perm != "" {
		return perm
	}
	return "write"
}

func (g *GitHubServer) tokenWorkflowsPerm(rec ghTokenRecord) string {
	if len(rec.Permissions) == 0 {
		return "write"
	}
	return strings.ToLower(strings.TrimSpace(rec.Permissions["workflows"]))
}

func (g *GitHubServer) handleSmartGitHTTP(w http.ResponseWriter, r *http.Request) {
	owner := strings.TrimSpace(r.PathValue("owner"))
	rawRepo := strings.TrimSpace(r.PathValue("repo"))
	repoName := strings.TrimSuffix(rawRepo, ".git")
	repo, ok := g.lookupRepo(owner, repoName)
	if !ok || repo.BareDir == "" {
		http.NotFound(w, r)
		return
	}

	service := r.URL.Query().Get("service")
	isWrite := strings.HasSuffix(r.URL.Path, "/git-receive-pack") || service == "git-receive-pack"

	rec, authOK := g.authorizeGitHTTPToken(r, repo, isWrite)
	if !authOK {
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="Kamarkat GitHub"`)
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		http.Error(w, "Git over HTTPS requires Basic auth (x-access-token) with a valid token", http.StatusForbidden)
		return
	}

	g.mu.RLock()
	rules := append([]GitHubBranchProtectionRule(nil), repo.BranchRules...)
	bareDir := repo.BareDir
	g.mu.RUnlock()

	if err := ensureBareRepoHookAndRules(bareDir, rules); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	execOut, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		http.Error(w, "git --exec-path unavailable", http.StatusInternalServerError)
		return
	}
	backend := filepath.Join(strings.TrimSpace(string(execOut)), "git-http-backend")

	// Rewrite PATH_INFO so git-http-backend resolves /<owner>/<repo>.git/<suffix> relative to GIT_PROJECT_ROOT.
	repoRel := "/" + repo.FullName + ".git"
	suffix := "/info/refs"
	switch {
	case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		suffix = "/git-upload-pack"
	case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
		suffix = "/git-receive-pack"
	}

	// Ensure http.receivepack is enabled on the bare repository so receive-pack runs under CGI.
	_, _ = g.gitStdout(bareDir, "config", "http.receivepack", "true")

	rulesFile := filepath.Join(bareDir, "kakt-protected-branches.rules")
	h := &cgi.Handler{
		Path: backend,
		Dir:  filepath.Join(g.baseDir, "repos"),
		Env: []string{
			"GIT_PROJECT_ROOT=" + filepath.Join(g.baseDir, "repos"),
			"GIT_HTTP_EXPORT_ALL=1",
			"REMOTE_USER=x-access-token",
			"KAKT_GH_RULES_FILE=" + rulesFile,
			"KAKT_GH_CONTENTS_PERM=" + g.tokenContentsPerm(rec),
			"KAKT_GH_WORKFLOWS_PERM=" + g.tokenWorkflowsPerm(rec),
			"KAKT_GH_TOKEN_APP_ID=" + rec.AppID,
		},
	}
	cloned := r.Clone(r.Context())
	cloned.URL.Path = repoRel + suffix
	h.ServeHTTP(w, cloned)
}
