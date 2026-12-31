package emulator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

type ghInstallation struct {
	ID                  int64    `json:"id"`
	Login               string   `json:"account_login"`
	Type                string   `json:"type"`
	UserLogin           string   `json:"user_login"`
	RepositorySelection string   `json:"repository_selection,omitempty"` // ""|"all"|"selected"
	AllowedApps         []string `json:"allowed_apps,omitempty"`
}

type ghRepository struct {
	ID               int64                        `json:"id"`
	NodeID           string                       `json:"node_id"`
	Name             string                       `json:"name"`
	FullName         string                       `json:"full_name"`
	HTMLURL          string                       `json:"html_url"`
	DefaultBranch    string                       `json:"default_branch"`
	Private          bool                         `json:"private"`
	Description      string                       `json:"description,omitempty"`
	InstallationID   int64                        `json:"installation_id"`
	ImmutableRelease bool                         `json:"immutable_releases"`
	SourceRepo       string                       `json:"source_repo,omitempty"`
	SourceRef        string                       `json:"source_ref,omitempty"`
	AllowedApps      []string                     `json:"allowed_apps,omitempty"`
	BranchRules      []GitHubBranchProtectionRule `json:"branch_rules,omitempty"`
	BareDir          string                       `json:"-"`
	RunCounter       int                          `json:"-"`
}

