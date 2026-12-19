package emulator

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

type ghDeclaredTokenSpec struct {
	Name           string
	AppID          string
	InstallationID int64
	Repositories   []string
	Permissions    map[string]string
	SecretName     string
	SecretKey      string
	TTL            time.Duration
}

type ghActiveToken struct {
	Spec      ghDeclaredTokenSpec
	Token     string
	ExpiresAt time.Time
	FilePath  string
}

func resolveExtraGitHubApps(apps []GitHubAppConfig, resolve func(string) (string, error)) (map[string]*ghExtraApp, error) {
	out := make(map[string]*ghExtraApp, len(apps))
	for i, a := range apps {
		aid := strings.TrimSpace(a.AppID)
		if aid == "" {
			continue
		}
		var pub *rsa.PublicKey
		if a.PrivateKey != "" {
			pemText, err := resolve(a.PrivateKey)
			if err != nil {
				return nil, fmt.Errorf("github.apps[%d].privateKey: %w", i, err)
			}
			if strings.TrimSpace(pemText) != "" {
				pub, err = parseRSAPublicFromPrivatePEM(pemText)
				if err != nil {
					return nil, fmt.Errorf("parsing github.apps[%d].privateKey: %w", i, err)
				}
			}
		}
		slug := strings.TrimSpace(a.Slug)
		if slug == "" {
			slug = "kakt-app-" + aid
		}
		out[aid] = &ghExtraApp{AppID: aid, Slug: slug, PubKey: pub}
	}
	return out, nil
}

// matchBranchRulePattern mirrors POSIX sh case pattern matching for '*' and '?'
// globs (including across '/') so Go REST checks match the Git pre-receive hook.
func matchBranchRulePattern(pattern, branch string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return false
	}
	pi, bi := 0, 0
	starIdx, matchIdx := -1, 0
	for bi < len(branch) {
		if pi < len(pattern) && (pattern[pi] == '?' || pattern[pi] == branch[bi]) {
			pi++
			bi++
			continue
		}
		if pi < len(pattern) && pattern[pi] == '*' {
			starIdx = pi
			matchIdx = bi
			pi++
			continue
		}
		if starIdx != -1 {
			pi = starIdx + 1
			matchIdx++
			bi = matchIdx
			continue
		}
		return false
	}
	for pi < len(pattern) && pattern[pi] == '*' {
		pi++
	}
	return pi == len(pattern)
}

func (g *GitHubServer) authorizeBranchWrite(repo *ghRepository, rec ghTokenRecord, branch string, isForce, isDelete bool) (bool, int, string) {
	if repo == nil {
		return true, http.StatusOK, ""
	}
	perm := g.tokenContentsPerm(rec)
	if perm == "read" || perm == "none" {
		return false, http.StatusForbidden, "Resource not accessible by integration"
	}
	g.mu.RLock()
	rules := append([]GitHubBranchProtectionRule(nil), repo.BranchRules...)
	g.mu.RUnlock()
	for _, rule := range rules {
		if !matchBranchRulePattern(rule.Pattern, branch) {
			continue
		}
		if isDelete && !rule.AllowDeletion {
			return false, http.StatusUnprocessableEntity, fmt.Sprintf("Protected branch update failed for %s: deletion denied", branch)
		}
		if isForce && !rule.AllowForcePush {
			return false, http.StatusUnprocessableEntity, fmt.Sprintf("Protected branch update failed for %s: non-fast-forward force-push denied", branch)
		}
		if pp := strings.TrimSpace(rule.PushPermissions); pp != "" && perm != pp {
			return false, http.StatusForbidden, fmt.Sprintf("Protected branch update failed for %s: token lacks required permission (%s)", branch, pp)
		}
		if len(rule.AllowedApps) > 0 {
			allowed := false
			for _, a := range rule.AllowedApps {
				if strings.TrimSpace(a) == rec.AppID {
					allowed = true
					break
				}
			}
			if !allowed {
				return false, http.StatusForbidden, fmt.Sprintf("Protected branch update failed for %s: app %s is not allowed to push", branch, rec.AppID)
			}
		}
	}
	return true, http.StatusOK, ""
}

