package tenant

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// RepoHost abstracts creating, reading, pushing to, and setting CI secrets on
// a box's GitOps repository host (GitHub for cloud boxes, Gitea for local mode).
type RepoHost interface {
	RepoURL(s Spec) string
	CreateRepo(ctx context.Context, s Spec) (existed bool, err error)
	RemoteHasCommits(ctx context.Context, s Spec) (bool, error)
	RemoteBoxID(ctx context.Context, s Spec) (string, error)
	Publish(ctx context.Context, dir string, s Spec) error
	SetSecrets(ctx context.Context, s Spec, sec Secrets) error
}

// GitHubHost implements RepoHost against GitHub using the existing code paths.
type GitHubHost struct {
	Cred Credential
}

func (g *GitHubHost) RepoURL(s Spec) string {
	return fmt.Sprintf("https://github.com/%s/%s", s.GitOrg, s.RepoName())
}

func (g *GitHubHost) CreateRepo(ctx context.Context, s Spec) (bool, error) {
	return CreateRepo(ctx, s, g.Cred)
}

func (g *GitHubHost) RemoteHasCommits(ctx context.Context, s Spec) (bool, error) {
	return RemoteHasCommits(ctx, s, g.Cred)
}

func (g *GitHubHost) RemoteBoxID(ctx context.Context, s Spec) (string, error) {
	return RemoteBoxID(ctx, s, g.Cred)
}

func (g *GitHubHost) Publish(ctx context.Context, dir string, s Spec) error {
	return Publish(ctx, dir, s, g.Cred)
}

func (g *GitHubHost) SetSecrets(ctx context.Context, s Spec, sec Secrets) error {
	return SetSecrets(ctx, s, sec)
}

// publishToRemote commits rendered box files in dir and pushes to authRemote,
// then rewrites `origin` to cleanRemote so credentials never remain in .git/config.
func publishToRemote(ctx context.Context, dir string, s Spec, authRemote, cleanRemote, secretToRedact string, checkScope bool) error {
	ls := exec.CommandContext(ctx, "git", "ls-remote", "--heads", authRemote)
	out, err := ls.CombinedOutput()
	if err != nil {
		return fmt.Errorf("git ls-remote: %w: %s", err,
			redactSecret(string(out), secretToRedact))
	}
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("%s/%s already has commits, so it is not rendered again",
			s.GitOrg, s.RepoName())
	}

	steps := [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "."},
		{"-c", "user.name=zero-ops", "-c", "user.email=platform@zero-ops.local",
			"commit", "-q", "-m", "Create box " + s.RepoName()},
		{"remote", "add", "origin", authRemote},
		{"push", "-q", "-u", "origin", "main"},
		{"remote", "set-url", "origin", cleanRemote},
	}
	for _, args := range steps {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		if stepOut, err := cmd.CombinedOutput(); err != nil {
			clean := redactSecret(string(stepOut), secretToRedact)
			if checkScope {
				if msg := workflowScopeRefusal(clean, s, dir); msg != "" {
					return fmt.Errorf("%s", msg)
				}
			}
			return fmt.Errorf("git %s: %w: %s", args[0], err, clean)
		}
	}
	return nil
}

func redactSecret(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "***")
}