type ghPullRequest struct {
	Number    int    `json:"number"`
	NodeID    string `json:"node_id"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Draft     bool   `json:"draft"`
	Merged    bool   `json:"merged"`
	Mergeable *bool  `json:"mergeable"`
	HeadRef   string `json:"head_ref"`
	HeadSHA   string `json:"head_sha"`
	BaseRef   string `json:"base_ref"`
	HTMLURL   string `json:"html_url"`
	RepoFull  string `json:"repo_full_name"`
}

type ghCheckAnnotation struct {
	Path            string `json:"path"`
	StartLine       int    `json:"start_line"`
	EndLine         int    `json:"end_line"`
	AnnotationLevel string `json:"annotation_level"`
	Message         string `json:"message"`
}

type ghCheckRun struct {
	ID          int64               `json:"id"`
	Name        string              `json:"name"`
	HeadSHA     string              `json:"head_sha"`
	Status      string              `json:"status"`
	Conclusion  string              `json:"conclusion,omitempty"`
	DetailsURL  string              `json:"details_url,omitempty"`
	HTMLURL     string              `json:"html_url"`
	Annotations []ghCheckAnnotation `json:"-"`
}

type ghWorkflowRun struct {
	ID         int64
	RunNumber  int
	Name       string
	Workflow   string
	Event      string
	HeadSHA    string
	Status     string
	Conclusion string
	PRNumber   int
	RunAttempt int
	CreatedAt  string
	UpdatedAt  string
	StartedAt  string
	HTMLURL    string
	RepoFull   string
	Jobs       []ghWorkflowJobRecord
}

type ghWorkflowJobRecord struct {
	ID         int64                  `json:"id"`
	Name       string                 `json:"name"`
	Status     string                 `json:"status"`
	Conclusion string                 `json:"conclusion,omitempty"`
	HTMLURL    string                 `json:"html_url,omitempty"`
	Steps      []ghWorkflowStepRecord `json:"steps,omitempty"`
	Log        string                 `json:"-"`
}

type ghWorkflowStepRecord struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
}

type ghRunArtifact struct {
	ID                 int64  `json:"id"`
	RunID              int64  `json:"run_id"`
	RepoFull           string `json:"-"`
	Name               string `json:"name"`
	ArchiveDownloadURL string `json:"archive_download_url"`
	ZipBytes           []byte `json:"-"`
}

type ghReleaseAsset struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Size int    `json:"size"`
	Data []byte `json:"-"`
}

type ghRelease struct {
	ID              int64            `json:"id"`
	TagName         string           `json:"tag_name"`
	TargetCommitish string           `json:"target_commitish"`
	Name            string           `json:"name"`
	Body            string           `json:"body"`
	Draft           bool             `json:"draft"`
	Prerelease      bool             `json:"prerelease"`
	HTMLURL         string           `json:"html_url"`
	CreatedAt       string           `json:"created_at"`
	Published       bool             `json:"-"`
	RepoFull        string           `json:"-"`
	Assets          []ghReleaseAsset `json:"assets"`
}

type ghTokenRecord struct {
	InstallationID int64             `json:"installationId"`
	UserLogin      string            `json:"userLogin,omitempty"`
	AppID          string            `json:"appId,omitempty"`
	Scoped         bool              `json:"scoped,omitempty"`
	IsActions      bool              `json:"isActions,omitempty"`
	RepoIDs        []int64           `json:"repoIds,omitempty"`
	Permissions    map[string]string `json:"permissions,omitempty"`
	ExpiresAt      time.Time         `json:"expiresAt,omitempty"`
}

type ghExtraApp struct {
	AppID  string
	Slug   string
	PubKey *rsa.PublicKey
}

type ghAppAccessRecord struct {
	AppID          string          `json:"appId"`
	InstallationID int64           `json:"installationId,omitempty"`
	AllRepos       bool            `json:"allRepos,omitempty"`
	Repos          map[string]bool `json:"repos,omitempty"` // lower(owner/repo) -> allowed
}

// GitHubServer provides a local GitHub App, REST, GraphQL, Git Data, Actions
// workflow runner, OCI release asset store, and webhook emitter for kakt emu.
type GitHubServer struct {
	mu sync.RWMutex
	wg sync.WaitGroup

	ctx    context.Context
	cancel context.CancelFunc

	baseDir       string
	pgConfig      Config // where a job's postgres service finds the emulator's PostgreSQL binaries
	shimsDir      string
	ociDir        string
	overridesFile string

	sourceHost    string
	appID         string
	slug          string
	clientID      string
	clientSecret  string
	appPubKey     *rsa.PublicKey
	extraApps     map[string]*ghExtraApp
	webhookSecret string
	webhookName   string
	webhookSource ResolvedWebhook
	callbackURL   string
	appOrigin     string

	defaultTokenTTL    time.Duration
	tokenWakeCheckStep time.Duration

	tokenMu          sync.Mutex
	secretMu         sync.Mutex
	tokenCancel      context.CancelFunc
	tokenWG          sync.WaitGroup
	repoTokenCancel  context.CancelFunc
	repoTokenWG      sync.WaitGroup
	tokenSpecs       []ghDeclaredTokenSpec
	activeTokens     map[string]*ghActiveToken
	activeRepoTokens map[string]*ghActiveRepoToken
	tokenFiles       map[string]string
	repoTokenPoll    time.Duration

	APIURL         string
	WebURL         string
	npmRegistryURL string
	gatewayURL     string
	events     *EventLog

	nextSeq       int64
	nextRunID     int64
	installations map[int64]*ghInstallation
	orgToInstall  map[string]int64
	repos         map[string]*ghRepository // lower(owner/repo) -> repo
	reposByID     map[int64]*ghRepository
	pulls         map[string]map[int]*ghPullRequest
	prByNodeID    map[string]*ghPullRequest
	checkRuns     map[string]map[int64]*ghCheckRun
	runs          map[int64]*ghWorkflowRun
	repoRuns      map[string][]int64
	artifacts     map[int64]*ghRunArtifact
	runArtifacts  map[int64][]int64
	releases      map[string][]*ghRelease
	releaseByID   map[int64]*ghRelease
	assetByID     map[int64]*ghReleaseAsset
	oauthCodes    map[string]string
	tokens        map[string]ghTokenRecord
	appAccess     map[string]*ghAppAccessRecord // appID -> grant record
}

func validateGitHubConfig(cfg Config) error {
	if !cfg.Capabilities.GitHub {
		return nil
	}
	host := cfg.GitHub.EffectiveSourceHost()
	if host == "" || host != strings.ToLower(host) || strings.ContainsAny(host, "/:@ ") {
		return fmt.Errorf("github.sourceHost %q must be a lowercase hostname without scheme, port or path", cfg.GitHub.SourceHost)
	}
	if wn := strings.TrimSpace(cfg.GitHub.WebhookName); wn != "" {
		found := false
		for _, wh := range cfg.Webhooks {
			if wh.Name == wn {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("github.webhookName %q is not declared in webhooks[]", wn)
		}
	}
	seenInst := map[int64]bool{}
	seenLogins := map[string]bool{}
	for i, o := range cfg.GitHub.Orgs {
		login := strings.TrimSpace(o.Login)
		if login == "" {
			return fmt.Errorf("github.orgs[%d].login is required", i)
		}
		lk := strings.ToLower(login)
		if seenLogins[lk] {
			return fmt.Errorf("duplicate github org login %q", login)
		}
		seenLogins[lk] = true
		if o.InstallationID > 0 {
			if seenInst[o.InstallationID] {
				return fmt.Errorf("duplicate github installationId %d", o.InstallationID)
			}
			seenInst[o.InstallationID] = true
		}
	}
	if cfg.GitHub.TokenTTLSeconds < 0 {
		return fmt.Errorf("github.tokenTtlSeconds (%d) must be >= 0", cfg.GitHub.TokenTTLSeconds)
	}
	primaryAppID := strings.TrimSpace(cfg.GitHub.AppID)
	if primaryAppID == "" {
		primaryAppID = "1"
	}
	knownApps := map[string]bool{primaryAppID: true}
	for i, a := range cfg.GitHub.Apps {
		aid := strings.TrimSpace(a.AppID)
		if aid == "" || strings.ContainsAny(aid, "|, \t\r\n") {
			return fmt.Errorf("github.apps[%d].appId %q must be non-empty without whitespace, '|', or ','", i, a.AppID)
		}
		if knownApps[aid] {
			return fmt.Errorf("duplicate github appId %q in github.apps[%d]", aid, i)
		}
		knownApps[aid] = true
	}
	seenRepos := map[string]bool{}
	for i, r := range cfg.GitHub.Repositories {
		owner := strings.TrimSpace(r.Owner)
		repo := strings.TrimSpace(r.Repo)
		if owner == "" || strings.ContainsAny(owner, "/\\ ") {
			return fmt.Errorf("github.repositories[%d].owner %q must be a valid owner/org name", i, r.Owner)
		}
		if repo == "" || strings.ContainsAny(repo, "/\\ ") {
			return fmt.Errorf("github.repositories[%d].repo %q must be a valid repository name", i, r.Repo)
		}
		key := strings.ToLower(owner + "/" + repo)
		if seenRepos[key] {
			return fmt.Errorf("duplicate github.repositories entry %q", owner+"/"+repo)
		}
		seenRepos[key] = true
		for j, pb := range r.ProtectedBranches {
			for k, aid := range pb.AllowedApps {
				clean := strings.TrimSpace(aid)
				if clean == "" || strings.ContainsAny(clean, "|, \t\r\n") {
					return fmt.Errorf("github.repositories[%d].protectedBranches[%d].allowedApps[%d] %q must be non-empty without whitespace, '|', or ','", i, j, k, aid)
				}
			}
		}
	}
	seenTokens := map[string]bool{}
	for i, t := range cfg.GitHub.Tokens {
		tName := strings.TrimSpace(t.Name)
		if !dbKeyPattern.MatchString(tName) {
			return fmt.Errorf("github.tokens[%d].name %q must match [a-zA-Z0-9_-]{1,32}", i, t.Name)
		}
		if seenTokens[tName] {
			return fmt.Errorf("duplicate github.tokens entry %q", tName)
		}
		seenTokens[tName] = true
		if t.TTLSeconds < 0 {
			return fmt.Errorf("github.tokens[%d].ttlSeconds (%d) must be >= 0", i, t.TTLSeconds)
		}
		if aid := strings.TrimSpace(t.AppID); aid != "" && !knownApps[aid] {
			return fmt.Errorf("github.tokens[%d].appId %q must match github.appId or an entry in github.apps", i, t.AppID)
		}
		if (strings.TrimSpace(t.SecretName) == "") != (strings.TrimSpace(t.SecretKey) == "") {
			return fmt.Errorf("github.tokens[%d] must specify both secretName and secretKey, or neither", i)
		}
		for permKey, permVal := range t.Permissions {
			switch strings.ToLower(strings.TrimSpace(permVal)) {
			case "read", "write", "none":
			default:
				return fmt.Errorf("github.tokens[%d].permissions[%s] %q must be read, write, or none", i, permKey, permVal)
			}
		}
	}
	return nil
}

// StartGitHubServer boots the GitHub stand-in without requiring outbound network access.
func StartGitHubServer(ctx context.Context, cfg Config, stateDir string, vc VarContext, events *EventLog) (*GitHubServer, error) {
	if _, err := exec.LookPath("git"); err != nil {
		return nil, fmt.Errorf("capabilities.github requires git in PATH: %w", err)
	}
	resolve := func(raw string) (string, error) {
		if raw == "" {
			return "", nil
		}
		return vc.ResolveString(raw)
	}
	privPEM, err := resolve(cfg.GitHub.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("github.privateKey: %w", err)
	}
	clientSecret, err := resolve(cfg.GitHub.ClientSecret)
	if err != nil {
		return nil, fmt.Errorf("github.clientSecret: %w", err)
	}
	whSecret, err := resolve(cfg.GitHub.WebhookSecret)
	if err != nil {
		return nil, fmt.Errorf("github.webhookSecret: %w", err)
	}
	var pubKey *rsa.PublicKey
	if strings.TrimSpace(privPEM) != "" {
		pubKey, err = parseRSAPublicFromPrivatePEM(privPEM)
		if err != nil {
			return nil, fmt.Errorf("parsing github.privateKey: %w", err)
		}
	}
	extraApps, err := resolveExtraGitHubApps(cfg.GitHub.Apps, resolve)
	if err != nil {
		return nil, err
	}
	defaultTTL := time.Hour
	if cfg.GitHub.TokenTTLSeconds > 0 {
		defaultTTL = time.Duration(cfg.GitHub.TokenTTLSeconds) * time.Second
	}
	baseDir := filepath.Join(stateDir, "github")
	if err := os.MkdirAll(filepath.Join(baseDir, "repos"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(baseDir, "work"), 0o755); err != nil {
		return nil, err
	}
	shimsDir, ociDir, overridesFile, err := writeGitHubShims(baseDir, nil)
	if err != nil {
		return nil, err
	}

	appID := strings.TrimSpace(cfg.GitHub.AppID)
	if appID == "" {
		appID = "1"
	}
	slug := strings.TrimSpace(cfg.GitHub.Slug)
	if slug == "" {
		slug = "kakt-local-app"
	}
	clientID := strings.TrimSpace(cfg.GitHub.ClientID)
	if clientID == "" {
		clientID = "Iv1.kaktlocalclient"
	}
	whName := strings.TrimSpace(cfg.GitHub.WebhookName)
	if whName == "" {
		for _, wh := range cfg.Webhooks {
			whName = wh.Name
			break
		}
	}

	sctx, scancel := context.WithCancel(context.Background())
	srv := &GitHubServer{
		ctx:           sctx,
		cancel:        scancel,
		baseDir:       baseDir,
		pgConfig:      cfg,
		shimsDir:      shimsDir,
		ociDir:        ociDir,
		overridesFile: overridesFile,
		sourceHost:    cfg.GitHub.EffectiveSourceHost(),
		appID:         appID,
		slug:          slug,
		clientID:      clientID,
		clientSecret:    clientSecret,
		appPubKey:       pubKey,
		extraApps:       extraApps,
		webhookSecret:   whSecret,
		webhookName:     whName,
		callbackURL:     "",
		appOrigin:       strings.TrimSpace(cfg.AppOrigin),
		defaultTokenTTL: defaultTTL,
		events:          events,
		activeTokens:    map[string]*ghActiveToken{},
		tokenFiles:      map[string]string{},
		nextSeq:       2000,
		installations: map[int64]*ghInstallation{},
		orgToInstall:  map[string]int64{},
		repos:         map[string]*ghRepository{},
		reposByID:     map[int64]*ghRepository{},
		pulls:         map[string]map[int]*ghPullRequest{},
		prByNodeID:    map[string]*ghPullRequest{},
		checkRuns:     map[string]map[int64]*ghCheckRun{},
		runs:          map[int64]*ghWorkflowRun{},
		repoRuns:      map[string][]int64{},
		artifacts:     map[int64]*ghRunArtifact{},
		runArtifacts:  map[int64][]int64{},
		releases:      map[string][]*ghRelease{},
		releaseByID:   map[int64]*ghRelease{},
		assetByID:     map[int64]*ghReleaseAsset{},
		oauthCodes:    map[string]string{},
		tokens:        map[string]ghTokenRecord{},
		appAccess:     map[string]*ghAppAccessRecord{},
	}

	if err := srv.loadStateLocked(); err != nil {
		scancel()
		return nil, fmt.Errorf("loading persisted github state: %w", err)
	}

	srv.mu.Lock()
	if err := srv.reconcileConfigLocked(cfg, vc); err != nil {
		srv.mu.Unlock()
		scancel()
		return nil, err
	}
	if err := srv.initDeclaredTokensLocked(cfg); err != nil {
		srv.mu.Unlock()
		scancel()
		return nil, err
	}
	_ = srv.saveStateLocked()
	srv.mu.Unlock()
	_ = ctx
	return srv, nil
}

func (g *GitHubServer) SetGatewayURL(url string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gatewayURL = url
}

func (g *GitHubServer) SetWebhookSecret(secret string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.webhookSecret == "" && secret != "" {
		g.webhookSecret = secret
	}
}

// ConfigureRuntime applies runtime bindings (gateway URL, webhook secret,
// app-resolved OAuth callbackUrl, and offline npx packageOverrides) once the
// emulator's VarContext and webhook routes have been constructed.
func (g *GitHubServer) ConfigureRuntime(cfg Config, vc VarContext, gwURL string, hooks map[string]ResolvedWebhook) error {
	cbURL, err := vc.ResolveString(cfg.GitHub.CallbackURL)
	if err != nil {
		return fmt.Errorf("github.callbackUrl: %w", err)
	}
	resolvedOverrides := make(map[string]string, len(cfg.GitHub.PackageOverrides))
	for pkg, tgt := range cfg.GitHub.PackageOverrides {
		rv, rErr := vc.ResolveString(tgt)
		if rErr != nil {
			return fmt.Errorf("github.packageOverrides[%s]: %w", pkg, rErr)
		}
		resolvedOverrides[pkg] = rv
	}
	if err := writeGitHubPackageOverrides(g.overridesFile, resolvedOverrides); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.gatewayURL = gwURL
	g.callbackURL = cbURL
	if g.webhookName != "" {
		if wh, ok := hooks[g.webhookName]; ok {
			g.webhookSource = wh
			if g.webhookSecret == "" && wh.Secret != "" {
				g.webhookSecret = wh.Secret
			}
		}
	}
	return nil
}

// ApplyConfig updates mutable GitHub App configuration (callback URL,
// packageOverrides, credentials, webhook target, and any newly declared orgs)
// on a running GitHub stand-in without discarding repositories or releases.
func (g *GitHubServer) ApplyConfig(cfg Config, vc VarContext, gwURL string, hooks map[string]ResolvedWebhook) error {
	resolve := func(raw string) (string, error) {
		if raw == "" {
			return "", nil
		}
		return vc.ResolveString(raw)
	}
	privPEM, err := resolve(cfg.GitHub.PrivateKey)
	if err != nil {
		return fmt.Errorf("github.privateKey: %w", err)
	}
	clientSecret, err := resolve(cfg.GitHub.ClientSecret)
	if err != nil {
		return fmt.Errorf("github.clientSecret: %w", err)
	}
	whSecret, err := resolve(cfg.GitHub.WebhookSecret)
	if err != nil {
		return fmt.Errorf("github.webhookSecret: %w", err)
	}
	var pubKey *rsa.PublicKey
	if strings.TrimSpace(privPEM) != "" {
		pubKey, err = parseRSAPublicFromPrivatePEM(privPEM)
		if err != nil {
			return fmt.Errorf("parsing github.privateKey: %w", err)
		}
	}
	extraApps, err := resolveExtraGitHubApps(cfg.GitHub.Apps, resolve)
	if err != nil {
		return err
	}
	cbURL, err := resolve(cfg.GitHub.CallbackURL)
	if err != nil {
		return fmt.Errorf("github.callbackUrl: %w", err)
	}
	resolvedOverrides := make(map[string]string, len(cfg.GitHub.PackageOverrides))
	for pkg, tgt := range cfg.GitHub.PackageOverrides {
		rv, rErr := resolve(tgt)
		if rErr != nil {
			return fmt.Errorf("github.packageOverrides[%s]: %w", pkg, rErr)
		}
		resolvedOverrides[pkg] = rv
	}
	if err := writeGitHubPackageOverrides(g.overridesFile, resolvedOverrides); err != nil {
		return err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if sh := cfg.GitHub.EffectiveSourceHost(); sh != "" {
		g.sourceHost = sh
	}
	if aid := strings.TrimSpace(cfg.GitHub.AppID); aid != "" {
		g.appID = aid
	}
	if slug := strings.TrimSpace(cfg.GitHub.Slug); slug != "" {
		g.slug = slug
	}
	if cid := strings.TrimSpace(cfg.GitHub.ClientID); cid != "" {
		g.clientID = cid
	}
	if clientSecret != "" {
		g.clientSecret = clientSecret
	}
	if pubKey != nil {
		g.appPubKey = pubKey
	}
	g.extraApps = extraApps
	if cfg.GitHub.TokenTTLSeconds > 0 {
		g.defaultTokenTTL = time.Duration(cfg.GitHub.TokenTTLSeconds) * time.Second
	} else {
		g.defaultTokenTTL = time.Hour
	}
	if gwURL != "" {
		g.gatewayURL = gwURL
	}
	g.callbackURL = cbURL
	g.appOrigin = strings.TrimSpace(cfg.AppOrigin)

	whName := strings.TrimSpace(cfg.GitHub.WebhookName)
	if whName == "" {
		for _, wh := range cfg.Webhooks {
			whName = wh.Name
			break
		}
	}
	g.webhookName = whName
	if whSecret != "" {
		g.webhookSecret = whSecret
	}
	if whName != "" {
		if wh, ok := hooks[whName]; ok {
			g.webhookSource = wh
			if whSecret == "" && wh.Secret != "" {
				g.webhookSecret = wh.Secret
			}
		}
	}

	if err := g.reconcileConfigLocked(cfg, vc); err != nil {
		return err
	}
	if err := g.initDeclaredTokensLocked(cfg); err != nil {
		return err
	}
	return g.saveStateLocked()
}

func (g *GitHubServer) Close() {
	if g == nil {
		return
	}
	g.StopTokenRenewers()
	if g.repoTokenCancel != nil {
		g.repoTokenCancel()
	}
	g.repoTokenWG.Wait()
	if g.cancel != nil {
		g.cancel()
	}
	g.wg.Wait()
	g.mu.Lock()
	_ = g.saveStateLocked()
	g.mu.Unlock()
}

type ghPersistedRepo struct {
	Repo       ghRepository `json:"repo"`
	BareRel    string       `json:"bareRel,omitempty"`
	RunCounter int          `json:"runCounter,omitempty"`
}

type ghPersistedJob struct {
	Job ghWorkflowJobRecord `json:"job"`
	Log string              `json:"log,omitempty"`
}

type ghPersistedRun struct {
	Run  ghWorkflowRun    `json:"run"`
	Jobs []ghPersistedJob `json:"jobs,omitempty"`
}

type ghPersistedArtifact struct {
	Artifact ghRunArtifact `json:"artifact"`
	RepoFull string        `json:"repoFull,omitempty"`
	ZipBytes []byte        `json:"zipBytes,omitempty"`
}

type ghPersistedAsset struct {
	Asset ghReleaseAsset `json:"asset"`
	Data  []byte         `json:"data,omitempty"`
}

type ghPersistedRelease struct {
	Release   ghRelease          `json:"release"`
	Published bool               `json:"published,omitempty"`
	RepoFull  string             `json:"repoFull,omitempty"`
	Assets    []ghPersistedAsset `json:"assets,omitempty"`
}

type ghPersistedState struct {
	NextSeq       int64                             `json:"nextSeq"`
	NextRunID     int64                             `json:"nextRunId"`
	Installations map[int64]*ghInstallation         `json:"installations,omitempty"`
	Repos         []ghPersistedRepo                 `json:"repos,omitempty"`
	Pulls         map[string]map[int]*ghPullRequest `json:"pulls,omitempty"`
	CheckRuns     map[string]map[int64]*ghCheckRun  `json:"checkRuns,omitempty"`
	Runs          []ghPersistedRun                  `json:"runs,omitempty"`
	Artifacts     []ghPersistedArtifact             `json:"artifacts,omitempty"`
	Releases      map[string][]ghPersistedRelease   `json:"releases,omitempty"`
	OAuthCodes    map[string]string                 `json:"oauthCodes,omitempty"`
	Tokens        map[string]ghTokenRecord          `json:"tokens,omitempty"`
	AppAccess     map[string]*ghAppAccessRecord     `json:"appAccess,omitempty"`
}

func (g *GitHubServer) saveStateLocked() error {
	if g == nil || g.baseDir == "" {
		return nil
	}
	ps := ghPersistedState{
		NextSeq:       g.nextSeq,
		NextRunID:     g.nextRunID,
		Installations: g.installations,
		Pulls:         g.pulls,
		CheckRuns:     g.checkRuns,
		OAuthCodes:    g.oauthCodes,
		Tokens:        g.tokens,
		AppAccess:     g.appAccess,
		Releases:      make(map[string][]ghPersistedRelease, len(g.releases)),
	}
	for _, r := range g.repos {
		rel := ""
		if r.BareDir != "" {
			if p, err := filepath.Rel(g.baseDir, r.BareDir); err == nil {
				rel = p
			}
		}
		ps.Repos = append(ps.Repos, ghPersistedRepo{Repo: *r, BareRel: rel, RunCounter: r.RunCounter})
	}
	for _, run := range g.runs {
		pr := ghPersistedRun{Run: *run}
		pr.Run.Jobs = nil
		for _, j := range run.Jobs {
			pr.Jobs = append(pr.Jobs, ghPersistedJob{Job: j, Log: j.Log})
		}
		ps.Runs = append(ps.Runs, pr)
	}
	for _, art := range g.artifacts {
		ps.Artifacts = append(ps.Artifacts, ghPersistedArtifact{Artifact: *art, RepoFull: art.RepoFull, ZipBytes: art.ZipBytes})
	}
	for rk, rels := range g.releases {
		outRels := make([]ghPersistedRelease, 0, len(rels))
		for _, rel := range rels {
			rc := *rel
			rc.Assets = nil
			pr := ghPersistedRelease{Release: rc, Published: rel.Published, RepoFull: rel.RepoFull}
			for _, a := range rel.Assets {
				pr.Assets = append(pr.Assets, ghPersistedAsset{Asset: a, Data: a.Data})
			}
			outRels = append(outRels, pr)
		}
		ps.Releases[rk] = outRels
	}
	return writeJSONFileAtomic(filepath.Join(g.baseDir, "state.json"), ps)
}

func (g *GitHubServer) loadStateLocked() error {
	path := filepath.Join(g.baseDir, "state.json")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var ps ghPersistedState
	if err := json.Unmarshal(raw, &ps); err != nil {
		return err
	}
	g.nextSeq = ps.NextSeq
	g.nextRunID = ps.NextRunID
	g.installations = map[int64]*ghInstallation{}
	g.orgToInstall = map[string]int64{}
	for id, inst := range ps.Installations {
		g.installations[id] = inst
		g.orgToInstall[strings.ToLower(inst.Login)] = id
	}
	g.repos = map[string]*ghRepository{}
	g.reposByID = map[int64]*ghRepository{}
	for _, pr := range ps.Repos {
		r := pr.Repo
		if pr.BareRel != "" {
			r.BareDir = filepath.Join(g.baseDir, pr.BareRel)
		} else if r.FullName != "" {
			r.BareDir = filepath.Join(g.baseDir, "repos", r.FullName+".git")
		}
		r.RunCounter = pr.RunCounter
		rc := r
		g.repos[strings.ToLower(rc.FullName)] = &rc
		g.reposByID[rc.ID] = &rc
	}
	g.pulls = map[string]map[int]*ghPullRequest{}
	g.prByNodeID = map[string]*ghPullRequest{}
	for rk, m := range ps.Pulls {
		g.pulls[rk] = m
		for _, pr := range m {
			if pr.NodeID != "" {
				g.prByNodeID[pr.NodeID] = pr
			}
		}
	}
	if ps.CheckRuns != nil {
		g.checkRuns = ps.CheckRuns
	} else {
		g.checkRuns = map[string]map[int64]*ghCheckRun{}
	}
	g.runs = map[int64]*ghWorkflowRun{}
	g.repoRuns = map[string][]int64{}
	for _, pr := range ps.Runs {
		run := pr.Run
		for _, pj := range pr.Jobs {
			j := pj.Job
			j.Log = pj.Log
			run.Jobs = append(run.Jobs, j)
		}
		rc := run
		g.runs[rc.ID] = &rc
		rk := strings.ToLower(rc.RepoFull)
		g.repoRuns[rk] = append(g.repoRuns[rk], rc.ID)
	}
	g.artifacts = map[int64]*ghRunArtifact{}
	g.runArtifacts = map[int64][]int64{}
	for _, pa := range ps.Artifacts {
		a := pa.Artifact
		a.RepoFull = pa.RepoFull
		a.ZipBytes = pa.ZipBytes
		ac := a
		g.artifacts[ac.ID] = &ac
		g.runArtifacts[ac.RunID] = append(g.runArtifacts[ac.RunID], ac.ID)
	}
	g.releases = map[string][]*ghRelease{}
	g.releaseByID = map[int64]*ghRelease{}
	g.assetByID = map[int64]*ghReleaseAsset{}
	for rk, rels := range ps.Releases {
		list := make([]*ghRelease, 0, len(rels))
		for _, pr := range rels {
			rel := pr.Release
			rel.Published = pr.Published
			rel.RepoFull = pr.RepoFull
			rel.Assets = make([]ghReleaseAsset, 0, len(pr.Assets))
			for _, pa := range pr.Assets {
				a := pa.Asset
				a.Data = pa.Data
				rel.Assets = append(rel.Assets, a)
			}
			rc := rel
			list = append(list, &rc)
			g.releaseByID[rc.ID] = &rc
			for i := range rc.Assets {
				g.assetByID[rc.Assets[i].ID] = &rc.Assets[i]
			}
		}
		g.releases[rk] = list
	}
	for rk, list := range g.releases {
		for _, rel := range list {
			if !rel.Published {
				continue
			}
			repo, ok := g.repos[rk]
			if !ok {
				return fmt.Errorf("release %s belongs to repository %s, which is not recorded", rel.TagName, rk)
			}
			if err := g.ensureReleaseTag(repo, rel); err != nil {
				return err
			}
		}
	}
	if ps.OAuthCodes != nil {
		g.oauthCodes = ps.OAuthCodes
	} else {
		g.oauthCodes = map[string]string{}
	}
	if ps.Tokens != nil {
		g.tokens = ps.Tokens
	} else {
		g.tokens = map[string]ghTokenRecord{}
	}
	if ps.AppAccess != nil {
		g.appAccess = ps.AppAccess
	} else {
		g.appAccess = map[string]*ghAppAccessRecord{}
	}
	return nil
}

// SaveState writes the metadata held in memory (pull requests, runs, checks, releases)
// to disk. Git objects and refs are always there already.
func (g *GitHubServer) SaveState() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.saveStateLocked()
}

// Snapshot saves GitHub metadata, bare git repositories, and OCI layout directories to destDir.
func (g *GitHubServer) Snapshot(destDir string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if err := g.saveStateLocked(); err != nil {
		return err
	}
	_ = os.RemoveAll(destDir)
	return copyDirExcluding(g.baseDir, destDir, map[string]bool{"shims": true, "work": true})
}

// Restore replaces GitHub repositories, OCI store, and metadata from a snapshot dir.
func (g *GitHubServer) Restore(srcDir string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, err := os.Stat(filepath.Join(srcDir, "state.json")); os.IsNotExist(err) {
		return nil
	}
	for _, sub := range []string{"repos", "oci", "state.json"} {
		_ = os.RemoveAll(filepath.Join(g.baseDir, sub))
	}
	if err := copyDirExcluding(srcDir, g.baseDir, map[string]bool{"shims": true, "work": true}); err != nil {
		return err
	}
	if err := g.loadStateLocked(); err != nil {
		return err
	}
	g.reapplyActiveTokensLocked()
	return nil
}

func parseRSAPublicFromPrivatePEM(pemText string) (*rsa.PublicKey, error) {
	normalized := strings.ReplaceAll(pemText, `\n`, "\n")
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, fmt.Errorf("invalid PEM block")
	}
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return &k.PublicKey, nil
	}
	if kAny, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := kAny.(*rsa.PrivateKey); ok {
			return &rk.PublicKey, nil
		}
	}
	return nil, fmt.Errorf("expected RSA private key in PEM")
}

func randomHexToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (g *GitHubServer) nextIDLocked() int64 {
	g.nextSeq++
	return g.nextSeq
}

func (g *GitHubServer) nextID() int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.nextIDLocked()
}

// WebHandler serves GITHUB_WEB_URL OAuth / App installation flows, Smart Git HTTP,
// and browsable HTML pages for repositories, pull requests, commits, runs, and releases.
func (g *GitHubServer) WebHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/oauth/authorize", g.handleOAuthAuthorize)
	mux.HandleFunc("POST /login/oauth/access_token", g.handleOAuthAccessToken)
	mux.HandleFunc("GET /apps/{slug}/installations/new", g.handleAppInstallNew)
	mux.HandleFunc("GET /{owner}/{repo}/info/refs", g.handleSmartGitHTTP)
	mux.HandleFunc("POST /{owner}/{repo}/git-upload-pack", g.handleSmartGitHTTP)
	mux.HandleFunc("POST /{owner}/{repo}/git-receive-pack", g.handleSmartGitHTTP)
	mux.HandleFunc("GET /{owner}/{repo}", g.handleWebRepo)
	mux.HandleFunc("GET /{owner}/{repo}/pull/{number}", g.handleWebPull)
	mux.HandleFunc("GET /{owner}/{repo}/commit/{sha}", g.handleWebCommit)
	mux.HandleFunc("GET /{owner}/{repo}/actions/runs/{runId}", g.handleWebWorkflowRun)
	mux.HandleFunc("GET /{owner}/{repo}/actions/runs/{runId}/jobs/{jobId}", g.handleWebWorkflowRun)
	mux.HandleFunc("GET /{owner}/{repo}/releases", g.handleWebReleases)
	mux.HandleFunc("GET /{owner}/{repo}/releases/tag/{tag}", g.handleWebReleaseTag)
	mux.HandleFunc("GET /{owner}/{repo}/releases/assets/{assetId}", g.handleWebDownloadReleaseAsset)
	mux.HandleFunc("GET /{owner}/{repo}/runs/{checkRunId}", g.handleWebCheckRun)
	return mux
}

func (g *GitHubServer) webBaseURL() string {
	if strings.TrimSpace(g.WebURL) != "" {
		return strings.TrimRight(g.WebURL, "/")
	}
	return "https://" + g.sourceHost
}

func (g *GitHubServer) webURL(p string) string {
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return g.webBaseURL() + p
}

func (g *GitHubServer) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	redirectURI := strings.TrimSpace(r.URL.Query().Get("redirect_uri"))
	state := r.URL.Query().Get("state")
	if redirectURI == "" {
		redirectURI = g.defaultCallbackURL()
	}
	if redirectURI == "" {
		http.Error(w, "missing redirect_uri", http.StatusBadRequest)
		return
	}
	code := "gho_code_" + randomHexToken(8)
	g.mu.Lock()
	g.oauthCodes[code] = "emu-user"
	g.mu.Unlock()

	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (g *GitHubServer) handleOAuthAccessToken(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Code         string `json:"code"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Code == "" {
		if form, pErr := url.ParseQuery(string(raw)); pErr == nil {
			if body.ClientID == "" {
				body.ClientID = form.Get("client_id")
			}
			if body.ClientSecret == "" {
				body.ClientSecret = form.Get("client_secret")
			}
			if body.Code == "" {
				body.Code = form.Get("code")
			}
		}
	}
	if g.clientSecret != "" && body.ClientSecret != g.clientSecret {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "bad_verification_code", "error_description": "invalid client_secret"})
		return
	}
	g.mu.Lock()
	userLogin, ok := g.oauthCodes[body.Code]
	if ok {
		delete(g.oauthCodes, body.Code)
	}
	tok := "ghu_" + randomHexToken(12)
	if ok {
		g.tokens[tok] = ghTokenRecord{UserLogin: userLogin}
	}
	g.mu.Unlock()
	if !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"error": "bad_verification_code", "error_description": "unknown code"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"access_token": tok,
		"token_type":   "bearer",
		"scope":        "",
	})
}

