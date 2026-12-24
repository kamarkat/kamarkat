package emulator

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// giteaAdmin is the account the emulator administers Gitea with. People sign in to
// the web pages with it too; its password is in GiteaServer.AdminFile.
const giteaAdmin = "kakt-admin"

// giteaTokenPrefix marks the access tokens the emulator owns.
const giteaTokenPrefix = "kakt-emu-"

// GiteaConfig declares what the supervised Gitea of capabilities.gitea holds. Declared
// accounts, organisations and repositories are created when absent, and never deleted.
type GiteaConfig struct {
	Users           []GiteaUserConfig  `yaml:"users,omitempty" json:"users,omitempty"`
	Orgs            []GiteaOrgConfig   `yaml:"orgs,omitempty" json:"orgs,omitempty"`
	Repositories    []GiteaRepoConfig  `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Tokens          []GiteaTokenConfig `yaml:"tokens,omitempty" json:"tokens,omitempty"`
	OfflineCacheDir string             `yaml:"offlineCacheDir,omitempty" json:"offlineCacheDir,omitempty"`
	ArtifactMirrors map[string]string  `yaml:"artifactMirrors,omitempty" json:"artifactMirrors,omitempty"`
}

// GiteaUserConfig declares an account that apps act as, through a declared token.
type GiteaUserConfig struct {
	Name string `yaml:"name" json:"name"`
}

// GiteaOrgConfig declares a private organisation and the declared users that own it.
type GiteaOrgConfig struct {
	Name   string   `yaml:"name" json:"name"`
	Owners []string `yaml:"owners,omitempty" json:"owners,omitempty"`
}

// GiteaRepoConfig declares a private repository. A new one is seeded with ref of the
// local Git repository sourceRepo, when given.
type GiteaRepoConfig struct {
	Owner         string `yaml:"owner" json:"owner"`
	Repo          string `yaml:"repo" json:"repo"`
	DefaultBranch string `yaml:"defaultBranch" json:"defaultBranch"`
	SourceRepo    string `yaml:"sourceRepo,omitempty" json:"sourceRepo,omitempty"`
	Ref           string `yaml:"ref,omitempty" json:"ref,omitempty"`
}

// GiteaTokenConfig declares a user's access token, written to a 0600 file
// (KAKT_GITEA_TOKEN_<NAME>_FILE) and, when named, to a Secret of the instance namespace.
type GiteaTokenConfig struct {
	Name       string   `yaml:"name" json:"name"`
	User       string   `yaml:"user" json:"user"`
	Scopes     []string `yaml:"scopes" json:"scopes"`
	SecretName string   `yaml:"secretName,omitempty" json:"secretName,omitempty"`
	SecretKey  string   `yaml:"secretKey,omitempty" json:"secretKey,omitempty"`
}

var giteaNamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?$`)