func (g *GitHubServer) initDeclaredTokensLocked(cfg Config) error {
	specs := make([]ghDeclaredTokenSpec, 0, len(cfg.GitHub.Tokens))
	tokensDir := filepath.Join(g.baseDir, "tokens")
	if len(cfg.GitHub.Tokens) > 0 {
		if err := os.MkdirAll(tokensDir, 0o700); err != nil {
			return fmt.Errorf("creating github tokens dir: %w", err)
		}
	}

	nextActive := make(map[string]*ghActiveToken, len(cfg.GitHub.Tokens))
	nextFiles := make(map[string]string, len(cfg.GitHub.Tokens))

	for _, t := range cfg.GitHub.Tokens {
		name := strings.TrimSpace(t.Name)
		appID := strings.TrimSpace(t.AppID)
		if appID == "" {
			appID = g.appID
		}
		instID, repoIDs, scoped, err := g.resolveDeclaredTokenTargetLocked(t, appID)
		if err != nil {
			return fmt.Errorf("github.tokens[%s]: %w", name, err)
		}
		ttl := g.defaultTokenTTL
		if t.TTLSeconds > 0 {
			ttl = time.Duration(t.TTLSeconds) * time.Second
		}
		if ttl <= 0 {
			ttl = time.Hour
		}
		var perms map[string]string
		if len(t.Permissions) > 0 {
			perms = make(map[string]string, len(t.Permissions))
			for k, v := range t.Permissions {
				perms[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.TrimSpace(v))
			}
		}
		spec := ghDeclaredTokenSpec{
			Name:           name,
			AppID:          appID,
			InstallationID: instID,
			Repositories:   append([]string(nil), t.Repositories...),
			Permissions:    perms,
			SecretName:     strings.TrimSpace(t.SecretName),
			SecretKey:      strings.TrimSpace(t.SecretKey),
			TTL:            ttl,
		}
		specs = append(specs, spec)

		filePath := filepath.Join(tokensDir, name+".token")
		var tok string
		var expAt time.Time
		if existing := g.activeTokens[name]; existing != nil && declaredTokenReusable(existing, spec) {
			tok = existing.Token
			expAt = existing.ExpiresAt
		} else {
			tok, expAt = g.mintInstallationTokenLocked(instID, appID, scoped, repoIDs, perms, ttl)
		}
		if err := writeTokenFileAtomic(filePath, tok); err != nil {
			return fmt.Errorf("writing github token file for %q: %w", name, err)
		}
		nextActive[name] = &ghActiveToken{
			Spec:      spec,
			Token:     tok,
			ExpiresAt: expAt,
			FilePath:  filePath,
		}
		nextFiles[name] = filePath
	}

	g.tokenSpecs = specs
	g.activeTokens = nextActive
	g.tokenFiles = nextFiles
	return nil
}

func declaredTokenReusable(existing *ghActiveToken, spec ghDeclaredTokenSpec) bool {
	if existing == nil || existing.Token == "" {
		return false
	}
	if time.Until(existing.ExpiresAt) <= tokenLeadDuration(spec.TTL) {
		return false
	}
	if existing.Spec.AppID != spec.AppID || existing.Spec.InstallationID != spec.InstallationID || existing.Spec.TTL != spec.TTL {
		return false
	}
	if len(existing.Spec.Repositories) != len(spec.Repositories) {
		return false
	}
	for i := range spec.Repositories {
		if existing.Spec.Repositories[i] != spec.Repositories[i] {
			return false
		}
	}
	if len(existing.Spec.Permissions) != len(spec.Permissions) {
		return false
	}
	for k, v := range spec.Permissions {
		if existing.Spec.Permissions[k] != v {
			return false
		}
	}
	return true
}