func (g *GitHubServer) handleAppInstallNew(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	orgParam := strings.TrimSpace(r.URL.Query().Get("org"))
	var instID int64

	g.mu.Lock()
	if orgParam != "" {
		if existingID, ok := g.orgToInstall[strings.ToLower(orgParam)]; ok {
			instID = existingID
		} else {
			instID = g.nextIDLocked()
			g.installations[instID] = &ghInstallation{ID: instID, Login: orgParam, Type: "Organization", UserLogin: "emu-user"}
			g.orgToInstall[strings.ToLower(orgParam)] = instID
		}
	} else {
		var ids []int64
		for id := range g.installations {
			ids = append(ids, id)
		}
		if len(ids) == 0 {
			instID = g.nextIDLocked()
			g.installations[instID] = &ghInstallation{ID: instID, Login: "local-org", Type: "Organization", UserLogin: "emu-user"}
			g.orgToInstall["local-org"] = instID
		} else {
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			instID = ids[0]
		}
	}
	code := "gho_code_" + randomHexToken(8)
	g.oauthCodes[code] = "emu-user"
	g.mu.Unlock()

	cb := r.URL.Query().Get("redirect_uri")
	if cb == "" {
		cb = g.defaultCallbackURL()
	}
	if cb == "" {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"installation_id": instID,
			"setup_action":    "install",
			"code":            code,
			"state":           state,
		})
		return
	}
	u, err := url.Parse(cb)
	if err != nil {
		http.Error(w, "invalid callbackUrl", http.StatusInternalServerError)
		return
	}
	q := u.Query()
	q.Set("installation_id", strconv.FormatInt(instID, 10))
	q.Set("setup_action", "install")
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (g *GitHubServer) defaultCallbackURL() string {
	if g.callbackURL != "" {
		return g.callbackURL
	}
	if g.appOrigin != "" {
		return strings.TrimRight(g.appOrigin, "/") + "/settings/connections/github/callback"
	}
	return ""
}

// APIHandler serves GITHUB_API_URL endpoints.
func (g *GitHubServer) APIHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /app", g.handleGetApp)
	mux.HandleFunc("GET /app/installations/{id}", g.handleGetInstallation)
	mux.HandleFunc("POST /app/installations/{id}/access_tokens", g.handleCreateInstallationToken)
	mux.HandleFunc("GET /user/installations", g.handleListUserInstallations)
	mux.HandleFunc("GET /installation/repositories", g.handleListInstallationRepos)
	mux.HandleFunc("POST /orgs/{org}/repos", g.handleCreateOrgRepo)
	mux.HandleFunc("GET /repos/{owner}/{repo}", g.handleGetRepo)
	mux.HandleFunc("PUT /repos/{owner}/{repo}/immutable-releases", g.handleImmutableReleases)
	mux.HandleFunc("PUT /repos/{owner}/{repo}/branches/{branch}/protection", g.handleBranchProtection)
	mux.HandleFunc("GET /repos/{owner}/{repo}/branches/{branch}/protection", g.handleGetBranchProtection)
	mux.HandleFunc("DELETE /repos/{owner}/{repo}/branches/{branch}/protection", g.handleDeleteBranchProtection)
	mux.HandleFunc("GET /repos/{owner}/{repo}/contents/{path...}", g.handleGetContents)
	mux.HandleFunc("PUT /repos/{owner}/{repo}/contents/{path...}", g.handlePutContents)
	mux.HandleFunc("DELETE /repos/{owner}/{repo}/contents/{path...}", g.handleDeleteContents)
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/ref/heads/{branch...}", g.handleGetBranchRef)
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/git/refs/heads/{branch...}", g.handleUpdateBranchRef)
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/refs", g.handleCreateRef)
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/commits/{sha}", g.handleGetGitCommit)
	mux.HandleFunc("GET /repos/{owner}/{repo}/compare/{basehead...}", g.handleCompareCommits)
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/commits", g.handleCreateGitCommit)
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/trees/{sha}", g.handleGetGitTree)
	mux.HandleFunc("POST /repos/{owner}/{repo}/git/trees", g.handleCreateGitTree)
	mux.HandleFunc("GET /repos/{owner}/{repo}/git/blobs/{sha}", g.handleGetGitBlob)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls", g.handleListPulls)
	mux.HandleFunc("POST /repos/{owner}/{repo}/pulls", g.handleCreatePull)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}", g.handleGetPull)
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/pulls/{number}", g.handlePatchPull)
	mux.HandleFunc("PUT /repos/{owner}/{repo}/pulls/{number}/merge", g.handleMergePull)
	mux.HandleFunc("POST /repos/{owner}/{repo}/merges", g.handleMergeBranch)
	mux.HandleFunc("POST /graphql", g.handleGraphQL)
	mux.HandleFunc("POST /repos/{owner}/{repo}/check-runs", g.handleCreateCheckRun)
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/check-runs/{checkRunId}", g.handleUpdateCheckRun)
	mux.HandleFunc("GET /repos/{owner}/{repo}/check-runs/{checkRunId}/annotations", g.handleListCheckRunAnnotations)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs", g.handleListWorkflowRuns)
	mux.HandleFunc("POST /repos/{owner}/{repo}/actions/workflows/{workflowId}/dispatches", g.handleWorkflowDispatch)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{runId}", g.handleGetWorkflowRun)
	mux.HandleFunc("POST /repos/{owner}/{repo}/actions/runs/{runId}/rerun", g.handleRerunWorkflowRun)
	mux.HandleFunc("GET /repos/{owner}/{repo}/commits/{ref}/check-runs", g.handleListCommitCheckRuns)
	mux.HandleFunc("GET /repos/{owner}/{repo}/pulls/{number}/commits", g.handleListPullCommits)
	mux.HandleFunc("GET /repos/{owner}/{repo}/commits", g.handleListCommits)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{runId}/jobs", g.handleListWorkflowRunJobs)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/jobs/{jobId}/logs", g.handleGetWorkflowJobLogs)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{runId}/logs", g.handleDownloadWorkflowRunLogs)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/runs/{runId}/artifacts", g.handleListRunArtifacts)
	mux.HandleFunc("GET /repos/{owner}/{repo}/actions/artifacts/{artifactId}/zip", g.handleDownloadArtifactZip)
	mux.HandleFunc("GET /repos/{owner}/{repo}/releases", g.handleListReleases)
	mux.HandleFunc("POST /repos/{owner}/{repo}/releases", g.handleCreateRelease)
	mux.HandleFunc("PATCH /repos/{owner}/{repo}/releases/{releaseId}", g.handlePatchRelease)
	mux.HandleFunc("GET /repos/{owner}/{repo}/releases/tags/{tag}", g.handleGetReleaseByTag)
	mux.HandleFunc("POST /repos/{owner}/{repo}/releases/{releaseId}/assets", g.handleUploadReleaseAsset)
	mux.HandleFunc("GET /repos/{owner}/{repo}/releases/assets/{assetId}", g.handleDownloadReleaseAsset)
	return mux
}

func (g *GitHubServer) verifyAppJWTIssuer(r *http.Request) (string, bool) {
	tokStr, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(tokStr) == "" {
		return "", false
	}
	parser := jwt.NewParser()
	unverifiedTok, _, err := parser.ParseUnverified(tokStr, jwt.MapClaims{})
	if err != nil {
		return "", false
	}
	unverifiedClaims, ok := unverifiedTok.Claims.(jwt.MapClaims)
	if !ok {
		return "", false
	}
	iss, _ := unverifiedClaims["iss"].(string)

	g.mu.RLock()
	known := g.isKnownAppLocked(iss)
	var verifyKey *rsa.PublicKey
	if ea := g.extraApps[iss]; ea != nil && ea.PubKey != nil {
		verifyKey = ea.PubKey
	} else {
		verifyKey = g.appPubKey
	}
	g.mu.RUnlock()
	if !known {
		return "", false
	}
	if verifyKey == nil {
		// Unverified parse only when consumer omitted privateKey in manifest.
		return iss, true
	}
	tok, err := jwt.Parse(tokStr, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodRS256.Alg() {
			return nil, fmt.Errorf("unexpected alg %s", t.Method.Alg())
		}
		return verifyKey, nil
	})
	if err != nil || !tok.Valid {
		return "", false
	}
	return iss, true
}

func (g *GitHubServer) isKnownAppLocked(appID string) bool {
	if appID == "" {
		return false
	}
	if appID == g.appID {
		return true
	}
	if _, ok := g.extraApps[appID]; ok {
		return true
	}
	if _, ok := g.appAccess[appID]; ok {
		return true
	}
	for _, inst := range g.installations {
		for _, a := range inst.AllowedApps {
			if a == appID {
				return true
			}
		}
	}
	for _, repo := range g.repos {
		for _, a := range repo.AllowedApps {
			if a == appID {
				return true
			}
		}
	}
	return false
}

func (g *GitHubServer) isRepoAllowedForAppLocked(appID string, repo *ghRepository) bool {
	if repo == nil {
		return true
	}
	if appID == "" {
		appID = g.appID
	}
	key := strings.ToLower(repo.FullName)
	if rec := g.appAccess[appID]; rec != nil {
		if v, explicit := rec.Repos[key]; explicit {
			return v
		}
		if rec.AllRepos {
			if rec.InstallationID == 0 || rec.InstallationID == repo.InstallationID {
				return true
			}
		}
		return false
	}
	if len(repo.AllowedApps) > 0 {
		for _, a := range repo.AllowedApps {
			if a == appID {
				return true
			}
		}
		return false
	}
	if inst := g.installations[repo.InstallationID]; inst != nil && len(inst.AllowedApps) > 0 {
		for _, a := range inst.AllowedApps {
			if a == appID {
				return true
			}
		}
		return false
	}
	return true
}

func (g *GitHubServer) authorizeToken(r *http.Request, repo *ghRepository) (ghTokenRecord, bool) {
	tokStr, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || strings.TrimSpace(tokStr) == "" {
		return ghTokenRecord{}, false
	}
	g.mu.RLock()
	rec, found := g.tokens[tokStr]
	if !found {
		g.mu.RUnlock()
		return ghTokenRecord{}, false
	}
	if !rec.ExpiresAt.IsZero() && !time.Now().UTC().Before(rec.ExpiresAt) {
		g.mu.RUnlock()
		return ghTokenRecord{}, false
	}
	if repo != nil {
		if rec.Scoped {
			allowed := false
			for _, id := range rec.RepoIDs {
				if id == repo.ID {
					allowed = true
					break
				}
			}
			if !allowed {
				g.mu.RUnlock()
				return rec, false
			}
		}
		if !rec.IsActions && !g.isRepoAllowedForAppLocked(rec.AppID, repo) {
			g.mu.RUnlock()
			return rec, false
		}
	}
	g.mu.RUnlock()
	return rec, true
}

func (g *GitHubServer) mintActionsTokenLockedSafe(instID int64, repoIDs []int64) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	tok := "ghs_" + randomHexToken(12)
	g.tokens[tok] = ghTokenRecord{
		InstallationID: instID,
		AppID:          g.appID,
		Scoped:         true,
		IsActions:      true,
		RepoIDs:        append([]int64(nil), repoIDs...),
	}
	return tok
}

func (g *GitHubServer) mintInstallationTokenLocked(instID int64, appID string, scoped bool, repoIDs []int64, perms map[string]string, ttl time.Duration) (string, time.Time) {
	if appID == "" {
		appID = g.appID
	}
	if ttl <= 0 {
		ttl = g.defaultTokenTTL
		if ttl <= 0 {
			ttl = time.Hour
		}
	}
	var permsCopy map[string]string
	if len(perms) > 0 {
		permsCopy = make(map[string]string, len(perms))
		for k, v := range perms {
			permsCopy[strings.ToLower(strings.TrimSpace(k))] = strings.ToLower(strings.TrimSpace(v))
		}
	}
	expAt := time.Now().UTC().Add(ttl)
	tok := "ghs_" + randomHexToken(12)
	g.tokens[tok] = ghTokenRecord{
		InstallationID: instID,
		AppID:          appID,
		Scoped:         scoped,
		RepoIDs:        append([]int64(nil), repoIDs...),
		Permissions:    permsCopy,
		ExpiresAt:      expAt,
	}
	return tok, expAt
}

func (g *GitHubServer) mintInstallationTokenLockedSafe(instID int64, appID string, scoped bool, repoIDs []int64, perms map[string]string) (string, time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.mintInstallationTokenLocked(instID, appID, scoped, repoIDs, perms, 0)
}

func (g *GitHubServer) lookupRepo(owner, repo string) (*ghRepository, bool) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	r, ok := g.repos[strings.ToLower(owner+"/"+repo)]
	return r, ok
}

func (g *GitHubServer) handleGetApp(w http.ResponseWriter, r *http.Request) {
	iss, ok := g.verifyAppJWTIssuer(r)
	if !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "invalid App JWT"})
		return
	}
	id := g.appID
	slug := g.slug
	g.mu.RLock()
	if ea := g.extraApps[iss]; ea != nil {
		id = ea.AppID
		slug = ea.Slug
	}
	g.mu.RUnlock()
	writeJSONResp(w, http.StatusOK, map[string]any{
		"id":     id,
		"slug":   slug,
		"events": []string{"release", "pull_request", "workflow_run", "check_run"},
		"permissions": map[string]string{
			"administration": "write",
			"workflows":      "write",
			"actions":        "read",
			"checks":         "write",
			"contents":       "write",
			"pull_requests":  "write",
			"metadata":       "read",
		},
	})
}

func (g *GitHubServer) handleGetInstallation(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.verifyAppJWTIssuer(r); !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "invalid App JWT"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "invalid installation id"})
		return
	}
	g.mu.RLock()
	inst, ok := g.installations[id]
	g.mu.RUnlock()
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "installation not found"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"id":           inst.ID,
		"account":      map[string]string{"login": inst.Login, "type": inst.Type},
		"suspended_at": nil,
	})
}