func validateGiteaConfig(cfg Config) error {
	if !cfg.Capabilities.Gitea {
		return nil
	}
	if cfg.EffectiveSubstrate() == SubstrateK3s {
		return errors.New("capabilities.gitea is not available on substrate k3s yet")
	}
	g := cfg.Gitea
	name := func(field, v string) error {
		if !giteaNamePattern.MatchString(v) {
			return fmt.Errorf("%s %q is not a valid Gitea name", field, v)
		}
		return nil
	}
	users, owners := map[string]bool{}, map[string]bool{}
	for i, u := range g.Users {
		if err := name(fmt.Sprintf("gitea.users[%d].name", i), u.Name); err != nil {
			return err
		}
		if k := strings.ToLower(u.Name); owners[k] || k == giteaAdmin {
			return fmt.Errorf("gitea.users[%d].name %q is already taken", i, u.Name)
		}
		users[u.Name], owners[strings.ToLower(u.Name)] = true, true
	}
	for i, o := range g.Orgs {
		if err := name(fmt.Sprintf("gitea.orgs[%d].name", i), o.Name); err != nil {
			return err
		}
		if k := strings.ToLower(o.Name); owners[k] || k == giteaAdmin {
			return fmt.Errorf("gitea.orgs[%d].name %q is already taken", i, o.Name)
		}
		owners[strings.ToLower(o.Name)] = true
		for _, u := range o.Owners {
			if !users[u] {
				return fmt.Errorf("gitea.orgs[%d].owners: %q is not in gitea.users[]", i, u)
			}
		}
	}
	repos := map[string]bool{}
	for i, r := range g.Repositories {
		if !owners[strings.ToLower(r.Owner)] {
			return fmt.Errorf("gitea.repositories[%d].owner %q is not in gitea.users[] or gitea.orgs[]", i, r.Owner)
		}
		if err := name(fmt.Sprintf("gitea.repositories[%d].repo", i), r.Repo); err != nil {
			return err
		}
		if r.DefaultBranch == "" {
			return fmt.Errorf("gitea.repositories[%d].defaultBranch is required", i)
		}
		if (r.SourceRepo == "") != (r.Ref == "") {
			return fmt.Errorf("gitea.repositories[%d]: sourceRepo and ref go together", i)
		}
		k := strings.ToLower(r.Owner + "/" + r.Repo)
		if repos[k] {
			return fmt.Errorf("gitea.repositories[%d]: %s/%s is declared twice", i, r.Owner, r.Repo)
		}
		repos[k] = true
	}
	tokens := map[string]bool{}
	for i, t := range g.Tokens {
		if !dbKeyPattern.MatchString(t.Name) {
			return fmt.Errorf("gitea.tokens[%d].name %q must be lowercase letters, digits and dashes", i, t.Name)
		}
		if tokens[t.Name] {
			return fmt.Errorf("gitea.tokens[%d].name %q is declared twice", i, t.Name)
		}
		tokens[t.Name] = true
		if !users[t.User] {
			return fmt.Errorf("gitea.tokens[%d].user %q is not in gitea.users[]", i, t.User)
		}
		if len(t.Scopes) == 0 {
			return fmt.Errorf("gitea.tokens[%d].scopes is required", i)
		}
		if (t.SecretName == "") != (t.SecretKey == "") {
			return fmt.Errorf("gitea.tokens[%d]: secretName and secretKey go together", i)
		}
	}
	return nil
}

// GiteaTokenBindingName returns the exported binding of a declared gitea.tokens[] entry,
// e.g. "sdk" -> "KAKT_GITEA_TOKEN_SDK_FILE".
func GiteaTokenBindingName(name string) string {
	return "KAKT_GITEA_TOKEN_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_")) + "_FILE"
}

// GiteaServer supervises a real Gitea with a SQLite database, all of it under root.
type GiteaServer struct {
	URL       string
	Port      int
	AdminFile string

	bin, root, logPath, caPath string
	client                     *http.Client
	password                   string

	mu   sync.Mutex // guards proc
	proc *supervisedProc
}

// StartGitea starts the cached Gitea on a loopback port and signs in as its administrator.
func StartGitea(ctx context.Context, cfg Config, pki *LocalPKI, stateDir string, preferredPort int, usedPorts map[int]bool) (*GiteaServer, error) {
	bin, err := ResolveCachedGitea(cfg.Gitea)
	if err != nil {
		return nil, err
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("capabilities.gitea requires git on PATH: %w", err)
	}
	port, err := FindAvailablePort(preferredPort, usedPorts, os.Stderr)
	if err != nil {
		return nil, err
	}
	usedPorts[port] = true
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pki.CACertPEM)
	root := filepath.Join(stateDir, "gitea")
	g := &GiteaServer{
		// The leaf certificate names localhost.
		URL:       fmt.Sprintf("https://localhost:%d", port),
		Port:      port,
		AdminFile: filepath.Join(root, "secrets", "admin"),
		bin:       bin,
		root:      root,
		logPath:   filepath.Join(stateDir, "logs", "gitea.log"),
		caPath:    pki.CACertPath,
		client: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		}},
	}
	for _, d := range []string{"conf", "data", "home", "secrets"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(g.logPath), 0o755); err != nil {
		return nil, err
	}
	if err := g.writeConfig(ctx, pki); err != nil {
		return nil, err
	}
	if err := g.start(ctx); err != nil {
		g.Stop()
		return nil, err
	}
	return g, nil
}