func (g *GitHubServer) resolveDeclaredTokenTargetLocked(t GitHubTokenBindingConfig, appID string) (int64, []int64, bool, error) {
	instID := t.InstallationID
	var inst *ghInstallation
	if instID > 0 {
		inst = g.installations[instID]
		if inst == nil {
			return 0, nil, false, fmt.Errorf("installationId %d is not declared", instID)
		}
	}

	var repoIDs []int64
	if len(t.Repositories) > 0 {
		for _, rName := range t.Repositories {
			key := strings.ToLower(strings.TrimSpace(rName))
			if !strings.Contains(key, "/") {
				if inst == nil && len(g.installations) == 1 {
					for _, only := range g.installations {
						inst = only
						instID = only.ID
					}
				}
				if inst == nil {
					return 0, nil, false, fmt.Errorf("repository %q must be owner/repo when installationId is omitted", rName)
				}
				key = strings.ToLower(inst.Login + "/" + strings.TrimSpace(rName))
			}
			rp := g.repos[key]
			if rp == nil {
				return 0, nil, false, fmt.Errorf("repository %q is not declared", rName)
			}
			if instID == 0 {
				instID = rp.InstallationID
				inst = g.installations[instID]
			} else if rp.InstallationID != instID {
				return 0, nil, false, fmt.Errorf("repository %q belongs to installation %d, not %d", rName, rp.InstallationID, instID)
			}
			if !g.isRepoAllowedForAppLocked(appID, rp) {
				return 0, nil, false, fmt.Errorf("app %q does not have access to repository %q", appID, rp.FullName)
			}
			repoIDs = append(repoIDs, rp.ID)
		}
		return instID, repoIDs, true, nil
	}

	if instID == 0 {
		if len(g.installations) == 1 {
			for id := range g.installations {
				instID = id
			}
		} else {
			ids := make([]int64, 0, len(g.installations))
			for id := range g.installations {
				ids = append(ids, id)
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			if len(ids) == 0 {
				return 0, nil, false, fmt.Errorf("no github installation exists")
			}
			return 0, nil, false, fmt.Errorf("installationId is required when multiple installations (%v) exist", ids)
		}
	}
	return instID, nil, false, nil
}

// reapplyActiveTokensLocked keeps currently distributed token values valid in memory
// and persisted state after a state snapshot restore.
func (g *GitHubServer) reapplyActiveTokensLocked() {
	for _, active := range g.activeTokens {
		if active == nil || active.Token == "" {
			continue
		}
		var repoIDs []int64
		scoped := false
		if _, ids, isScoped, err := g.resolveDeclaredTokenTargetLocked(GitHubTokenBindingConfig{
			Name:           active.Spec.Name,
			AppID:          active.Spec.AppID,
			InstallationID: active.Spec.InstallationID,
			Repositories:   active.Spec.Repositories,
			Permissions:    active.Spec.Permissions,
		}, active.Spec.AppID); err == nil {
			repoIDs = ids
			scoped = isScoped
		}
		g.tokens[active.Token] = ghTokenRecord{
			InstallationID: active.Spec.InstallationID,
			AppID:          active.Spec.AppID,
			Scoped:         scoped,
			RepoIDs:        repoIDs,
			Permissions:    active.Spec.Permissions,
			ExpiresAt:      active.ExpiresAt,
		}
	}
}

// DeclaredTokenFiles returns the deterministic 0600 file paths for all tokens
// declared in cfg.GitHub.Tokens without waiting for reconciliation.
func (g *GitHubServer) DeclaredTokenFiles(cfg Config) map[string]string {
	if g == nil || len(cfg.GitHub.Tokens) == 0 {
		return nil
	}
	out := make(map[string]string, len(cfg.GitHub.Tokens))
	tokensDir := filepath.Join(g.baseDir, "tokens")
	for _, t := range cfg.GitHub.Tokens {
		name := strings.TrimSpace(t.Name)
		if name != "" {
			out[name] = filepath.Join(tokensDir, name+".token")
		}
	}
	return out
}

// TokenFiles returns a copy of declared GitHub token file paths keyed by token name.
func (g *GitHubServer) TokenFiles() map[string]string {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if len(g.tokenFiles) == 0 {
		return nil
	}
	out := make(map[string]string, len(g.tokenFiles))
	for k, v := range g.tokenFiles {
		out[k] = v
	}
	return out
}

// StopTokenRenewers cancels all background GitHub token renewal goroutines and waits for exit.
func (g *GitHubServer) StopTokenRenewers() {
	if g == nil {
		return
	}
	g.tokenMu.Lock()
	cancel := g.tokenCancel
	g.tokenCancel = nil
	g.tokenMu.Unlock()
	if cancel != nil {
		cancel()
	}
	g.tokenWG.Wait()
}

// StartTokenRenewers syncs all declared GitHub tokens into Kubernetes Secrets (if
// configured) and starts wall-clock-aware background renewers that rotate both the
// 0600 token files and Kubernetes Secrets before expires_at.
func (g *GitHubServer) StartTokenRenewers(ctx context.Context, clientset kubernetes.Interface, cfg Config) error {
	if g == nil {
		return nil
	}
	g.StopTokenRenewers()

	g.mu.RLock()
	snapshot := make([]*ghActiveToken, 0, len(g.activeTokens))
	for _, spec := range g.tokenSpecs {
		if active := g.activeTokens[spec.Name]; active != nil {
			cp := *active
			snapshot = append(snapshot, &cp)
		}
	}
	g.mu.RUnlock()
	if len(snapshot) == 0 {
		return nil
	}

	ns := strings.TrimSpace(cfg.Namespace)
	for _, active := range snapshot {
		if active.Spec.SecretName == "" || active.Spec.SecretKey == "" || clientset == nil {
			continue
		}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := g.upsertTokenSecret(reqCtx, clientset, ns, active.Spec.SecretName, active.Spec.SecretKey, active.Token)
		cancel()
		if err != nil {
			return fmt.Errorf("syncing github token secret %s/%s (%s): %w", ns, active.Spec.SecretName, active.Spec.Name, err)
		}
	}

	rctx, rcancel := context.WithCancel(ctx)
	g.tokenMu.Lock()
	g.tokenCancel = rcancel
	g.tokenMu.Unlock()

	for _, active := range snapshot {
		item := active
		g.tokenWG.Add(1)
		go func() {
			defer g.tokenWG.Done()
			g.runTokenRenewerLoop(rctx, clientset, ns, item)
		}()
	}
	return nil
}

func tokenLeadDuration(ttl time.Duration) time.Duration {
	const minGatewayLead = 5 * time.Minute
	if ttl <= 0 {
		return 10 * time.Minute
	}
	if ttl > minGatewayLead {
		lead := ttl / 3
		if lead > 10*time.Minute {
			lead = 10 * time.Minute
		}
		if lead < minGatewayLead {
			lead = minGatewayLead
		}
		return lead
	}
	lead := ttl / 2
	if lead < 50*time.Millisecond {
		lead = 50 * time.Millisecond
	}
	return lead
}

func (g *GitHubServer) runTokenRenewerLoop(ctx context.Context, clientset kubernetes.Interface, ns string, initial *ghActiveToken) {
	spec := initial.Spec
	expiresAt := initial.ExpiresAt
	filePath := initial.FilePath
	step := g.tokenWakeCheckStep
	if step <= 0 {
		step = 5 * time.Second
	}
	lead := tokenLeadDuration(spec.TTL)

	failed := false
	for {
		var deadline time.Time
		if failed {
			retry := spec.TTL / 8
			if retry > 15*time.Second {
				retry = 15 * time.Second
			}
			if retry < 200*time.Millisecond {
				retry = 200 * time.Millisecond
			}
			deadline = time.Now().Add(retry)
		} else {
			deadline = expiresAt.Add(-lead)
		}
		if !sleepUntilWallClock(ctx, nil, deadline, step) {
			return
		}

		newTok, newExp, err := g.rotateDeclaredToken(spec, filePath)
		if err != nil {
			g.recordGitHubTokenFailure(ns, spec, err)
			failed = true
			continue
		}
		if spec.SecretName != "" && spec.SecretKey != "" && clientset != nil {
			reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			err = g.upsertTokenSecret(reqCtx, clientset, ns, spec.SecretName, spec.SecretKey, newTok)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				g.recordGitHubTokenFailure(ns, spec, err)
				failed = true
				continue
			}
		}
		failed = false
		prevExpiresAt := expiresAt
		expiresAt = newExp
		if g.events != nil {
			leadRemaining := time.Until(prevExpiresAt).Round(time.Second)
			g.events.Record(EventRecord{
				Kind:      "github_token_renewed",
				Namespace: ns,
				Target:    spec.Name,
				Message:   fmt.Sprintf("renewed github installation token %q (appId=%s expiresAt=%s prevExpiresAt=%s lead=%s)", spec.Name, spec.AppID, expiresAt.UTC().Format(time.RFC3339), prevExpiresAt.UTC().Format(time.RFC3339), leadRemaining),
			})
		}
	}
}