func (g *GitHubServer) handleCreateInstallationToken(w http.ResponseWriter, r *http.Request) {
	appID, ok := g.verifyAppJWTIssuer(r)
	if !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "invalid App JWT"})
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "invalid installation id"})
		return
	}
	var body struct {
		RepositoryIDs []int64           `json:"repository_ids"`
		Repositories  []string          `json:"repositories"`
		Permissions   map[string]string `json:"permissions"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	g.mu.RLock()
	inst, ok := g.installations[id]
	if !ok {
		g.mu.RUnlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "installation not found"})
		return
	}
	// Resolve requested repositories and enforce per-app / installation ACLs.
	var requested []int64
	requested = append(requested, body.RepositoryIDs...)
	for _, rName := range body.Repositories {
		key := strings.ToLower(strings.TrimSpace(rName))
		if !strings.Contains(key, "/") {
			key = strings.ToLower(inst.Login + "/" + strings.TrimSpace(rName))
		}
		if rp, exists := g.repos[key]; exists {
			requested = append(requested, rp.ID)
		} else {
			g.mu.RUnlock()
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": fmt.Sprintf("repository %q not found on installation %d", rName, id)})
			return
		}
	}
	scoped := len(requested) > 0
	var granted []int64
	if len(requested) > 0 {
		for _, rid := range requested {
			rp := g.reposByID[rid]
			if rp == nil || rp.InstallationID != id || !g.isRepoAllowedForAppLocked(appID, rp) {
				g.mu.RUnlock()
				writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
				return
			}
			granted = append(granted, rid)
		}
	}
	g.mu.RUnlock()

	tok, expAt := g.mintInstallationTokenLockedSafe(id, appID, scoped, granted, body.Permissions)
	resp := map[string]any{
		"token":      tok,
		"expires_at": expAt.Format(time.RFC3339),
	}
	if len(body.Permissions) > 0 {
		resp["permissions"] = body.Permissions
	}
	writeJSONResp(w, http.StatusCreated, resp)
}

func (g *GitHubServer) handleListUserInstallations(w http.ResponseWriter, r *http.Request) {
	if _, ok := g.authorizeToken(r, nil); !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	g.mu.RLock()
	list := []map[string]any{}
	for _, inst := range g.installations {
		list = append(list, map[string]any{
			"id":      inst.ID,
			"account": map[string]string{"login": inst.Login, "type": inst.Type},
		})
	}
	g.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i]["id"].(int64) < list[j]["id"].(int64) })
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(list), "installations": list})
}

func (g *GitHubServer) handleListInstallationRepos(w http.ResponseWriter, r *http.Request) {
	rec, ok := g.authorizeToken(r, nil)
	if !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	var tokenAllowed map[int64]bool
	if rec.Scoped {
		tokenAllowed = make(map[int64]bool, len(rec.RepoIDs))
		for _, id := range rec.RepoIDs {
			tokenAllowed[id] = true
		}
	}
	g.mu.RLock()
	list := []map[string]any{}
	for _, repo := range g.reposByID {
		if rec.InstallationID > 0 && repo.InstallationID != rec.InstallationID {
			continue
		}
		if tokenAllowed != nil && !tokenAllowed[repo.ID] {
			continue
		}
		if !g.isRepoAllowedForAppLocked(rec.AppID, repo) {
			continue
		}
		list = append(list, g.repoJSON(repo))
	}
	g.mu.RUnlock()
	sort.Slice(list, func(i, j int) bool { return list[i]["id"].(int64) < list[j]["id"].(int64) })
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(list), "repositories": list})
}

func (g *GitHubServer) repoJSON(repo *ghRepository) map[string]any {
	return map[string]any{
		"id":             repo.ID,
		"node_id":        repo.NodeID,
		"name":           repo.Name,
		"full_name":      repo.FullName,
		"html_url":       g.webURL("/" + repo.FullName),
		"default_branch": repo.DefaultBranch,
		"private":        repo.Private,
	}
}

func (g *GitHubServer) handleCreateOrgRepo(w http.ResponseWriter, r *http.Request) {
	rec, ok := g.authorizeToken(r, nil)
	if !ok {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	org := strings.TrimSpace(r.PathValue("org"))
	var body struct {
		Name        string `json:"name"`
		Private     bool   `json:"private"`
		AutoInit    bool   `json:"auto_init"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "repository name is required"})
		return
	}
	name := strings.TrimSpace(body.Name)
	fullName := org + "/" + name
	key := strings.ToLower(fullName)

	g.mu.Lock()
	if _, exists := g.repos[key]; exists {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Repository creation failed: name already exists on this account"})
		return
	}
	instID, ok := g.orgToInstall[strings.ToLower(org)]
	if !ok {
		instID = rec.InstallationID
	}
	if rec.InstallationID > 0 && instID != rec.InstallationID {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "installation does not belong to organisation"})
		return
	}
	bareDir := filepath.Join(g.baseDir, "repos", org, name+".git")
	if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if _, err := g.gitStdout("", "init", "--bare", "--initial-branch=main", bareDir); err != nil {
		// Fallback for older git without --initial-branch
		if _, err2 := g.gitStdout("", "init", "--bare", bareDir); err2 != nil {
			g.mu.Unlock()
			writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err2.Error()})
			return
		}
		_, _ = g.gitStdout(bareDir, "symbolic-ref", "HEAD", "refs/heads/main")
	}

	if body.AutoInit {
		if _, _, err := g.commitSingleFile(bareDir, "main", "README.md", fmt.Sprintf("# %s\n", name), "Initial commit", true); err != nil {
			g.mu.Unlock()
			writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
	}

	var repoAllowedApps []string
	if inst := g.installations[instID]; inst != nil && len(inst.AllowedApps) > 0 {
		repoAllowedApps = append([]string(nil), inst.AllowedApps...)
	}
	id := g.nextIDLocked()
	repo := &ghRepository{
		ID:             id,
		NodeID:         fmt.Sprintf("R_kakt%d", id),
		Name:           name,
		FullName:       fullName,
		HTMLURL:        g.webURL("/" + fullName),
		DefaultBranch:  "main",
		Private:        body.Private,
		Description:    body.Description,
		InstallationID: instID,
		AllowedApps:    repoAllowedApps,
		BareDir:        bareDir,
	}
	_ = ensureBareRepoHookAndRules(bareDir, nil)
	g.repos[key] = repo
	g.reposByID[id] = repo
	g.grantRepoAppAccessLocked(repoAllowedApps, key, instID)
	_ = g.saveStateLocked()
	g.mu.Unlock()

	writeJSONResp(w, http.StatusCreated, g.repoJSON(repo))
}

func (g *GitHubServer) handleGetRepo(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	writeJSONResp(w, http.StatusOK, g.repoJSON(repo))
}

func (g *GitHubServer) handleImmutableReleases(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	g.mu.Lock()
	repo.ImmutableRelease = true
	g.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (g *GitHubServer) handleBranchProtection(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	branch := strings.TrimSpace(r.PathValue("branch"))
	if branch == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "branch is required"})
		return
	}
	var body struct {
		AllowForcePushes *bool `json:"allow_force_pushes"`
		AllowDeletions   *bool `json:"allow_deletions"`
		LockBranch       *bool `json:"lock_branch"`
		Restrictions     *struct {
			Apps []string `json:"apps"`
		} `json:"restrictions"`
		AllowedApps          []string `json:"allowed_apps"`
		RequiredStatusChecks *struct {
			Strict   bool     `json:"strict"`
			Contexts []string `json:"contexts"`
		} `json:"required_status_checks"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	var allowedApps []string
	if body.Restrictions != nil && len(body.Restrictions.Apps) > 0 {
		allowedApps = append(allowedApps, body.Restrictions.Apps...)
	} else if len(body.AllowedApps) > 0 {
		allowedApps = append(allowedApps, body.AllowedApps...)
	}
	rule := GitHubBranchProtectionRule{
		Pattern:         branch,
		AllowForcePush:  body.AllowForcePushes != nil && *body.AllowForcePushes,
		AllowDeletion:   body.AllowDeletions != nil && *body.AllowDeletions,
		PushPermissions: "write",
		AllowedApps:     allowedApps,
	}
	if body.RequiredStatusChecks != nil {
		rule.StrictChecks = body.RequiredStatusChecks.Strict
		rule.RequiredChecks = append([]string{}, body.RequiredStatusChecks.Contexts...)
	}
	if body.LockBranch != nil && *body.LockBranch {
		rule.PushPermissions = "__locked__"
	}

	g.mu.Lock()
	replaced := false
	for i := range repo.BranchRules {
		if repo.BranchRules[i].Pattern == branch {
			repo.BranchRules[i] = rule
			replaced = true
			break
		}
	}
	if !replaced {
		repo.BranchRules = append(repo.BranchRules, rule)
	}
	_ = ensureBareRepoHookAndRules(repo.BareDir, repo.BranchRules)
	_ = g.saveStateLocked()
	g.mu.Unlock()

	resp := map[string]any{
		"enabled":            true,
		"branch":             branch,
		"allow_force_pushes": map[string]bool{"enabled": rule.AllowForcePush},
		"allow_deletions":    map[string]bool{"enabled": rule.AllowDeletion},
	}
	if len(rule.AllowedApps) > 0 {
		resp["restrictions"] = map[string]any{"apps": rule.AllowedApps}
	}
	addRequiredStatusChecks(resp, rule)
	writeJSONResp(w, http.StatusOK, resp)
}

func addRequiredStatusChecks(resp map[string]any, rule GitHubBranchProtectionRule) {
	if rule.StrictChecks || len(rule.RequiredChecks) > 0 {
		resp["required_status_checks"] = map[string]any{"strict": rule.StrictChecks, "contexts": rule.RequiredChecks}
	}
}

func (g *GitHubServer) handleGetBranchProtection(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	branch := strings.TrimSpace(r.PathValue("branch"))
	g.mu.RLock()
	var found *GitHubBranchProtectionRule
	for i := range repo.BranchRules {
		if repo.BranchRules[i].Pattern == branch {
			cp := repo.BranchRules[i]
			found = &cp
			break
		}
	}
	g.mu.RUnlock()
	if found == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Branch not protected"})
		return
	}
	resp := map[string]any{
		"enabled":            true,
		"branch":             branch,
		"allow_force_pushes": map[string]bool{"enabled": found.AllowForcePush},
		"allow_deletions":    map[string]bool{"enabled": found.AllowDeletion},
	}
	if len(found.AllowedApps) > 0 {
		resp["restrictions"] = map[string]any{"apps": found.AllowedApps}
	}
	addRequiredStatusChecks(resp, *found)
	writeJSONResp(w, http.StatusOK, resp)
}

func (g *GitHubServer) handleDeleteBranchProtection(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	branch := strings.TrimSpace(r.PathValue("branch"))
	g.mu.Lock()
	filtered := repo.BranchRules[:0]
	for _, rule := range repo.BranchRules {
		if rule.Pattern != branch {
			filtered = append(filtered, rule)
		}
	}
	repo.BranchRules = filtered
	_ = ensureBareRepoHookAndRules(repo.BareDir, repo.BranchRules)
	_ = g.saveStateLocked()
	g.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (g *GitHubServer) handleGetContents(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	path := strings.TrimPrefix(r.PathValue("path"), "/")
	ref := r.URL.Query().Get("ref")
	if ref == "" {
		ref = repo.DefaultBranch
	}
	shaOut, err := g.gitStdout(repo.BareDir, "rev-parse", ref+":"+path)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	blobSHA := strings.TrimSpace(shaOut)
	raw, err := g.gitStdoutRaw(repo.BareDir, "cat-file", "blob", blobSHA)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if strings.Contains(r.Header.Get("Accept"), "raw") {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"name":     filepath.Base(path),
		"path":     path,
		"sha":      blobSHA,
		"encoding": "base64",
		"content":  base64.StdEncoding.EncodeToString(raw),
	})
}

func (g *GitHubServer) handlePutContents(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	rec, authOK := g.authorizeToken(r, repo)
	if !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	path := strings.TrimPrefix(r.PathValue("path"), "/")
	var body struct {
		Message string `json:"message"`
		Content string `json:"content"`
		SHA     string `json:"sha"`
		Branch  string `json:"branch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	branch := body.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if okWrite, status, msg := g.authorizeBranchWrite(repo, rec, branch, false, false); !okWrite {
		writeJSONResp(w, status, map[string]string{"message": msg})
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(body.Content, "\n", ""))
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "invalid base64 content"})
		return
	}
	if existingSHAOut, rErr := g.gitStdout(repo.BareDir, "rev-parse", branch+":"+path); rErr == nil {
		if body.SHA == "" || strings.TrimSpace(existingSHAOut) != body.SHA {
			writeJSONResp(w, http.StatusConflict, map[string]string{"message": "sha does not match existing file"})
			return
		}
	}

	g.mu.Lock()
	beforeSHA, _ := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+branch)
	beforeSHA = strings.TrimSpace(beforeSHA)
	commitSHA, blobSHA, err := g.commitSingleFile(repo.BareDir, branch, path, string(decoded), body.Message, false)
	g.mu.Unlock()
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}

	if branch == repo.DefaultBranch {
		g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
			EventName: "push",
			HeadSHA:   commitSHA,
			BeforeSHA: beforeSHA,
			RefName:   branch,
		})
	}

	writeJSONResp(w, http.StatusCreated, map[string]any{
		"content": map[string]any{"name": filepath.Base(path), "path": path, "sha": blobSHA},
		"commit":  map[string]any{"sha": commitSHA},
	})
}

// handleDeleteContents is GitHub's "delete a file": the file's current blob sha is required (409 when it does not
// match, 404 when the file is absent), and the removal is one commit on the branch.
func (g *GitHubServer) handleDeleteContents(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	rec, authOK := g.authorizeToken(r, repo)
	if !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	path := strings.TrimPrefix(r.PathValue("path"), "/")
	var body struct {
		Message string `json:"message"`
		SHA     string `json:"sha"`
		Branch  string `json:"branch"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	if body.Message == "" || body.SHA == "" {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "message and sha are required"})
		return
	}
	branch := body.Branch
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if okWrite, status, msg := g.authorizeBranchWrite(repo, rec, branch, false, false); !okWrite {
		writeJSONResp(w, status, map[string]string{"message": msg})
		return
	}
	existing, err := g.gitStdout(repo.BareDir, "rev-parse", branch+":"+path)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if strings.TrimSpace(existing) != body.SHA {
		writeJSONResp(w, http.StatusConflict, map[string]string{"message": "sha does not match existing file"})
		return
	}

	g.mu.Lock()
	beforeSHA, _ := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+branch)
	beforeSHA = strings.TrimSpace(beforeSHA)
	commitSHA, err := g.commitRemovedFile(repo.BareDir, branch, path, body.Message)
	g.mu.Unlock()
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if branch == repo.DefaultBranch {
		g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{EventName: "push", HeadSHA: commitSHA, BeforeSHA: beforeSHA, RefName: branch})
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"content": nil, "commit": map[string]any{"sha": commitSHA}})
}

// indexRemoval is the `git update-index --index-info` line that removes path from an index: mode 0 and the null
// object ID, which works in a bare repository.
func indexRemoval(path string) string {
	return "0 0000000000000000000000000000000000000000\t" + path + "\n"
}

// commitRemovedFile commits the branch's tree without path, on top of the branch head.
func (g *GitHubServer) commitRemovedFile(bareDir, branch, path, message string) (string, error) {
	idxFile, err := os.CreateTemp(filepath.Join(g.baseDir, "work"), "cidx-*")
	if err != nil {
		return "", err
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	_ = os.Remove(idxPath)
	defer os.Remove(idxPath)
	idxEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	headOut, err := g.gitWithEnv(bareDir, idxEnv, "", "rev-parse", "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	parent := strings.TrimSpace(headOut)
	if _, err := g.gitWithEnv(bareDir, idxEnv, "", "read-tree", parent+"^{tree}"); err != nil {
		return "", err
	}
	// --index-info, not --force-remove: a bare repository has no work tree, which --force-remove requires.
	if _, err := g.gitWithEnv(bareDir, idxEnv, indexRemoval(path), "update-index", "--index-info"); err != nil {
		return "", err
	}
	treeOut, err := g.gitWithEnv(bareDir, idxEnv, "", "write-tree")
	if err != nil {
		return "", err
	}
	commitOut, err := g.gitWithEnv(bareDir, idxEnv, "", "commit-tree", strings.TrimSpace(treeOut), "-p", parent, "-m", message)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(commitOut)
	if _, err := g.gitWithEnv(bareDir, idxEnv, "", "update-ref", "refs/heads/"+branch, commit, parent); err != nil {
		return "", err
	}
	return commit, nil
}

func (g *GitHubServer) handleGetBranchRef(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	branch := r.PathValue("branch")
	sha, err := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+branch)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"ref":    "refs/heads/" + branch,
		"object": map[string]any{"sha": strings.TrimSpace(sha), "type": "commit"},
	})
}

func (g *GitHubServer) handleCreateRef(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	rec, authOK := g.authorizeToken(r, repo)
	if !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Ref string `json:"ref"`
		SHA string `json:"sha"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Ref == "" || body.SHA == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "ref and sha required"})
		return
	}
	if strings.HasPrefix(body.Ref, "refs/heads/") {
		branch := strings.TrimPrefix(body.Ref, "refs/heads/")
		if okWrite, status, msg := g.authorizeBranchWrite(repo, rec, branch, false, false); !okWrite {
			writeJSONResp(w, status, map[string]string{"message": msg})
			return
		}
	}
	if _, err := g.gitStdout(repo.BareDir, "update-ref", body.Ref, body.SHA); err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]any{
		"ref":    body.Ref,
		"object": map[string]any{"sha": body.SHA, "type": "commit"},
	})
}