func (g *GiteaServer) writeConfig(ctx context.Context, pki *LocalPKI) error {
	data := filepath.Join(g.root, "data")
	// The database encrypts values with the secret key, so it is kept with the data.
	secretKey := filepath.Join(data, "secret-key")
	internalToken := filepath.Join(g.root, "secrets", "internal-token")
	for path, kind := range map[string]string{secretKey: "SECRET_KEY", internalToken: "INTERNAL_TOKEN"} {
		if _, err := os.Stat(path); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		v, err := g.cli(ctx, "generate", "secret", kind)
		if err != nil {
			return err
		}
		if err := writeTokenFileAtomic(path, v); err != nil {
			return err
		}
	}
	ini := fmt.Sprintf(`APP_NAME = Gitea
RUN_MODE = prod
WORK_PATH = %[1]s

[server]
PROTOCOL = https
HTTP_ADDR = 127.0.0.1
HTTP_PORT = %[3]d
ROOT_URL = %[4]s/
CERT_FILE = %[5]s
KEY_FILE = %[6]s
APP_DATA_PATH = %[2]s
DISABLE_SSH = true
SSH_CREATE_AUTHORIZED_KEYS_FILE = false
OFFLINE_MODE = true

[database]
DB_TYPE = sqlite3
PATH = %[2]s/gitea.db
SQLITE_JOURNAL_MODE = WAL

[repository]
ROOT = %[2]s/repositories

[security]
INSTALL_LOCK = true
SECRET_KEY_URI = file:%[7]s
INTERNAL_TOKEN_URI = file:%[8]s

[service]
DISABLE_REGISTRATION = true
REQUIRE_SIGNIN_VIEW = true

[webhook]
ALLOWED_HOST_LIST = loopback

[actions]
ENABLED = false

[cron.update_checker]
ENABLED = false

[log]
MODE = console
LEVEL = Warn
`, g.root, data, g.Port, g.URL, pki.ServerCertPath, pki.ServerKeyPath, secretKey, internalToken)
	return os.WriteFile(g.confPath(), []byte(ini), 0o600)
}

func (g *GiteaServer) confPath() string { return filepath.Join(g.root, "conf", "app.ini") }

// command runs Gitea with only what it needs of the host's environment. HOME is its own:
// Gitea writes to ~/.ssh and ~/.gitconfig.
func (g *GiteaServer) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, g.bin, append([]string{"--config", g.confPath(), "--work-path", g.root}, args...)...)
	cmd.Env = []string{"HOME=" + filepath.Join(g.root, "home"), "PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.TempDir()}
	return cmd
}