func (g *GitHubServer) rotateDeclaredToken(spec ghDeclaredTokenSpec, filePath string) (string, time.Time, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	instID, repoIDs, scoped, err := g.resolveDeclaredTokenTargetLocked(GitHubTokenBindingConfig{
		Name:           spec.Name,
		AppID:          spec.AppID,
		InstallationID: spec.InstallationID,
		Repositories:   spec.Repositories,
		Permissions:    spec.Permissions,
	}, spec.AppID)
	if err != nil {
		return "", time.Time{}, err
	}
	tok, expAt := g.mintInstallationTokenLocked(instID, spec.AppID, scoped, repoIDs, spec.Permissions, spec.TTL)
	if err := writeTokenFileAtomic(filePath, tok); err != nil {
		delete(g.tokens, tok)
		return "", time.Time{}, err
	}
	g.activeTokens[spec.Name] = &ghActiveToken{
		Spec:      spec,
		Token:     tok,
		ExpiresAt: expAt,
		FilePath:  filePath,
	}
	_ = g.saveStateLocked()
	return tok, expAt, nil
}

func (g *GitHubServer) recordGitHubTokenFailure(ns string, spec ghDeclaredTokenSpec, err error) {
	if g.events == nil || err == nil {
		return
	}
	g.events.Record(EventRecord{
		Kind:      "github_token_renewal_failed",
		Namespace: ns,
		Target:    spec.Name,
		Message:   fmt.Sprintf("github installation token renewal failed for %q (appId=%s): %v", spec.Name, spec.AppID, err),
	})
}