func (g *GitHubServer) handleUpdateBranchRef(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	rec, authOK := g.authorizeToken(r, repo)
	if !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	branch := r.PathValue("branch")
	var body struct {
		SHA   string `json:"sha"`
		Force bool   `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.SHA == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "sha required"})
		return
	}
	ref := "refs/heads/" + branch
	beforeOut, _ := g.gitStdout(repo.BareDir, "rev-parse", ref)
	beforeSHA := strings.TrimSpace(beforeOut)
	isNonFF := false
	if beforeSHA != "" {
		if _, err := g.gitStdout(repo.BareDir, "merge-base", "--is-ancestor", beforeSHA, body.SHA); err != nil {
			isNonFF = true
		}
	}
	if okWrite, status, msg := g.authorizeBranchWrite(repo, rec, branch, isNonFF, false); !okWrite {
		writeJSONResp(w, status, map[string]string{"message": msg})
		return
	}
	if !body.Force && isNonFF {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "Update is not a fast forward"})
		return
	}
	if _, err := g.gitStdout(repo.BareDir, "update-ref", ref, body.SHA); err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}

	// Update any open PR targeting this head branch and trigger pull_request/push workflows.
	g.mu.RLock()
	var matchedPRs []*ghPullRequest
	for _, pr := range g.pulls[strings.ToLower(repo.FullName)] {
		if pr.State == "open" && pr.HeadRef == branch {
			matchedPRs = append(matchedPRs, pr)
		}
	}
	g.mu.RUnlock()
	for _, pr := range matchedPRs {
		g.mu.Lock()
		pr.HeadSHA = body.SHA
		g.mu.Unlock()
		baseSHAOut, _ := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+pr.BaseRef)
		baseSHA := strings.TrimSpace(baseSHAOut)
		mergeSHA, mergeable, mErr := g.computePullRequestMergeCommit(repo.BareDir, pr.Number, baseSHA, pr.HeadSHA)
		g.mu.Lock()
		mCopy := mergeable
		pr.Mergeable = &mCopy
		g.mu.Unlock()
		g.emitPullRequestWebhook("synchronize", repo, pr)
		if mErr == nil && mergeable && mergeSHA != "" {
			g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
				EventName: "pull_request",
				HeadSHA:   pr.HeadSHA,
				MergeSHA:  mergeSHA,
				BaseSHA:   baseSHA,
				PRNumber:  pr.Number,
				PRBranch:  pr.HeadRef,
				RefName:   pr.BaseRef,
			})
		}
	}
	if branch == repo.DefaultBranch {
		g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
			EventName: "push",
			HeadSHA:   body.SHA,
			BeforeSHA: beforeSHA,
			RefName:   branch,
		})
	}

	writeJSONResp(w, http.StatusOK, map[string]any{
		"ref":    ref,
		"object": map[string]any{"sha": body.SHA, "type": "commit"},
	})
}

func (g *GitHubServer) handleGetGitCommit(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	sha := r.PathValue("sha")
	treeOut, err := g.gitStdout(repo.BareDir, "rev-parse", sha+"^{tree}")
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	// `rev-list --parents -n 1` prints the commit followed by its parents, in order (first parent first), as
	// GitHub's `parents` lists them.
	parentsOut, err := g.gitStdout(repo.BareDir, "rev-list", "--parents", "-n", "1", sha)
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	parents := []map[string]string{}
	for _, p := range strings.Fields(parentsOut)[1:] {
		parents = append(parents, map[string]string{
			"sha":      p,
			"html_url": g.webURL(fmt.Sprintf("/%s/commit/%s", repo.FullName, p)),
		})
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"sha":      sha,
		"html_url": g.webURL(fmt.Sprintf("/%s/commit/%s", repo.FullName, sha)),
		"tree":     map[string]string{"sha": strings.TrimSpace(treeOut)},
		"parents":  parents,
	})
}

// handleCompareCommits is GitHub's "Compare two commits" (`<base>...<head>`): where the two parted, and
// how many commits each holds that the other lacks.
func (g *GitHubServer) handleCompareCommits(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	notFound := func() { writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"}) }
	base, head, ok := strings.Cut(r.PathValue("basehead"), "...")
	if !ok || base == "" || head == "" || strings.HasPrefix(base, "-") || strings.HasPrefix(head, "-") {
		notFound()
		return
	}
	mergeBase, err := g.gitStdout(repo.BareDir, "merge-base", base, head)
	if err != nil {
		notFound()
		return
	}
	counts, err := g.gitStdout(repo.BareDir, "rev-list", "--left-right", "--count", base+"..."+head)
	if err != nil {
		notFound()
		return
	}
	var behind, ahead int
	if _, err := fmt.Sscan(counts, &behind, &ahead); err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	status := "identical"
	switch {
	case ahead > 0 && behind > 0:
		status = "diverged"
	case ahead > 0:
		status = "ahead"
	case behind > 0:
		status = "behind"
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"status":            status,
		"ahead_by":          ahead,
		"behind_by":         behind,
		"total_commits":     ahead,
		"merge_base_commit": map[string]any{"sha": strings.TrimSpace(mergeBase)},
	})
}

func (g *GitHubServer) handleCreateGitCommit(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Message string   `json:"message"`
		Tree    string   `json:"tree"`
		Parents []string `json:"parents"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Tree == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "tree required"})
		return
	}
	args := []string{"commit-tree", body.Tree}
	for _, p := range body.Parents {
		args = append(args, "-p", p)
	}
	args = append(args, "-m", body.Message)
	sha, err := g.gitStdout(repo.BareDir, args...)
	if err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]any{
		"sha":  strings.TrimSpace(sha),
		"tree": map[string]string{"sha": body.Tree},
	})
}

func (g *GitHubServer) handleGetGitTree(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	sha := r.PathValue("sha")
	args := []string{"ls-tree"}
	if r.URL.Query().Get("recursive") == "1" {
		args = append(args, "-r")
	}
	args = append(args, sha)
	out, err := g.gitStdout(repo.BareDir, args...)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	entries := []map[string]string{}
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if line == "" {
			continue
		}
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) < 3 {
			continue
		}
		entries = append(entries, map[string]string{
			"mode": fields[0],
			"type": fields[1],
			"sha":  fields[2],
			"path": path,
		})
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"sha": sha, "tree": entries, "truncated": false})
}

func (g *GitHubServer) handleCreateGitTree(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		BaseTree string `json:"base_tree"`
		Tree     []struct {
			Path    string  `json:"path"`
			Mode    string  `json:"mode"`
			Type    string  `json:"type"`
			Content *string `json:"content"`
			SHA     *string `json:"sha"`
		} `json:"tree"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}

	idxFile, err := os.CreateTemp(filepath.Join(g.baseDir, "work"), "idx-*")
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	_ = os.Remove(idxPath)
	defer os.Remove(idxPath)

	idxEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	if body.BaseTree != "" {
		if _, err := g.gitWithEnv(repo.BareDir, idxEnv, "", "read-tree", body.BaseTree); err != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
			return
		}
	}
	for _, entry := range body.Tree {
		p := strings.TrimPrefix(entry.Path, "/")
		if p == "" {
			continue
		}
		if entry.Content == nil && (entry.SHA == nil || *entry.SHA == "") {
			if _, err := g.gitWithEnv(repo.BareDir, idxEnv, indexRemoval(p), "update-index", "--index-info"); err != nil {
				writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
				return
			}
			continue
		}
		mode := entry.Mode
		if mode == "" {
			mode = "100644"
		}
		var blobSHA string
		if entry.Content != nil {
			out, err := g.gitWithEnv(repo.BareDir, idxEnv, *entry.Content, "hash-object", "-w", "--stdin")
			if err != nil {
				writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
				return
			}
			blobSHA = strings.TrimSpace(out)
		} else {
			blobSHA = *entry.SHA
		}
		if _, err := g.gitWithEnv(repo.BareDir, idxEnv, "", "update-index", "--add", "--cacheinfo", fmt.Sprintf("%s,%s,%s", mode, blobSHA, p)); err != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
			return
		}
	}
	treeSHA, err := g.gitWithEnv(repo.BareDir, idxEnv, "", "write-tree")
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	writeJSONResp(w, http.StatusCreated, map[string]any{"sha": strings.TrimSpace(treeSHA)})
}

func (g *GitHubServer) handleGetGitBlob(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	sha := r.PathValue("sha")
	raw, err := g.gitStdoutRaw(repo.BareDir, "cat-file", "blob", sha)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"sha":      sha,
		"size":     len(raw),
		"encoding": "base64",
		"content":  base64.StdEncoding.EncodeToString(raw),
	})
}

func (g *GitHubServer) handleListPulls(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	stateFilter := r.URL.Query().Get("state")
	headFilter := r.URL.Query().Get("head")
	if _, h, ok := strings.Cut(headFilter, ":"); ok {
		headFilter = h
	}
	g.mu.RLock()
	out := []map[string]any{}
	for _, pr := range g.pulls[strings.ToLower(repo.FullName)] {
		if stateFilter != "" && stateFilter != "all" && pr.State != stateFilter {
			continue
		}
		if headFilter != "" && pr.HeadRef != headFilter {
			continue
		}
		out = append(out, g.pullRequestJSON(pr))
	}
	g.mu.RUnlock()
	if out == nil {
		out = []map[string]any{}
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (g *GitHubServer) pullRequestJSON(pr *ghPullRequest) map[string]any {
	return map[string]any{
		"number":    pr.Number,
		"node_id":   pr.NodeID,
		"title":     pr.Title,
		"body":      pr.Body,
		"state":     pr.State,
		"draft":     pr.Draft,
		"merged":    pr.Merged,
		"mergeable": pr.Mergeable,
		"html_url":  g.webURL(fmt.Sprintf("/%s/pull/%d", pr.RepoFull, pr.Number)),
		"head":      map[string]any{"sha": pr.HeadSHA, "ref": pr.HeadRef},
		"base":      map[string]any{"ref": pr.BaseRef},
	}
}

func (g *GitHubServer) handleCreatePull(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
		Draft bool   `json:"draft"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Head == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "head required"})
		return
	}
	if body.Base == "" {
		body.Base = repo.DefaultBranch
	}
	headSHA, err := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+body.Head)
	if err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "head branch does not exist"})
		return
	}
	baseSHA, err := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+body.Base)
	if err != nil {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "base branch does not exist"})
		return
	}
	mergeable := true
	g.mu.Lock()
	repoKey := strings.ToLower(repo.FullName)
	if g.pulls[repoKey] == nil {
		g.pulls[repoKey] = map[int]*ghPullRequest{}
	}
	num := len(g.pulls[repoKey]) + 1
	nodeID := fmt.Sprintf("PR_kakt_%d_%d", repo.ID, num)
	pr := &ghPullRequest{
		Number:    num,
		NodeID:    nodeID,
		Title:     body.Title,
		Body:      body.Body,
		State:     "open",
		Draft:     body.Draft,
		Merged:    false,
		Mergeable: &mergeable,
		HeadRef:   body.Head,
		HeadSHA:   strings.TrimSpace(headSHA),
		BaseRef:   body.Base,
		HTMLURL:   g.webURL(fmt.Sprintf("/%s/pull/%d", repo.FullName, num)),
		RepoFull:  repo.FullName,
	}
	g.pulls[repoKey][num] = pr
	g.prByNodeID[nodeID] = pr
	g.mu.Unlock()

	baseSHATrimmed := strings.TrimSpace(baseSHA)
	mergeSHA, mergeable, mErr := g.computePullRequestMergeCommit(repo.BareDir, pr.Number, baseSHATrimmed, pr.HeadSHA)
	g.mu.Lock()
	mCopy := mergeable
	pr.Mergeable = &mCopy
	g.mu.Unlock()

	g.emitPullRequestWebhook("opened", repo, pr)
	if mErr == nil && mergeable && mergeSHA != "" {
		g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
			EventName: "pull_request",
			HeadSHA:   pr.HeadSHA,
			MergeSHA:  mergeSHA,
			BaseSHA:   baseSHATrimmed,
			PRNumber:  pr.Number,
			PRBranch:  pr.HeadRef,
			RefName:   pr.BaseRef,
		})
	}

	writeJSONResp(w, http.StatusCreated, g.pullRequestJSON(pr))
}

func (g *GitHubServer) handleGetPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	num, _ := strconv.Atoi(r.PathValue("number"))
	g.mu.RLock()
	pr := g.pulls[strings.ToLower(repo.FullName)][num]
	g.mu.RUnlock()
	if pr == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, g.pullRequestJSON(pr))
}

func (g *GitHubServer) handlePatchPull(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	num, _ := strconv.Atoi(r.PathValue("number"))
	var body struct {
		Title *string `json:"title"`
		Body  *string `json:"body"`
		State *string `json:"state"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	g.mu.Lock()
	pr := g.pulls[strings.ToLower(repo.FullName)][num]
	if pr == nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if body.Title != nil {
		pr.Title = *body.Title
	}
	if body.Body != nil {
		pr.Body = *body.Body
	}
	closedNow := false
	if body.State != nil && *body.State != pr.State {
		pr.State = *body.State
		if *body.State == "closed" {
			closedNow = true
		}
	}
	g.mu.Unlock()
	if closedNow {
		g.emitPullRequestWebhook("closed", repo, pr)
	}
	writeJSONResp(w, http.StatusOK, g.pullRequestJSON(pr))
}

func (g *GitHubServer) handleMergePull(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	num, _ := strconv.Atoi(r.PathValue("number"))
	var body struct {
		CommitTitle string `json:"commit_title"`
		SHA         string `json:"sha"`
		MergeMethod string `json:"merge_method"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	g.mu.Lock()
	pr := g.pulls[strings.ToLower(repo.FullName)][num]
	if pr == nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if pr.State != "open" || pr.Merged {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusMethodNotAllowed, map[string]string{"message": "Pull Request is not mergeable"})
		return
	}
	if body.SHA != "" && body.SHA != pr.HeadSHA {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusConflict, map[string]string{"message": "Head branch was modified"})
		return
	}
	beforeSHAOut, err := g.gitStdout(repo.BareDir, "rev-parse", "refs/heads/"+pr.BaseRef)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	beforeSHA := strings.TrimSpace(beforeSHAOut)
	headTreeOut, err := g.gitStdout(repo.BareDir, "rev-parse", pr.HeadSHA+"^{tree}")
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	msg := body.CommitTitle
	if msg == "" {
		msg = fmt.Sprintf("Merge pull request #%d from %s", pr.Number, pr.HeadRef)
	}
	mergeSHAOut, err := g.gitStdout(repo.BareDir, "commit-tree", strings.TrimSpace(headTreeOut), "-p", beforeSHA, "-p", pr.HeadSHA, "-m", msg)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	mergeSHA := strings.TrimSpace(mergeSHAOut)
	if _, err := g.gitStdout(repo.BareDir, "update-ref", "refs/heads/"+pr.BaseRef, mergeSHA); err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	pr.State = "closed"
	pr.Merged = true
	g.mu.Unlock()

	g.emitPullRequestWebhook("closed", repo, pr)
	g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
		EventName: "push",
		HeadSHA:   mergeSHA,
		BeforeSHA: beforeSHA,
		RefName:   pr.BaseRef,
	})

	writeJSONResp(w, http.StatusOK, map[string]any{
		"sha":     mergeSHA,
		"merged":  true,
		"message": "Pull Request successfully merged",
	})
}