func (g *GiteaServer) cli(ctx context.Context, args ...string) (string, error) {
	var stderr bytes.Buffer
	cmd := g.command(ctx, args...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("gitea %s: %w: %s", strings.Join(args[:min(len(args), 3)], " "), err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(string(out)), nil
}

func (g *GiteaServer) start(ctx context.Context) error {
	logFile, err := os.OpenFile(g.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	cmd := g.command(context.WithoutCancel(ctx), "web")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting gitea: %w", err)
	}
	g.mu.Lock()
	g.proc = &supervisedProc{name: "gitea", cmd: cmd, log: &bytes.Buffer{}}
	g.mu.Unlock()

	deadline := time.Now().Add(60 * time.Second)
	for {
		// Healthy means the database answers, not only that the port is open.
		if err = g.api(ctx, http.MethodGet, "/api/healthz", "", nil, nil); err == nil {
			break
		}
		// A process that died is a zombie until it is waited for.
		pid, _ := syscall.Wait4(cmd.Process.Pid, nil, syscall.WNOHANG, nil)
		if pid != 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("gitea did not become healthy (log: %s): %w", g.logPath, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return g.signIn(ctx)
}

// signIn makes the password in AdminFile the administrator's, creating both when absent.
// A restored backup brings the account but not the file.
func (g *GiteaServer) signIn(ctx context.Context) error {
	if raw, err := os.ReadFile(g.AdminFile); err == nil {
		if _, pw, ok := strings.Cut(strings.TrimSpace(string(raw)), ":"); ok {
			g.password = pw
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if g.password != "" && g.api(ctx, http.MethodGet, "/api/v1/user", "", nil, nil) == nil {
		return nil
	}
	list, err := g.cli(ctx, "admin", "user", "list", "--admin")
	if err != nil {
		return err
	}
	if !slices.Contains(strings.Fields(list), giteaAdmin) {
		if _, err := g.cli(ctx, "admin", "user", "create", "--admin", "--username", giteaAdmin,
			"--email", giteaAdmin+"@localhost.invalid", "--random-password", "--must-change-password=false"); err != nil {
			return err
		}
	}
	// The command line would expose a password to other processes, so it is set with a
	// token the command prints instead.
	tokenName := giteaTokenPrefix + "setup-" + randomHex(4)
	setup, err := g.cli(ctx, "admin", "user", "generate-access-token", "--username", giteaAdmin,
		"--token-name", tokenName, "--scopes", "write:admin", "--raw")
	if err != nil {
		return err
	}
	password := randomHex(24)
	if err := g.api(ctx, http.MethodPatch, "/api/v1/admin/users/"+giteaAdmin, setup, map[string]any{
		"login_name": giteaAdmin, "source_id": 0, "password": password, "must_change_password": false,
	}, nil); err != nil {
		return fmt.Errorf("setting the gitea administrator's password: %w", err)
	}
	g.password = password
	if err := writeTokenFileAtomic(g.AdminFile, giteaAdmin+":"+password); err != nil {
		return err
	}
	return g.api(ctx, http.MethodDelete, "/api/v1/users/"+giteaAdmin+"/tokens/"+tokenName, "", nil, nil)
}

type giteaError struct {
	status int
	msg    string
}

func (e *giteaError) Error() string { return e.msg }

func giteaNotFound(err error) bool {
	var ge *giteaError
	return errors.As(err, &ge) && ge.status == http.StatusNotFound
}

// api calls Gitea with token, or as the administrator when token is empty.
func (g *GiteaServer) api(ctx context.Context, method, path, token string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.URL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "token "+token)
	} else if g.password != "" {
		req.SetBasicAuth(giteaAdmin, g.password)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &giteaError{resp.StatusCode, fmt.Sprintf("gitea %s %s: %d %s", method, path, resp.StatusCode, RedactSecrets(strings.TrimSpace(string(raw)), g.password, token))}
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// Reconcile creates what cfg.Gitea declares and is missing, and issues its tokens.
func (g *GiteaServer) Reconcile(ctx context.Context, cfg Config, clientset kubernetes.Interface) error {
	const v1 = "/api/v1"
	ensure := func(getPath, postPath string, body map[string]any) (created bool, err error) {
		err = g.api(ctx, http.MethodGet, v1+getPath, "", nil, nil)
		if !giteaNotFound(err) {
			return false, err
		}
		return true, g.api(ctx, http.MethodPost, v1+postPath, "", body, nil)
	}
	isOrg := map[string]bool{}
	for _, u := range cfg.Gitea.Users {
		// Apps act as the account through its token; nobody signs in with this password.
		if _, err := ensure("/users/"+u.Name, "/admin/users", map[string]any{
			"username": u.Name, "email": u.Name + "@localhost.invalid", "password": randomHex(24), "must_change_password": false,
		}); err != nil {
			return err
		}
	}
	for _, o := range cfg.Gitea.Orgs {
		isOrg[strings.ToLower(o.Name)] = true
		if _, err := ensure("/orgs/"+o.Name, "/orgs", map[string]any{"username": o.Name, "visibility": "private"}); err != nil {
			return err
		}
		var teams []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		if err := g.api(ctx, http.MethodGet, v1+"/orgs/"+o.Name+"/teams", "", nil, &teams); err != nil {
			return err
		}
		i := slices.IndexFunc(teams, func(t struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}) bool {
			return t.Name == "Owners"
		})
		if i < 0 {
			return fmt.Errorf("gitea organisation %s has no Owners team", o.Name)
		}
		for _, u := range o.Owners {
			if err := g.api(ctx, http.MethodPut, fmt.Sprintf("%s/teams/%d/members/%s", v1, teams[i].ID, u), "", nil, nil); err != nil {
				return err
			}
		}
	}
	for _, r := range cfg.Gitea.Repositories {
		post := "/admin/users/" + r.Owner + "/repos"
		if isOrg[strings.ToLower(r.Owner)] {
			post = "/orgs/" + r.Owner + "/repos"
		}
		created, err := ensure("/repos/"+r.Owner+"/"+r.Repo, post, map[string]any{"name": r.Repo, "private": true, "default_branch": r.DefaultBranch})
		if err != nil {
			return err
		}
		if created && r.SourceRepo != "" {
			if err := g.seed(ctx, r); err != nil {
				// Without the repository, the next start seeds it again.
				return errors.Join(err, g.api(ctx, http.MethodDelete, v1+"/repos/"+r.Owner+"/"+r.Repo, "", nil, nil))
			}
		}
	}
	for _, t := range cfg.Gitea.Tokens {
		tok, err := g.ensureToken(ctx, t)
		if err != nil {
			return err
		}
		if t.SecretName == "" {
			continue
		}
		if err := mergeSecretData(ctx, clientset, cfg.Namespace, t.SecretName, map[string][]byte{t.SecretKey: []byte(tok)}); err != nil {
			return fmt.Errorf("writing gitea token secret %s/%s: %w", cfg.Namespace, t.SecretName, err)
		}
	}
	return nil
}

// ensureToken returns the token in t's file while Gitea still holds it with the declared
// scopes, so a restart leaves running clients signed in; otherwise it issues a new one.
func (g *GiteaServer) ensureToken(ctx context.Context, t GiteaTokenConfig) (string, error) {
	path := "/api/v1/users/" + url.PathEscape(t.User) + "/tokens"
	var held []struct {
		Name      string   `json:"name"`
		Scopes    []string `json:"scopes"`
		LastEight string   `json:"token_last_eight"`
	}
	if err := g.api(ctx, http.MethodGet, path+"?limit=50", "", nil, &held); err != nil {
		return "", err
	}
	file, name := g.tokenFile(t.Name), giteaTokenPrefix+t.Name
	want := slices.Sorted(slices.Values(t.Scopes))
	for _, h := range held {
		if h.Name != name {
			continue
		}
		if raw, err := os.ReadFile(file); err == nil {
			tok := strings.TrimSpace(string(raw))
			if h.LastEight != "" && strings.HasSuffix(tok, h.LastEight) && slices.Equal(slices.Sorted(slices.Values(h.Scopes)), want) {
				return tok, nil
			}
		}
		if err := g.api(ctx, http.MethodDelete, path+"/"+name, "", nil, nil); err != nil {
			return "", err
		}
	}
	var issued struct {
		Token string `json:"sha1"`
	}
	if err := g.api(ctx, http.MethodPost, path, "", map[string]any{"name": name, "scopes": t.Scopes}, &issued); err != nil {
		return "", err
	}
	if issued.Token == "" {
		return "", fmt.Errorf("gitea issued no token for gitea.tokens %q", t.Name)
	}
	return issued.Token, writeTokenFileAtomic(file, issued.Token)
}

func (g *GiteaServer) tokenFile(name string) string {
	return filepath.Join(g.root, "secrets", "tokens", name)
}

// TokenFiles returns the file of each declared token.
func (g *GiteaServer) TokenFiles(cfg GiteaConfig) map[string]string {
	out := make(map[string]string, len(cfg.Tokens))
	for _, t := range cfg.Tokens {
		out[t.Name] = g.tokenFile(t.Name)
	}
	return out
}

// seed pushes r.Ref of the local repository to the new repository's default branch.
func (g *GiteaServer) seed(ctx context.Context, r GiteaRepoConfig) error {
	u, err := url.Parse(g.URL)
	if err != nil {
		return err
	}
	u.User = url.UserPassword(giteaAdmin, g.password)
	creds, err := os.CreateTemp(filepath.Join(g.root, "secrets"), "git-*")
	if err != nil {
		return err
	}
	defer os.Remove(creds.Name())
	_, err = creds.WriteString(u.String() + "\n")
	if err := errors.Join(err, creds.Close()); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "-C", r.SourceRepo,
		"-c", "http.sslCAInfo="+g.caPath,
		"-c", "credential.helper=", "-c", "credential.helper=store --file='"+creds.Name()+"'",
		"push", "--quiet", fmt.Sprintf("%s/%s/%s.git", g.URL, r.Owner, r.Repo), r.Ref+"^{commit}:refs/heads/"+r.DefaultBranch)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("seeding gitea repository %s/%s from %s: %w: %s", r.Owner, r.Repo, r.SourceRepo, err, RedactSecrets(strings.TrimSpace(string(out)), g.password))
	}
	return nil
}

// processGroup is Gitea's, or 0 when it does not run.
func (g *GiteaServer) processGroup() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.proc.running() {
		return 0
	}
	return g.proc.cmd.Process.Pid
}

// Snapshot copies the data while Gitea is suspended: what a killed Gitea leaves behind,
// which it recovers from.
func (g *GiteaServer) Snapshot(dst string) error {
	pgid := g.processGroup()
	if pgid == 0 {
		return errors.New("gitea is not running")
	}
	if err := syscall.Kill(-pgid, syscall.SIGSTOP); err != nil {
		return fmt.Errorf("suspending gitea: %w", err)
	}
	defer func() { _ = syscall.Kill(-pgid, syscall.SIGCONT) }()
	return copyDir(filepath.Join(g.root, "data"), dst)
}

// Restore replaces the data with a snapshot's and starts Gitea on it.
func (g *GiteaServer) Restore(ctx context.Context, src string) error {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return nil // saved before gitea was enabled
		}
		return err
	}
	g.Stop()
	data := filepath.Join(g.root, "data")
	if err := os.RemoveAll(data); err != nil {
		return err
	}
	if err := copyDir(src, data); err != nil {
		return err
	}
	return g.start(ctx)
}

// Stop terminates Gitea.
func (g *GiteaServer) Stop() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.proc.stop()
	g.proc = nil
}

// mergeSecretData sets data's keys in a Secret, creating it when absent.
func mergeSecretData(ctx context.Context, clientset kubernetes.Interface, ns, name string, data map[string][]byte) error {
	secrets := clientset.CoreV1().Secrets(ns)
	cur, err := secrets.Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = secrets.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Type:       corev1.SecretTypeOpaque,
			Data:       data,
		}, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	if cur.Data == nil {
		cur.Data = map[string][]byte{}
	}
	for k, v := range data {
		cur.Data[k] = v
	}
	_, err = secrets.Update(ctx, cur, metav1.UpdateOptions{})
	return err
}