func (g *GitHubServer) upsertTokenSecret(ctx context.Context, clientset kubernetes.Interface, ns, secretName, secretKey, tok string) error {
	if ns == "" {
		ns = "default"
	}
	g.secretMu.Lock()
	defer g.secretMu.Unlock()

	basicVal := []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))
	existing, err := clientset.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
	if err == nil {
		cp := existing.DeepCopy()
		if cp.Data == nil {
			cp.Data = map[string][]byte{}
		}
		cp.Data["basic"] = basicVal
		cp.Data[secretKey] = []byte(tok)
		_, updErr := clientset.CoreV1().Secrets(ns).Update(ctx, cp, metav1.UpdateOptions{})
		return updErr
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: ns,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"basic":   basicVal,
			secretKey: []byte(tok),
		},
	}
	_, createErr := clientset.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{})
	return createErr
}

func writeTokenFileAtomic(path, tok string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_, writeErr := tmp.WriteString(tok)
	chmodErr := tmp.Chmod(0o600)
	closeErr := tmp.Close()
	if writeErr != nil || chmodErr != nil || closeErr != nil {
		_ = os.Remove(tmpPath)
		if writeErr != nil {
			return writeErr
		}
		if chmodErr != nil {
			return chmodErr
		}
		return closeErr
	}
	return os.Rename(tmpPath, path)
}