// handleMergeBranch is GitHub's "Merge a branch" (POST /repos/{owner}/{repo}/merges): a three-way merge of head into
// base as a merge commit on base. 201 with the commit when merged, 204 when base already contains head, 409 on a
// conflict (base unchanged), 404 when either branch does not exist.
func (g *GitHubServer) handleMergeBranch(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Base          string `json:"base"`
		Head          string `json:"head"`
		CommitMessage string `json:"commit_message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Base == "" || body.Head == "" {
		writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": "base and head are required"})
		return
	}

	g.mu.Lock()
	baseOut, err := g.gitStdout(repo.BareDir, "rev-parse", "--verify", "refs/heads/"+body.Base)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Base does not exist"})
		return
	}
	headOut, err := g.gitStdout(repo.BareDir, "rev-parse", "--verify", body.Head+"^{commit}")
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Head does not exist"})
		return
	}
	baseSHA, headSHA := strings.TrimSpace(baseOut), strings.TrimSpace(headOut)

	// Nothing to merge: base already contains head.
	contained, err := g.gitExit(repo.BareDir, "merge-base", "--is-ancestor", headSHA, baseSHA)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if contained == 0 {
		g.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}

	treeOut, code, err := g.gitOutExit(repo.BareDir, "merge-tree", "--write-tree", "--no-messages", baseSHA, headSHA)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	if code == 1 {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusConflict, map[string]string{"message": "Merge conflict"})
		return
	}
	tree := strings.TrimSpace(strings.SplitN(treeOut, "\n", 2)[0])
	msg := body.CommitMessage
	if msg == "" {
		msg = fmt.Sprintf("Merge %s into %s", body.Head, body.Base)
	}
	mergeOut, err := g.gitStdout(repo.BareDir, "commit-tree", tree, "-p", baseSHA, "-p", headSHA, "-m", msg)
	if err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	mergeSHA := strings.TrimSpace(mergeOut)
	if _, err := g.gitStdout(repo.BareDir, "update-ref", "refs/heads/"+body.Base, mergeSHA, baseSHA); err != nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	g.mu.Unlock()

	g.maybeTriggerWorkflows(repo, ghRunTriggerEvent{
		EventName: "push",
		HeadSHA:   mergeSHA,
		BeforeSHA: baseSHA,
		RefName:   body.Base,
	})
	writeJSONResp(w, http.StatusCreated, map[string]any{
		"sha":     mergeSHA,
		"commit":  map[string]any{"message": msg},
		"parents": []map[string]string{{"sha": baseSHA}, {"sha": headSHA}},
	})
}

func (g *GitHubServer) handleGraphQL(w http.ResponseWriter, r *http.Request) {
	if _, authOK := g.authorizeToken(r, nil); !authOK {
		writeJSONResp(w, http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]any{"errors": []map[string]string{{"message": err.Error()}}})
		return
	}
	idStr, _ := body.Variables["id"].(string)
	g.mu.Lock()
	pr := g.prByNodeID[idStr]
	if pr == nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusOK, map[string]any{"errors": []map[string]string{{"message": "PullRequest not found"}}})
		return
	}
	repo := g.repos[strings.ToLower(pr.RepoFull)]
	action := ""
	if strings.Contains(body.Query, "markPullRequestReadyForReview") {
		pr.Draft = false
		action = "ready_for_review"
	} else if strings.Contains(body.Query, "convertPullRequestToDraft") {
		pr.Draft = true
		action = "converted_to_draft"
	}
	g.mu.Unlock()
	if action != "" && repo != nil {
		g.emitPullRequestWebhook(action, repo, pr)
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"pullRequest": map[string]string{"id": pr.NodeID},
		},
	})
}

func (g *GitHubServer) handleCreateCheckRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		Name       string `json:"name"`
		HeadSHA    string `json:"head_sha"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		DetailsURL string `json:"details_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	g.mu.Lock()
	id := g.nextIDLocked()
	repoKey := strings.ToLower(repo.FullName)
	if g.checkRuns[repoKey] == nil {
		g.checkRuns[repoKey] = map[int64]*ghCheckRun{}
	}
	cr := &ghCheckRun{
		ID:         id,
		Name:       body.Name,
		HeadSHA:    body.HeadSHA,
		Status:     body.Status,
		Conclusion: body.Conclusion,
		DetailsURL: body.DetailsURL,
		HTMLURL:    g.webURL(fmt.Sprintf("/%s/runs/%d", repo.FullName, id)),
	}
	g.checkRuns[repoKey][id] = cr
	g.mu.Unlock()
	writeJSONResp(w, http.StatusCreated, cr)
}

func (g *GitHubServer) handleUpdateCheckRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("checkRunId"), 10, 64)
	var body struct {
		Status     *string `json:"status"`
		Conclusion *string `json:"conclusion"`
		DetailsURL *string `json:"details_url"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	g.mu.Lock()
	cr := g.checkRuns[strings.ToLower(repo.FullName)][id]
	if cr == nil {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if body.Status != nil {
		cr.Status = *body.Status
	}
	if body.Conclusion != nil {
		cr.Conclusion = *body.Conclusion
	}
	if body.DetailsURL != nil {
		cr.DetailsURL = *body.DetailsURL
	}
	g.mu.Unlock()
	writeJSONResp(w, http.StatusOK, cr)
}

func (g *GitHubServer) handleListCheckRunAnnotations(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("checkRunId"), 10, 64)
	g.mu.RLock()
	cr := g.checkRuns[strings.ToLower(repo.FullName)][id]
	var out []ghCheckAnnotation
	if cr != nil {
		out = append([]ghCheckAnnotation(nil), cr.Annotations...)
	}
	g.mu.RUnlock()
	if cr == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if out == nil {
		out = []ghCheckAnnotation{}
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (g *GitHubServer) handleGetWorkflowRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	runID, _ := strconv.ParseInt(r.PathValue("runId"), 10, 64)
	g.mu.RLock()
	run := g.runs[runID]
	g.mu.RUnlock()
	if run == nil || !strings.EqualFold(run.RepoFull, repo.FullName) {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, g.workflowRunJSON(run))
}

func (g *GitHubServer) handleListWorkflowRunJobs(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	runID, _ := strconv.ParseInt(r.PathValue("runId"), 10, 64)
	g.mu.RLock()
	run := g.runs[runID]
	jobs := []ghWorkflowJobRecord{}
	if run != nil && strings.EqualFold(run.RepoFull, repo.FullName) {
		for _, j := range run.Jobs {
			if j.HTMLURL == "" {
				j.HTMLURL = g.webURL(fmt.Sprintf("/%s/actions/runs/%d/jobs/%d", repo.FullName, run.ID, j.ID))
			}
			jobs = append(jobs, j)
		}
	}
	g.mu.RUnlock()
	if jobs == nil {
		jobs = []ghWorkflowJobRecord{}
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(jobs), "jobs": jobs})
}

func (g *GitHubServer) handleListRunArtifacts(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	runID, _ := strconv.ParseInt(r.PathValue("runId"), 10, 64)
	g.mu.RLock()
	ids := g.runArtifacts[runID]
	list := []*ghRunArtifact{}
	for _, id := range ids {
		if a := g.artifacts[id]; a != nil {
			list = append(list, a)
		}
	}
	g.mu.RUnlock()
	if list == nil {
		list = []*ghRunArtifact{}
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(list), "artifacts": list})
}

func (g *GitHubServer) handleDownloadArtifactZip(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	artID, _ := strconv.ParseInt(r.PathValue("artifactId"), 10, 64)
	g.mu.RLock()
	art := g.artifacts[artID]
	g.mu.RUnlock()
	if art == nil || !strings.EqualFold(art.RepoFull, repo.FullName) {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(art.ZipBytes)
}

func (g *GitHubServer) handleListReleases(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	g.mu.RLock()
	list := append([]*ghRelease(nil), g.releases[strings.ToLower(repo.FullName)]...)
	g.mu.RUnlock()
	if list == nil {
		list = []*ghRelease{}
	}
	out := make([]*ghRelease, 0, len(list))
	for _, rel := range list {
		out = append(out, g.releaseWithWebURL(rel))
	}
	writeJSONResp(w, http.StatusOK, out)
}

func (g *GitHubServer) handleCreateRelease(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	var body struct {
		TagName         string `json:"tag_name"`
		TargetCommitish string `json:"target_commitish"`
		Name            string `json:"name"`
		Body            string `json:"body"`
		Draft           bool   `json:"draft"`
		Prerelease      bool   `json:"prerelease"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.TagName == "" {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": "tag_name required"})
		return
	}
	if !body.Draft {
		if err := g.ensureReleaseTag(repo, &ghRelease{TagName: body.TagName, TargetCommitish: body.TargetCommitish}); err != nil {
			writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
			return
		}
	}
	g.mu.Lock()
	id := g.nextIDLocked()
	rel := &ghRelease{
		ID:              id,
		TagName:         body.TagName,
		TargetCommitish: body.TargetCommitish,
		Name:            body.Name,
		Body:            body.Body,
		Draft:           body.Draft,
		Prerelease:      body.Prerelease,
		HTMLURL:         g.webURL(fmt.Sprintf("/%s/releases/tag/%s", repo.FullName, body.TagName)),
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
		RepoFull:        repo.FullName,
		Assets:          []ghReleaseAsset{},
	}
	key := strings.ToLower(repo.FullName)
	g.releases[key] = append(g.releases[key], rel)
	g.releaseByID[id] = rel
	shouldPublish := !rel.Draft
	if shouldPublish {
		rel.Published = true
	}
	g.mu.Unlock()

	if shouldPublish {
		g.emitReleaseWebhook("published", repo, rel)
	}
	writeJSONResp(w, http.StatusCreated, g.releaseWithWebURL(rel))
}

func (g *GitHubServer) handlePatchRelease(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("releaseId"), 10, 64)
	var body struct {
		Draft *bool `json:"draft"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	g.mu.Lock()
	rel := g.releaseByID[id]
	if rel == nil || !strings.EqualFold(rel.RepoFull, repo.FullName) {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	publishNow := false
	if body.Draft != nil {
		if !*body.Draft && !rel.Published {
			if err := g.ensureReleaseTag(repo, rel); err != nil {
				g.mu.Unlock()
				writeJSONResp(w, http.StatusUnprocessableEntity, map[string]string{"message": err.Error()})
				return
			}
		}
		rel.Draft = *body.Draft
		if !rel.Draft && !rel.Published {
			rel.Published = true
			publishNow = true
		}
	}
	g.mu.Unlock()
	if publishNow {
		g.emitReleaseWebhook("published", repo, rel)
	}
	writeJSONResp(w, http.StatusOK, rel)
}

// ensureReleaseTag gives a published release its git tag, as GitHub does: a tag that does not exist is created at the
// release's target_commitish (the default branch when empty); an existing tag is kept as it is. Called before the
// release is recorded as published, so a release whose target resolves to no commit is refused.
func (g *GitHubServer) ensureReleaseTag(repo *ghRepository, rel *ghRelease) error {
	ref := "refs/tags/" + rel.TagName
	if _, code, err := g.gitOutExit(repo.BareDir, "show-ref", "--verify", "--quiet", ref); err != nil {
		return fmt.Errorf("release %s: reading tag: %w", rel.TagName, err)
	} else if code == 0 {
		return nil
	}
	target := rel.TargetCommitish
	if target == "" {
		target = repo.DefaultBranch
	}
	sha, err := g.gitStdout(repo.BareDir, "rev-parse", "--verify", "--quiet", target+"^{commit}")
	if err != nil || strings.TrimSpace(sha) == "" {
		return fmt.Errorf("release %s: target_commitish %q names no commit in %s", rel.TagName, target, repo.FullName)
	}
	if _, err := g.gitStdout(repo.BareDir, "update-ref", ref, strings.TrimSpace(sha), ""); err != nil {
		return fmt.Errorf("release %s: creating tag: %w", rel.TagName, err)
	}
	return nil
}

func (g *GitHubServer) handleGetReleaseByTag(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	tag := r.PathValue("tag")
	g.mu.RLock()
	var found *ghRelease
	for _, rel := range g.releases[strings.ToLower(repo.FullName)] {
		if rel.TagName == tag {
			found = rel
			break
		}
	}
	g.mu.RUnlock()
	if found == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	writeJSONResp(w, http.StatusOK, g.releaseWithWebURL(found))
}

func (g *GitHubServer) handleUploadReleaseAsset(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	id, _ := strconv.ParseInt(r.PathValue("releaseId"), 10, 64)
	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if name == "" {
		name = "asset.bin"
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSONResp(w, http.StatusBadRequest, map[string]string{"message": err.Error()})
		return
	}
	g.mu.Lock()
	rel := g.releaseByID[id]
	if rel == nil || !strings.EqualFold(rel.RepoFull, repo.FullName) {
		g.mu.Unlock()
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	assetID := g.nextIDLocked()
	asset := ghReleaseAsset{ID: assetID, Name: name, Size: len(data), Data: data}
	rel.Assets = append(rel.Assets, asset)
	g.assetByID[assetID] = &rel.Assets[len(rel.Assets)-1]
	g.mu.Unlock()
	writeJSONResp(w, http.StatusCreated, asset)
}

func (g *GitHubServer) handleDownloadReleaseAsset(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	assetID, _ := strconv.ParseInt(r.PathValue("assetId"), 10, 64)
	g.mu.RLock()
	asset := g.assetByID[assetID]
	g.mu.RUnlock()
	if asset == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(asset.Data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(asset.Data)
}

func (g *GitHubServer) workflowRunJSON(run *ghWorkflowRun) map[string]any {
	out := map[string]any{
		"id":             run.ID,
		"run_number":     run.RunNumber,
		"run_attempt":    max(run.RunAttempt, 1),
		"name":           run.Name,
		"event":          run.Event,
		"head_sha":       run.HeadSHA,
		"status":         run.Status,
		"run_started_at": run.StartedAt,
		"created_at":     run.CreatedAt,
		"updated_at":     run.UpdatedAt,
		"html_url":       g.webURL(fmt.Sprintf("/%s/actions/runs/%d", run.RepoFull, run.ID)),
	}
	if run.Conclusion != "" {
		out["conclusion"] = run.Conclusion
	} else {
		out["conclusion"] = nil
	}
	if run.PRNumber > 0 {
		out["pull_requests"] = []map[string]any{{"number": run.PRNumber}}
	} else {
		out["pull_requests"] = []map[string]any{}
	}
	return out
}

func (g *GitHubServer) emitPullRequestWebhook(action string, repo *ghRepository, pr *ghPullRequest) {
	g.emitWebhook("pull_request", map[string]any{
		"action":       action,
		"repository":   g.repoJSON(repo),
		"pull_request": g.pullRequestJSON(pr),
		"installation": map[string]int64{"id": repo.InstallationID},
	})
}

func (g *GitHubServer) emitWorkflowWebhook(action string, repo *ghRepository, run *ghWorkflowRun) {
	g.emitWebhook("workflow_run", map[string]any{
		"action":       action,
		"repository":   g.repoJSON(repo),
		"workflow_run": g.workflowRunJSON(run),
		"installation": map[string]int64{"id": repo.InstallationID},
	})
}

func (g *GitHubServer) emitReleaseWebhook(action string, repo *ghRepository, rel *ghRelease) {
	g.emitWebhook("release", map[string]any{
		"action":       action,
		"repository":   g.repoJSON(repo),
		"release":      g.releaseWithWebURL(rel),
		"installation": map[string]int64{"id": repo.InstallationID},
	})
}

func (g *GitHubServer) emitWebhook(event string, payload any) {
	g.mu.RLock()
	gwURL := g.gatewayURL
	secret := g.webhookSecret
	whName := g.webhookName
	wh := g.webhookSource
	g.mu.RUnlock()
	if gwURL == "" {
		return
	}
	if wh.Path == "" {
		path := "/v1/webhooks/github"
		if whName != "" {
			path = "/v1/webhooks/" + whName
		}
		wh = ResolvedWebhook{
			Name:            whName,
			Path:            path,
			Secret:          secret,
			SignatureHeader: "X-Hub-Signature-256",
			Algorithm:       "sha256=",
		}
	} else if secret != "" {
		wh.Secret = secret
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	deliveryID := randomHexToken(12)
	status, body, err := DeliverSignedWebhook(g.ctx, gwURL, wh, event, deliveryID, raw, map[string]string{
		"X-GitHub-Event":    event,
		"X-GitHub-Delivery": deliveryID,
	})
	if g.events != nil {
		msg := fmt.Sprintf("github webhook %s -> %s (status=%d)", event, wh.Path, status)
		if err != nil {
			msg = fmt.Sprintf("github webhook %s failed: %v %s", event, err, string(body))
		}
		g.events.Record(EventRecord{Kind: "github_webhook", Target: wh.Path, Message: msg})
	}
}

func (g *GitHubServer) gitStdout(repoDir string, args ...string) (string, error) {
	return g.gitWithEnv(repoDir, nil, "", args...)
}

// gitOutExit runs git and returns its stdout and exit code; err only when git could not run or exited above 1.
func (g *GitHubServer) gitOutExit(repoDir string, args ...string) (string, int, error) {
	cmd := exec.CommandContext(g.ctx, "git", args...)
	if repoDir != "" {
		cmd.Dir = repoDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return stdout.String(), 1, nil
	}
	if err != nil {
		return "", 0, fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), 0, nil
}

// gitExit runs git for its exit code (0 or 1); err when git could not run or exited above 1.
func (g *GitHubServer) gitExit(repoDir string, args ...string) (int, error) {
	_, code, err := g.gitOutExit(repoDir, args...)
	return code, err
}

func (g *GitHubServer) gitStdoutRaw(repoDir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(g.ctx, "git", args...)
	if repoDir != "" {
		cmd.Dir = repoDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (g *GitHubServer) gitWithEnv(repoDir string, extraEnv []string, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(g.ctx, "git", args...)
	if repoDir != "" {
		cmd.Dir = repoDir
	}
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=kakt-emu",
		"GIT_AUTHOR_EMAIL=emu@local.dev",
		"GIT_COMMITTER_NAME=kakt-emu",
		"GIT_COMMITTER_EMAIL=emu@local.dev",
	)
	env = append(env, extraEnv...)
	cmd.Env = env
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %v: %w (%s)", args, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func (g *GitHubServer) commitSingleFile(bareDir, branch, path, content, message string, orphan bool) (commitSHA, blobSHA string, err error) {
	idxFile, err := os.CreateTemp(filepath.Join(g.baseDir, "work"), "cidx-*")
	if err != nil {
		return "", "", err
	}
	idxPath := idxFile.Name()
	_ = idxFile.Close()
	_ = os.Remove(idxPath)
	defer os.Remove(idxPath)

	idxEnv := []string{"GIT_INDEX_FILE=" + idxPath}
	var parentSHA string
	if !orphan {
		if curOut, rErr := g.gitWithEnv(bareDir, idxEnv, "", "rev-parse", "refs/heads/"+branch); rErr == nil {
			parentSHA = strings.TrimSpace(curOut)
			if parentSHA != "" {
				if _, rtErr := g.gitWithEnv(bareDir, idxEnv, "", "read-tree", parentSHA+"^{tree}"); rtErr != nil {
					return "", "", rtErr
				}
			}
		}
	}
	blobOut, err := g.gitWithEnv(bareDir, idxEnv, content, "hash-object", "-w", "--stdin")
	if err != nil {
		return "", "", err
	}
	blobSHA = strings.TrimSpace(blobOut)
	if _, err := g.gitWithEnv(bareDir, idxEnv, "", "update-index", "--add", "--cacheinfo", fmt.Sprintf("100644,%s,%s", blobSHA, path)); err != nil {
		return "", "", err
	}
	treeOut, err := g.gitWithEnv(bareDir, idxEnv, "", "write-tree")
	if err != nil {
		return "", "", err
	}
	treeSHA := strings.TrimSpace(treeOut)
	args := []string{"commit-tree", treeSHA}
	if parentSHA != "" {
		args = append(args, "-p", parentSHA)
	}
	args = append(args, "-m", message)
	commitOut, err := g.gitWithEnv(bareDir, idxEnv, "", args...)
	if err != nil {
		return "", "", err
	}
	commitSHA = strings.TrimSpace(commitOut)
	if _, err := g.gitWithEnv(bareDir, idxEnv, "", "update-ref", "refs/heads/"+branch, commitSHA); err != nil {
		return "", "", err
	}
	return commitSHA, blobSHA, nil
}

// pageOf reads GitHub's per_page (default 30, at most 100) and 1-based page.
func pageOf(r *http.Request) (perPage, page int) {
	perPage, page = 30, 1
	if v, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && v > 0 {
		perPage = v
	}
	if perPage > 100 {
		perPage = 100
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
		page = v
	}
	return perPage, page
}

// handleListWorkflowRuns lists a repository's workflow runs, newest first,
// filtered by event and head_sha as GitHub's list workflow runs endpoint is.
func (g *GitHubServer) handleListWorkflowRuns(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	event, headSHA := r.URL.Query().Get("event"), r.URL.Query().Get("head_sha")
	g.mu.RLock()
	matched := []*ghWorkflowRun{}
	for _, run := range g.runs {
		if !strings.EqualFold(run.RepoFull, repo.FullName) || (event != "" && run.Event != event) || (headSHA != "" && run.HeadSHA != headSHA) {
			continue
		}
		matched = append(matched, run)
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].ID > matched[j].ID })
	perPage, page := pageOf(r)
	runs := []map[string]any{}
	for i := (page - 1) * perPage; i < len(matched) && i < page*perPage; i++ {
		runs = append(runs, g.workflowRunJSON(matched[i]))
	}
	g.mu.RUnlock()
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(matched), "workflow_runs": runs})
}

// handleListCommitCheckRuns lists the check runs created for a commit.
func (g *GitHubServer) handleListCommitCheckRuns(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	sha, err := g.gitStdout(repo.BareDir, "rev-parse", r.PathValue("ref")+"^{commit}")
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	sha = strings.TrimSpace(sha)
	g.mu.RLock()
	checks := []*ghCheckRun{}
	for _, cr := range g.checkRuns[strings.ToLower(repo.FullName)] {
		if cr.HeadSHA == sha {
			checks = append(checks, cr)
		}
	}
	g.mu.RUnlock()
	sort.Slice(checks, func(i, j int) bool { return checks[i].ID > checks[j].ID })
	writeJSONResp(w, http.StatusOK, map[string]any{"total_count": len(checks), "check_runs": checks})
}

// handleListPullCommits lists a pull request's commits, oldest first, each with
// its tree, as GitHub's list commits on a pull request endpoint does.
func (g *GitHubServer) handleListPullCommits(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	num, _ := strconv.Atoi(r.PathValue("number"))
	g.mu.RLock()
	pr := g.pulls[strings.ToLower(repo.FullName)][num]
	g.mu.RUnlock()
	if pr == nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	out, err := g.gitStdout(repo.BareDir, "rev-list", "--reverse", "refs/heads/"+pr.BaseRef+".."+pr.HeadSHA)
	if err != nil {
		writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
		return
	}
	shas := []string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			shas = append(shas, line)
		}
	}
	perPage, page := pageOf(r)
	commits := []map[string]any{}
	for i := (page - 1) * perPage; i < len(shas) && i < page*perPage; i++ {
		tree, err := g.gitStdout(repo.BareDir, "rev-parse", shas[i]+"^{tree}")
		if err != nil {
			writeJSONResp(w, http.StatusInternalServerError, map[string]string{"message": err.Error()})
			return
		}
		commits = append(commits, map[string]any{
			"sha":      shas[i],
			"html_url": g.webURL(fmt.Sprintf("/%s/commit/%s", repo.FullName, shas[i])),
			"commit":   map[string]any{"tree": map[string]string{"sha": strings.TrimSpace(tree)}},
		})
	}
	writeJSONResp(w, http.StatusOK, commits)
}

// handleListCommits answers GitHub's "list commits" for a branch or commit (?sha=, default branch otherwise): the
// commits reachable from it, newest first, paged as GitHub pages them.
func (g *GitHubServer) handleListCommits(w http.ResponseWriter, r *http.Request) {
	repo, ok := g.lookupRepo(r.PathValue("owner"), r.PathValue("repo"))
	if !ok {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if _, authOK := g.authorizeToken(r, repo); !authOK {
		writeJSONResp(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
		return
	}
	// A branch of that name when there is one, otherwise a commit, as GitHub reads `sha`.
	from := strings.TrimSpace(r.URL.Query().Get("sha"))
	if from == "" {
		from = "refs/heads/" + repo.DefaultBranch
	} else if _, err := g.gitStdout(repo.BareDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+from); err == nil {
		from = "refs/heads/" + from
	}
	out, err := g.gitStdout(repo.BareDir, "rev-list", from)
	if err != nil {
		writeJSONResp(w, http.StatusNotFound, map[string]string{"message": "No commit found for SHA: " + r.URL.Query().Get("sha")})
		return
	}
	shas := []string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "" {
			shas = append(shas, line)
		}
	}
	perPage, page := pageOf(r)
	commits := []map[string]any{}
	for i := (page - 1) * perPage; i < len(shas) && i < page*perPage; i++ {
		commits = append(commits, map[string]any{
			"sha":      shas[i],
			"html_url": g.webURL(fmt.Sprintf("/%s/commit/%s", repo.FullName, shas[i])),
		})
	}
	writeJSONResp(w, http.StatusOK, commits)
}

func (g *GitHubServer) reconcileConfigLocked(cfg Config, vc VarContext) error {
	maxInst := int64(1000)
	for id := range g.installations {
		if id > maxInst {
			maxInst = id
		}
	}
	for _, o := range cfg.GitHub.Orgs {
		login := strings.TrimSpace(o.Login)
		if login == "" {
			continue
		}
		lk := strings.ToLower(login)
		if id, exists := g.orgToInstall[lk]; exists {
			if len(o.AllowedApps) > 0 && g.installations[id] != nil {
				g.installations[id].AllowedApps = append([]string(nil), o.AllowedApps...)
			}
			continue
		}
		id := o.InstallationID
		if id <= 0 {
			maxInst++
			id = maxInst
		}
		typ := strings.TrimSpace(o.Type)
		if typ == "" {
			typ = "Organization"
		}
		uLogin := strings.TrimSpace(o.UserLogin)
		if uLogin == "" {
			uLogin = "emu-user"
		}
		inst := &ghInstallation{
			ID:          id,
			Login:       login,
			Type:        typ,
			UserLogin:   uLogin,
			AllowedApps: append([]string(nil), o.AllowedApps...),
		}
		g.installations[id] = inst
		g.orgToInstall[lk] = id
	}

	for _, rc := range cfg.GitHub.Repositories {
		owner := strings.TrimSpace(rc.Owner)
		repoName := strings.TrimSpace(rc.Repo)
		if owner == "" || repoName == "" {
			continue
		}
		sourceRepo := strings.TrimSpace(rc.SourceRepo)
		if sourceRepo != "" {
			if resolved, err := vc.ResolveString(sourceRepo); err == nil {
				sourceRepo = resolved
			}
			if sourceRepo != "" && !filepath.IsAbs(sourceRepo) && cfg.RepoDir != "" {
				sourceRepo = filepath.Clean(filepath.Join(cfg.RepoDir, sourceRepo))
			}
		}
		sourceRef := strings.TrimSpace(rc.Ref)
		if sourceRef == "" {
			sourceRef = "HEAD"
		}
		defBranch := strings.TrimSpace(rc.DefaultBranch)
		if defBranch == "" {
			defBranch = "main"
		}

		// Ensure org installation exists for owner.
		instID := rc.InstallationID
		if instID <= 0 {
			if id, ok := g.orgToInstall[strings.ToLower(owner)]; ok {
				instID = id
			} else {
				maxInst++
				instID = maxInst
				inst := &ghInstallation{
					ID:        instID,
					Login:     owner,
					Type:      "Organization",
					UserLogin: "emu-user",
				}
				g.installations[instID] = inst
				g.orgToInstall[strings.ToLower(owner)] = instID
			}
		} else if _, ok := g.installations[instID]; !ok {
			inst := &ghInstallation{
				ID:        instID,
				Login:     owner,
				Type:      "Organization",
				UserLogin: "emu-user",
			}
			g.installations[instID] = inst
			g.orgToInstall[strings.ToLower(owner)] = instID
		}

		fullName := owner + "/" + repoName
		key := strings.ToLower(fullName)
		existing := g.repos[key]
		if existing != nil {
			if sourceRepo != "" {
				existing.SourceRepo = sourceRepo
			}
			if rc.Ref != "" {
				existing.SourceRef = sourceRef
			}
			if len(rc.AllowedApps) > 0 {
				existing.AllowedApps = append([]string(nil), rc.AllowedApps...)
				g.grantRepoAppAccessLocked(rc.AllowedApps, key, instID)
			}
			if len(rc.ProtectedBranches) > 0 {
				existing.BranchRules = append([]GitHubBranchProtectionRule(nil), rc.ProtectedBranches...)
				_ = ensureBareRepoHookAndRules(existing.BareDir, existing.BranchRules)
			}
			continue
		}

		bareDir := filepath.Join(g.baseDir, "repos", owner, repoName+".git")
		if err := os.MkdirAll(filepath.Dir(bareDir), 0o755); err != nil {
			return fmt.Errorf("creating repo dir for %s: %w", fullName, err)
		}
		if _, err := os.Stat(filepath.Join(bareDir, "HEAD")); err != nil {
			if _, err := g.gitStdout("", "init", "--bare", "--initial-branch="+defBranch, bareDir); err != nil {
				if _, err2 := g.gitStdout("", "init", "--bare", bareDir); err2 != nil {
					return fmt.Errorf("initializing bare repo %s: %w", fullName, err2)
				}
				_, _ = g.gitStdout(bareDir, "symbolic-ref", "HEAD", "refs/heads/"+defBranch)
			}
			if sourceRepo != "" {
				if _, _, err := g.pushSourceCommitToBareLocked(sourceRepo, sourceRef, bareDir, defBranch); err != nil {
					return fmt.Errorf("seeding github repo %s from %s (%s): %w", fullName, sourceRepo, sourceRef, err)
				}
			} else {
				if _, _, err := g.commitSingleFile(bareDir, defBranch, "README.md", fmt.Sprintf("# %s\n", repoName), "Initial commit", true); err != nil {
					return fmt.Errorf("initializing empty github repo %s: %w", fullName, err)
				}
			}
		}

		id := g.nextIDLocked()
		repo := &ghRepository{
			ID:             id,
			NodeID:         fmt.Sprintf("R_kakt%d", id),
			Name:           repoName,
			FullName:       fullName,
			HTMLURL:        g.webURL("/" + fullName),
			DefaultBranch:  defBranch,
			Private:        rc.Private,
			Description:    rc.Description,
			InstallationID: instID,
			SourceRepo:     sourceRepo,
			SourceRef:      sourceRef,
			AllowedApps:    append([]string(nil), rc.AllowedApps...),
			BranchRules:    append([]GitHubBranchProtectionRule(nil), rc.ProtectedBranches...),
			BareDir:        bareDir,
		}
		_ = ensureBareRepoHookAndRules(bareDir, repo.BranchRules)
		g.repos[key] = repo
		g.reposByID[id] = repo
		g.grantRepoAppAccessLocked(rc.AllowedApps, key, instID)
	}
	return nil
}

func (g *GitHubServer) grantRepoAppAccessLocked(allowedApps []string, repoKey string, instID int64) {
	for _, appID := range allowedApps {
		a := strings.TrimSpace(appID)
		if a == "" {
			continue
		}
		rec := g.appAccess[a]
		if rec == nil {
			rec = &ghAppAccessRecord{AppID: a, InstallationID: instID, Repos: map[string]bool{}}
			g.appAccess[a] = rec
		}
		if rec.Repos == nil {
			rec.Repos = map[string]bool{}
		}
		rec.Repos[repoKey] = true
	}
}

func (g *GitHubServer) pushSourceCommitToBareLocked(sourceRepo, ref, bareDir, targetBranch string) (string, string, error) {
	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	oldHead, _ := g.gitStdout(bareDir, "rev-parse", "--verify", "refs/heads/"+targetBranch)
	oldHead = strings.TrimSpace(oldHead)

	resolvedSHA, err := g.gitStdout(sourceRepo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return oldHead, "", fmt.Errorf("resolving git ref %q in %s: %w", ref, sourceRepo, err)
	}
	resolvedSHA = strings.TrimSpace(resolvedSHA)
	if _, err := g.gitStdout(sourceRepo, "push", "--force", bareDir, resolvedSHA+":refs/heads/"+targetBranch); err != nil {
		return oldHead, "", fmt.Errorf("pushing %s to bare repo: %w", resolvedSHA, err)
	}
	_, _ = g.gitStdout(bareDir, "symbolic-ref", "HEAD", "refs/heads/"+targetBranch)
	return oldHead, resolvedSHA, nil
}

// GitHubAccessEntry summarizes a declared or dynamically granted GitHub App access rule.
type GitHubAccessEntry struct {
	AppID          string   `json:"appId"`
	InstallationID int64    `json:"installationId,omitempty"`
	AllRepos       bool     `json:"allRepos,omitempty"`
	AllowedRepos   []string `json:"allowedRepos,omitempty"`
	DeniedRepos    []string `json:"deniedRepos,omitempty"`
}

// GitHubRepoAccessView describes one seeded/hosted repository and effective app grants.
type GitHubRepoAccessView struct {
	ID             int64    `json:"id"`
	FullName       string   `json:"fullName"`
	InstallationID int64    `json:"installationId"`
	DefaultBranch  string   `json:"defaultBranch"`
	SourceRepo     string   `json:"sourceRepo,omitempty"`
	AllowedApps    []string `json:"allowedApps,omitempty"`
}

// GitHubAccessSnapshot reports current installations, hosted repos, and per-app grants.
type GitHubAccessSnapshot struct {
	Installations []*ghInstallation      `json:"installations"`
	Repositories  []GitHubRepoAccessView `json:"repositories"`
	AppAccess     []GitHubAccessEntry    `json:"appAccess"`
}

// AccessSnapshot returns the current installations, repositories, and App ACLs.
func (g *GitHubServer) AccessSnapshot(appFilter, repoFilter string) GitHubAccessSnapshot {
	g.mu.RLock()
	defer g.mu.RUnlock()

	appFilter = strings.TrimSpace(appFilter)
	repoFilter = strings.ToLower(strings.TrimSpace(repoFilter))

	var insts []*ghInstallation
	for _, inst := range g.installations {
		cp := *inst
		cp.AllowedApps = append([]string(nil), inst.AllowedApps...)
		insts = append(insts, &cp)
	}
	sort.Slice(insts, func(i, j int) bool { return insts[i].ID < insts[j].ID })

	var appKeys []string
	for a := range g.appAccess {
		if appFilter == "" || a == appFilter {
			appKeys = append(appKeys, a)
		}
	}
	if appFilter != "" && len(appKeys) == 0 {
		appKeys = append(appKeys, appFilter)
	}
	sort.Strings(appKeys)

	var repos []GitHubRepoAccessView
	for _, rp := range g.repos {
		if repoFilter != "" && strings.ToLower(rp.FullName) != repoFilter {
			continue
		}
		var effectiveApps []string
		if _, ok := g.appAccess[g.appID]; !ok && len(rp.AllowedApps) == 0 && (g.installations[rp.InstallationID] == nil || len(g.installations[rp.InstallationID].AllowedApps) == 0) {
			effectiveApps = append(effectiveApps, g.appID)
		}
		seen := map[string]bool{}
		for _, a := range effectiveApps {
			seen[a] = true
		}
		for a := range g.appAccess {
			if !seen[a] && g.isRepoAllowedForAppLocked(a, rp) {
				effectiveApps = append(effectiveApps, a)
				seen[a] = true
			}
		}
		for _, a := range rp.AllowedApps {
			if !seen[a] && g.isRepoAllowedForAppLocked(a, rp) {
				effectiveApps = append(effectiveApps, a)
				seen[a] = true
			}
		}
		sort.Strings(effectiveApps)
		repos = append(repos, GitHubRepoAccessView{
			ID:             rp.ID,
			FullName:       rp.FullName,
			InstallationID: rp.InstallationID,
			DefaultBranch:  rp.DefaultBranch,
			SourceRepo:     rp.SourceRepo,
			AllowedApps:    effectiveApps,
		})
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].FullName < repos[j].FullName })

	var entries []GitHubAccessEntry
	for _, a := range appKeys {
		rec := g.appAccess[a]
		if rec == nil {
			continue
		}
		var allowed, denied []string
		for k, v := range rec.Repos {
			if repoFilter != "" && k != repoFilter {
				continue
			}
			if v {
				allowed = append(allowed, k)
			} else {
				denied = append(denied, k)
			}
		}
		sort.Strings(allowed)
		sort.Strings(denied)
		entries = append(entries, GitHubAccessEntry{
			AppID:          rec.AppID,
			InstallationID: rec.InstallationID,
			AllRepos:       rec.AllRepos,
			AllowedRepos:   allowed,
			DeniedRepos:    denied,
		})
	}
	return GitHubAccessSnapshot{
		Installations: insts,
		Repositories:  repos,
		AppAccess:     entries,
	}
}

// GrantRepoAccess grants appID access to fullRepo (or all repositories on instID
// when fullRepo is empty or "*") and emits a signed GitHub webhook.
func (g *GitHubServer) GrantRepoAccess(appID, fullRepo string, instID int64) (GitHubAccessEntry, error) {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		appID = g.appID
	}
	fullRepo = strings.TrimSpace(fullRepo)

	g.mu.Lock()
	var targetRepo *ghRepository
	if fullRepo != "" && fullRepo != "*" {
		rp, ok := g.repos[strings.ToLower(fullRepo)]
		if !ok {
			g.mu.Unlock()
			return GitHubAccessEntry{}, fmt.Errorf("repository %q not found in local GitHub stand-in", fullRepo)
		}
		targetRepo = rp
		if instID <= 0 {
			instID = rp.InstallationID
		}
	}
	if instID > 0 {
		if _, ok := g.installations[instID]; !ok {
			g.mu.Unlock()
			return GitHubAccessEntry{}, fmt.Errorf("installation %d not found", instID)
		}
	}

	rec := g.appAccess[appID]
	if rec == nil {
		rec = &ghAppAccessRecord{
			AppID:          appID,
			InstallationID: instID,
			Repos:          map[string]bool{},
		}
		g.appAccess[appID] = rec
	}
	if rec.Repos == nil {
		rec.Repos = map[string]bool{}
	}
	if instID > 0 {
		rec.InstallationID = instID
	}
	if targetRepo != nil {
		rec.Repos[strings.ToLower(targetRepo.FullName)] = true
		if inst := g.installations[instID]; inst != nil && inst.RepositorySelection == "" {
			inst.RepositorySelection = "selected"
		}
	} else {
		rec.AllRepos = true
		if inst := g.installations[instID]; inst != nil {
			inst.RepositorySelection = "all"
		}
	}
	_ = g.saveStateLocked()

	var instObj *ghInstallation
	if instID > 0 {
		instObj = g.installations[instID]
	}
	if instObj == nil {
		instObj = &ghInstallation{ID: instID, Login: "local-org", Type: "Organization", UserLogin: "emu-user"}
	}
	var allowed, denied []string
	for k, v := range rec.Repos {
		if v {
			allowed = append(allowed, k)
		} else {
			denied = append(denied, k)
		}
	}
	sort.Strings(allowed)
	sort.Strings(denied)
	entry := GitHubAccessEntry{
		AppID:          rec.AppID,
		InstallationID: rec.InstallationID,
		AllRepos:       rec.AllRepos,
		AllowedRepos:   allowed,
		DeniedRepos:    denied,
	}
	g.mu.Unlock()

	if targetRepo != nil {
		g.emitWebhook("installation_repositories", map[string]any{
			"action":               "added",
			"repository_selection": "selected",
			"repositories_added":   []map[string]any{g.repoJSON(targetRepo)},
			"repositories_removed": []any{},
			"installation": map[string]any{
				"id":      instObj.ID,
				"account": map[string]string{"login": instObj.Login, "type": instObj.Type},
			},
			"sender": map[string]string{"login": instObj.UserLogin},
		})
	} else {
		g.emitWebhook("installation", map[string]any{
			"action": "created",
			"installation": map[string]any{
				"id":                   instObj.ID,
				"account":              map[string]string{"login": instObj.Login, "type": instObj.Type},
				"repository_selection": "all",
			},
			"sender": map[string]string{"login": instObj.UserLogin},
		})
	}
	return entry, nil
}

// RevokeRepoAccess revokes appID access to fullRepo (or all repos on instID)
// immediately for existing & future tokens and emits a signed webhook.
func (g *GitHubServer) RevokeRepoAccess(appID, fullRepo string, instID int64) (GitHubAccessEntry, error) {
	appID = strings.TrimSpace(appID)
	if appID == "" {
		appID = g.appID
	}
	fullRepo = strings.TrimSpace(fullRepo)

	g.mu.Lock()
	var targetRepo *ghRepository
	if fullRepo != "" && fullRepo != "*" {
		rp, ok := g.repos[strings.ToLower(fullRepo)]
		if !ok {
			g.mu.Unlock()
			return GitHubAccessEntry{}, fmt.Errorf("repository %q not found in local GitHub stand-in", fullRepo)
		}
		targetRepo = rp
		if instID <= 0 {
			instID = rp.InstallationID
		}
	}
	rec := g.appAccess[appID]
	if rec == nil {
		rec = &ghAppAccessRecord{
			AppID:          appID,
			InstallationID: instID,
			AllRepos:       targetRepo != nil, // preserve implicit default on sibling repos unless target explicitly denied
			Repos:          map[string]bool{},
		}
		g.appAccess[appID] = rec
	}
	if rec.Repos == nil {
		rec.Repos = map[string]bool{}
	}
	if targetRepo != nil {
		rec.Repos[strings.ToLower(targetRepo.FullName)] = false
		if inst := g.installations[targetRepo.InstallationID]; inst != nil {
			inst.RepositorySelection = "selected"
		}
	} else {
		rec.AllRepos = false
		for k := range rec.Repos {
			delete(rec.Repos, k)
		}
		for _, rp := range g.repos {
			if instID == 0 || rp.InstallationID == instID {
				rec.Repos[strings.ToLower(rp.FullName)] = false
			}
		}
	}
	_ = g.saveStateLocked()

	instObj := g.installations[instID]
	if instObj == nil {
		instObj = &ghInstallation{ID: instID, Login: "local-org", Type: "Organization", UserLogin: "emu-user"}
	}
	var allowed, denied []string
	for k, v := range rec.Repos {
		if v {
			allowed = append(allowed, k)
		} else {
			denied = append(denied, k)
		}
	}
	sort.Strings(allowed)
	sort.Strings(denied)
	entry := GitHubAccessEntry{
		AppID:          rec.AppID,
		InstallationID: rec.InstallationID,
		AllRepos:       rec.AllRepos,
		AllowedRepos:   allowed,
		DeniedRepos:    denied,
	}
	g.mu.Unlock()

	if targetRepo != nil {
		g.emitWebhook("installation_repositories", map[string]any{
			"action":               "removed",
			"repository_selection": "selected",
			"repositories_added":   []any{},
			"repositories_removed": []map[string]any{g.repoJSON(targetRepo)},
			"installation": map[string]any{
				"id":      instObj.ID,
				"account": map[string]string{"login": instObj.Login, "type": instObj.Type},
			},
			"sender": map[string]string{"login": instObj.UserLogin},
		})
	} else {
		g.emitWebhook("installation", map[string]any{
			"action": "deleted",
			"installation": map[string]any{
				"id":      instObj.ID,
				"account": map[string]string{"login": instObj.Login, "type": instObj.Type},
			},
			"sender": map[string]string{"login": instObj.UserLogin},
		})
	}
	return entry, nil
}

// GitHubRepoStatus captures the emulated repository branch HEAD vs the local
// git repository commit/dirty state for P5 drift visibility.
type GitHubRepoStatus struct {
	FullName       string   `json:"fullName"`
	DefaultBranch  string   `json:"defaultBranch"`
	EmulatedCommit string   `json:"emulatedCommit,omitempty"`
	SourceRepo     string   `json:"sourceRepo,omitempty"`
	LocalCommit    string   `json:"localCommit,omitempty"`
	LocalBranch    string   `json:"localBranch,omitempty"`
	Dirty          bool     `json:"dirty,omitempty"`
	DirtyFiles     []string `json:"dirtyFiles,omitempty"`
	InSync         bool     `json:"inSync"`
	StatusNote     string   `json:"statusNote,omitempty"`
}

// RepoSyncStatus inspects emulated repository HEAD commits and compares each
// against its configured (or overridden) local source checkout.
func (g *GitHubServer) RepoSyncStatus(sourceOverrides map[string]string) []GitHubRepoStatus {
	g.mu.RLock()
	repos := make([]*ghRepository, 0, len(g.repos))
	for _, r := range g.repos {
		cp := *r
		repos = append(repos, &cp)
	}
	g.mu.RUnlock()

	sort.Slice(repos, func(i, j int) bool { return repos[i].FullName < repos[j].FullName })
	out := make([]GitHubRepoStatus, 0, len(repos))
	for _, r := range repos {
		key := strings.ToLower(r.FullName)
		src := r.SourceRepo
		if ov := strings.TrimSpace(sourceOverrides[key]); ov != "" {
			src = ov
		}
		st := GitHubRepoStatus{
			FullName:      r.FullName,
			DefaultBranch: r.DefaultBranch,
			SourceRepo:    src,
		}
		if r.BareDir != "" {
			if sha, err := g.gitStdout(r.BareDir, "rev-parse", "--verify", "refs/heads/"+r.DefaultBranch); err == nil {
				st.EmulatedCommit = strings.TrimSpace(sha)
			}
		}
		if src == "" {
			st.StatusNote = "no sourceRepo configured (pass --from owner/repo=<dir> to compare)"
			out = append(out, st)
			continue
		}
		if lsha, err := g.gitStdout(src, "rev-parse", "--verify", "HEAD"); err != nil {
			st.StatusNote = fmt.Sprintf("unable to read HEAD from %s: %v", src, err)
			out = append(out, st)
			continue
		} else {
			st.LocalCommit = strings.TrimSpace(lsha)
		}
		if lbr, err := g.gitStdout(src, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			st.LocalBranch = strings.TrimSpace(lbr)
		}
		if porcelain, err := g.gitStdout(src, "status", "--porcelain"); err == nil {
			for _, line := range strings.Split(strings.TrimRight(porcelain, "\r\n"), "\n") {
				if strings.TrimSpace(line) == "" {
					continue
				}
				st.Dirty = true
				if len(st.DirtyFiles) < 20 {
					st.DirtyFiles = append(st.DirtyFiles, strings.TrimSpace(line))
				}
			}
		}
		switch {
		case st.EmulatedCommit == "":
			st.StatusNote = "emulated branch has no commits yet"
		case st.EmulatedCommit != st.LocalCommit:
			st.StatusNote = fmt.Sprintf("out of sync: emulated=%s local=%s", shortSHA(st.EmulatedCommit), shortSHA(st.LocalCommit))
		case st.Dirty:
			st.StatusNote = fmt.Sprintf("HEAD commits match (%s), but local working tree has uncommitted changes", shortSHA(st.LocalCommit))
		default:
			st.InSync = true
			st.StatusNote = "emulated and local HEAD match with clean working tree"
		}
		out = append(out, st)
	}
	return out
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// GitHubSyncResult reports the outcome of syncing a local git commit into the
// emulated bare repository.
type GitHubSyncResult struct {
	Synced     bool     `json:"synced"`
	Repo       string   `json:"repo"`
	Branch     string   `json:"branch"`
	SourceRepo string   `json:"sourceRepo"`
	OldCommit  string   `json:"oldCommit,omitempty"`
	NewCommit  string   `json:"newCommit"`
	Dirty      bool     `json:"dirty,omitempty"`
	DirtyFiles []string `json:"dirtyFiles,omitempty"`
}

// SyncRepo advances/updates owner/repo's default branch (or target branch) in the
// stand-in bare repository to match ref (default HEAD) in sourceDir.
func (g *GitHubServer) SyncRepo(owner, repoName, sourceDir, ref string) (GitHubSyncResult, error) {
	owner = strings.TrimSpace(owner)
	repoName = strings.TrimSpace(repoName)
	key := strings.ToLower(owner + "/" + repoName)

	g.mu.Lock()
	rp, ok := g.repos[key]
	if !ok {
		g.mu.Unlock()
		return GitHubSyncResult{}, fmt.Errorf("repository %s/%s not found in local GitHub stand-in", owner, repoName)
	}
	src := strings.TrimSpace(sourceDir)
	if src == "" {
		src = rp.SourceRepo
	}
	if src == "" {
		g.mu.Unlock()
		return GitHubSyncResult{}, fmt.Errorf("sourceRepo path is required (neither configured nor passed)")
	}
	targetBranch := rp.DefaultBranch
	if targetBranch == "" {
		targetBranch = "main"
	}
	oldCommit, newCommit, err := g.pushSourceCommitToBareLocked(src, ref, rp.BareDir, targetBranch)
	if err != nil {
		g.mu.Unlock()
		return GitHubSyncResult{}, err
	}
	rp.SourceRepo = src
	if ref != "" {
		rp.SourceRef = ref
	}
	_ = g.saveStateLocked()
	g.mu.Unlock()

	var dirty bool
	var dirtyFiles []string
	if porcelain, pErr := g.gitStdout(src, "status", "--porcelain"); pErr == nil {
		for _, line := range strings.Split(strings.TrimRight(porcelain, "\r\n"), "\n") {
			if strings.TrimSpace(line) == "" {
				continue
			}
			dirty = true
			if len(dirtyFiles) < 20 {
				dirtyFiles = append(dirtyFiles, strings.TrimSpace(line))
			}
		}
	}
	if g.events != nil {
		g.events.Record(EventRecord{
			Kind:    "github_sync",
			Target:  rp.FullName,
			Message: fmt.Sprintf("synced %s (%s) from %s: %s -> %s", rp.FullName, targetBranch, src, shortSHA(oldCommit), shortSHA(newCommit)),
		})
	}
	return GitHubSyncResult{
		Synced:     true,
		Repo:       rp.FullName,
		Branch:     targetBranch,
		SourceRepo: src,
		OldCommit:  oldCommit,
		NewCommit:  newCommit,
		Dirty:      dirty,
		DirtyFiles: dirtyFiles,
	}, nil
}

func (e *Emulator) handleGitHubAccess(w http.ResponseWriter, r *http.Request) {
	if e.GitHub == nil {
		http.Error(w, "capabilities.github is not enabled", http.StatusNotFound)
		return
	}
	snap := e.GitHub.AccessSnapshot(r.URL.Query().Get("appId"), r.URL.Query().Get("repo"))
	writeJSONResp(w, http.StatusOK, snap)
}

func (e *Emulator) handleGitHubAccessGrant(w http.ResponseWriter, r *http.Request) {
	if e.GitHub == nil {
		http.Error(w, "capabilities.github is not enabled", http.StatusNotFound)
		return
	}
	var req struct {
		AppID          string `json:"appId"`
		Repo           string `json:"repo"`
		InstallationID int64  `json:"installationId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && err != io.EOF {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entry, err := e.GitHub.GrantRepoAccess(req.AppID, req.Repo, req.InstallationID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSONResp(w, http.StatusOK, entry)
}

func (e *Emulator) handleGitHubAccessRevoke(w http.ResponseWriter, r *http.Request) {
	if e.GitHub == nil {
		http.Error(w, "capabilities.github is not enabled", http.StatusNotFound)
		return
	}
	var req struct {
		AppID          string `json:"appId"`
		Repo           string `json:"repo"`
		InstallationID int64  `json:"installationId"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && err != io.EOF {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	entry, err := e.GitHub.RevokeRepoAccess(req.AppID, req.Repo, req.InstallationID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSONResp(w, http.StatusOK, entry)
}

func (e *Emulator) handleGitHubStatus(w http.ResponseWriter, r *http.Request) {
	if e.GitHub == nil {
		http.Error(w, "capabilities.github is not enabled", http.StatusNotFound)
		return
	}
	overrides := map[string]string{}
	for _, item := range r.URL.Query()["from"] {
		if k, v, ok := strings.Cut(item, "="); ok {
			overrides[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
		}
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"repositories": e.GitHub.RepoSyncStatus(overrides),
	})
}

func (e *Emulator) handleGitHubSyncRepo(w http.ResponseWriter, r *http.Request) {
	if e.GitHub == nil {
		http.Error(w, "capabilities.github is not enabled", http.StatusNotFound)
		return
	}
	owner := strings.TrimSpace(r.PathValue("owner"))
	repo := strings.TrimSpace(r.PathValue("repo"))
	var req struct {
		SourceRepo string `json:"sourceRepo"`
		Ref        string `json:"ref"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req); err != nil && err != io.EOF {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	res, err := e.GitHub.SyncRepo(owner, repo, req.SourceRepo, req.Ref)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}
