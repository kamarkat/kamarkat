package emulator

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	analyticscube "github.com/kamarkat/kamarkat/packages/analytics-cube"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// The emulator-only analytics control API, under the control plane.
const (
	AnalyticsControlPrefix = "/__emu/analytics/"
	AnalyticsClockPath     = AnalyticsControlPrefix + "clock" // POST {"advanceDays": n}
)

// Kubernetes service-account issuer discovery, and Cube Store's readiness.
const (
	k8sOIDCDiscoveryPath = "/.well-known/openid-configuration"
	k8sJWKSPath          = "/openid/v1/jwks"
	cubestoreReadyPath   = "/readyz"
)

// analyticsTokenSeconds is a projected token's lifetime (ADR-123 §7a: at most
// 10 minutes); tokens are rewritten at half of it, as the kubelet does.
const analyticsTokenSeconds = 600

// Variables a declared workload receives. File variables name 0600 files; no
// credential is ever in the environment.
const (
	EnvAnalyticsDBHost           = "ANALYTICS_DB_HOST"
	EnvAnalyticsDBPort           = "ANALYTICS_DB_PORT"
	EnvAnalyticsDBName           = "ANALYTICS_DB_NAME"
	EnvAnalyticsDBUser           = "ANALYTICS_DB_USER"
	EnvAnalyticsDBPasswordFile   = "ANALYTICS_DB_PASSWORD_FILE"
	EnvAnalyticsDBSSLMode        = "ANALYTICS_DB_SSLMODE"
	EnvAnalyticsCubeURL          = "ANALYTICS_CUBE_URL"
	EnvAnalyticsTokenFile        = "ANALYTICS_TOKEN_FILE"
	EnvAnalyticsRegistry         = "ANALYTICS_REGISTRY"
	EnvAnalyticsSigningURL       = "ANALYTICS_SIGNING_URL"
	EnvAnalyticsSigningTokenFile = "ANALYTICS_SIGNING_TOKEN_FILE"
)

// AnalyticsSupervisor runs capabilities.analytics (ADR-123 §9): the raw schema
// and its roles, the pinned Cube and Cube Store, the platform Cube
// configuration, a local OCI registry, the builder-workload signing key, and
// the shared model-set reconciler, all on loopback.
type AnalyticsSupervisor struct {
	CubeURL      string // Cube's REST API base, .../cubejs-api
	RegistryHost string // host:port of the local OCI registry
	SigningURL   string

	cfg       Config
	decl      analytics.Declaration
	names     analytics.Names
	dir       string
	rt        AnalyticsRuntime
	adminURL  string // superuser, on the application's analytics database
	pgHost    string
	pgPort    int
	saOf      map[string]string // workload (app) -> ServiceAccount
	clientset kubernetes.Interface
	dyn       dynamic.Interface

	regMu        sync.Mutex
	registry     analytics.Registry
	registryPath string
	statusToken  string
	trust        analytics.TrustPolicy
	store        *analytics.MemStore
	dbtPassword  string
	ingestPWFile string

	procs   []*obsProc
	servers []*http.Server
	runCtx  context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	recMu   sync.Mutex
	tokens  map[string]bool
	lastRet time.Time
}

// StartAnalytics provisions and starts the capability from the verified cache.
// It downloads nothing.
func StartAnalytics(ctx context.Context, cfg Config, stateDir string, pg *PostgresSupervisor, restCfg *rest.Config, clientset kubernetes.Interface) (*AnalyticsSupervisor, error) {
	if pg == nil || pg.AdminURL == "" {
		return nil, fmt.Errorf("capabilities.analytics needs the emulator's Postgres (run `kakt emu fetch postgres`)")
	}
	rt, err := ResolveCachedAnalyticsRuntime()
	if err != nil {
		return nil, err
	}
	names, err := analytics.NewNames(cfg.TenantID, cfg.AppID)
	if err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(stateDir, "analytics")
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	for _, d := range []string{"secrets", "models", "tokens", "work", "cubestore", "cube-app"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return nil, err
		}
	}
	pgu, err := url.Parse(pg.AdminURL)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.Atoi(pgu.Port())
	s := &AnalyticsSupervisor{
		cfg: cfg, decl: *cfg.Analytics, names: names, dir: dir, rt: rt,
		pgHost: pgu.Hostname(), pgPort: port, clientset: clientset, dyn: dyn,
		saOf: map[string]string{}, tokens: map[string]bool{},
	}
	for _, a := range cfg.Apps {
		s.saOf[a.Name] = strings.TrimSpace(a.Identity)
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.runCtx, s.cancel = runCtx, cancel
	if err := s.provision(ctx, pg.AdminURL); err != nil {
		s.Stop()
		return nil, err
	}
	if err := s.startRegistryAndSigner(); err != nil {
		s.Stop()
		return nil, err
	}
	if err := s.startCube(ctx); err != nil {
		s.Stop()
		return nil, err
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.controlLoop(runCtx)
	}()
	return s, nil
}

func analyticsSecret(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s *AnalyticsSupervisor) secretFile(name, value string) (string, error) {
	p := filepath.Join(s.dir, "secrets", name)
	return p, os.WriteFile(p, []byte(value), 0o600)
}

// provision creates the application's analytics database, raw schema, roles
// and credentials (ADR-123 §2, §3), exactly as on a cluster.
func (s *AnalyticsSupervisor) provision(ctx context.Context, adminURL string) error {
	var pw analytics.Passwords
	for _, p := range []*string{&pw.Ingest, &pw.DBT, &pw.Cube} {
		v, err := analyticsSecret(24)
		if err != nil {
			return err
		}
		*p = v
	}
	if err := analytics.ProvisionDatabase(ctx, adminURL, s.names); err != nil {
		return fmt.Errorf("analytics database: %w", err)
	}
	appURL, err := replaceURLDatabase(adminURL, s.names.Database())
	if err != nil {
		return err
	}
	s.adminURL = appURL
	if err := analytics.ProvisionRaw(ctx, appURL, s.names, pw, s.decl.Limits); err != nil {
		return fmt.Errorf("analytics raw schema: %w", err)
	}
	if s.ingestPWFile, err = s.secretFile("ingest.password", pw.Ingest); err != nil {
		return err
	}
	if _, err = s.secretFile("dbt.password", pw.DBT); err != nil {
		return err
	}
	cubePW, err := s.secretFile("cube.password", pw.Cube)
	if err != nil {
		return err
	}
	s.dbtPassword = filepath.Join(s.dir, "secrets", "dbt.password")
	if s.statusToken, err = analyticsSecret(32); err != nil {
		return err
	}
	statusFile, err := s.secretFile("status.token", s.statusToken)
	if err != nil {
		return err
	}

	// The cluster's service-account issuer and keys, for Cube's offline check.
	disc, err := s.clientset.CoreV1().RESTClient().Get().AbsPath(k8sOIDCDiscoveryPath).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("reading the service-account issuer: %w", err)
	}
	var oidc struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(disc, &oidc); err != nil || oidc.Issuer == "" {
		return fmt.Errorf("the API server publishes no service-account issuer")
	}
	jwks, err := s.clientset.CoreV1().RESTClient().Get().AbsPath(k8sJWKSPath).DoRaw(ctx)
	if err != nil {
		return fmt.Errorf("reading the service-account keys: %w", err)
	}
	jwksFile := filepath.Join(s.dir, "jwks.json")
	if err := os.WriteFile(jwksFile, jwks, 0o600); err != nil {
		return err
	}

	callers := map[string][]string{}
	for _, w := range s.decl.CallingWorkloads {
		callers[s.saOf[w]] = []string{}
	}
	s.registryPath = filepath.Join(s.dir, "registry.json")
	s.registry = analytics.Registry{
		ModelsRoot: filepath.Join(s.dir, "models"), Audience: analytics.CubeAudience, Issuer: oidc.Issuer,
		JWKSFile: jwksFile, StatusTokenFile: statusFile,
		Apps: map[string]analytics.RegistryApp{s.cfg.AppID: {
			Namespace: s.cfg.Namespace, Workloads: callers,
			DB:     analytics.RegistryDB{Host: s.pgHost, Port: s.pgPort, Database: s.names.Database(), User: s.names.CubeRole(), PasswordFile: cubePW, SSLMode: analytics.SSLModeDisable},
			Limits: s.decl.Limits, Digests: map[string]string{}, Pending: map[string]string{},
		}},
	}
	return s.registry.Save(s.registryPath)
}

// startRegistryAndSigner starts the platform registry and the builder-workload
// signing endpoint (ADR-123 §4, §4a, §9): the shared Service on loopback, with
// an in-memory store and a per-instance key.
func (s *AnalyticsSupervisor) startRegistryAndSigner() error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	keyID, err := analytics.KeyID(&key.PublicKey)
	if err != nil {
		return err
	}
	builders := map[string]bool{}
	for _, b := range s.decl.Builders {
		builders[analytics.BuilderWorkloadIDScheme+s.cfg.Namespace+"/"+s.saOf[b.Workload]] = true
	}
	s.trust = analytics.TrustPolicy{PublicKey: &key.PublicKey, Builders: builders, Repositories: s.decl.SourceRepositories}
	s.store = analytics.NewMemStore()
	signer := analytics.LocalSigner{Key: key, ID: keyID}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	s.RegistryHost = ln.Addr().String()
	s.SigningURL = "http://" + s.RegistryHost
	svc := &analytics.Service{
		Reviewer: analytics.KubeReviewer{Client: s.clientset},
		Builders: func(id string) (analytics.BuilderApp, bool) {
			if !builders[id] {
				return analytics.BuilderApp{}, false
			}
			return analytics.BuilderApp{App: s.cfg.AppID, Signer: signer}, true
		},
		Store: s.store,
		Host:  s.RegistryHost,
	}
	srv := &http.Server{Handler: svc.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	s.servers = append(s.servers, srv)
	return nil
}

// startCube starts Cube Store and Cube with the platform configuration, both
// on loopback.
func (s *AnalyticsSupervisor) startCube(ctx context.Context) error {
	ports := make([]int, 4)
	for i := range ports {
		p, err := freeLoopbackPort()
		if err != nil {
			return err
		}
		ports[i] = p
	}
	csDir := filepath.Join(s.dir, "cubestore")
	addr := func(p int) string { return "127.0.0.1:" + strconv.Itoa(p) }
	csEnv := []string{
		"PATH=/usr/bin:/bin", "HOME=" + csDir,
		"CUBESTORE_DATA_DIR=" + filepath.Join(csDir, "data"), "CUBESTORE_REMOTE_DIR=" + filepath.Join(csDir, "remote"),
		"CUBESTORE_SERVER_NAME=" + addr(ports[0]), "CUBESTORE_BIND_ADDR=" + addr(ports[0]),
		"CUBESTORE_HTTP_BIND_ADDR=" + addr(ports[1]), "CUBESTORE_STATUS_BIND_ADDR=" + addr(ports[2]),
		"CUBESTORE_TELEMETRY=false", "CUBESTORE_LOG_LEVEL=warn",
	}
	if err := s.start(ctx, artCubestored, s.rt.Cubestored, nil, csEnv, "", "http://"+addr(ports[2])+cubestoreReadyPath, http.StatusOK); err != nil {
		return err
	}

	app := filepath.Join(s.dir, "cube-app")
	for _, n := range []string{"cube.js", "server.js"} {
		b, err := fs.ReadFile(analyticscube.Files, n)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(app, n), b, 0o600); err != nil {
			return err
		}
	}
	if err := os.Symlink(filepath.Join(s.rt.CubeDir, "node_modules"), filepath.Join(app, "node_modules")); err != nil {
		return err
	}
	cubeEnv := []string{
		"PATH=" + filepath.Dir(s.rt.Node) + ":/usr/bin:/bin", "HOME=" + app, "NODE_ENV=production",
		"PORT=" + strconv.Itoa(ports[3]), analytics.EnvCubeBind + "=127.0.0.1", analytics.EnvCubeRegistry + "=" + s.registryPath,
		"CUBEJS_DB_TYPE=postgres", "CUBEJS_CUBESTORE_HOST=127.0.0.1", "CUBEJS_CUBESTORE_PORT=" + strconv.Itoa(ports[1]),
		"CUBEJS_DEV_MODE=false", "CUBEJS_TELEMETRY=false",
	}
	base := "http://" + addr(ports[3])
	// Functional readiness: the platform's checkAuth answering 401 proves Cube
	// loaded the platform configuration and is serving.
	if err := s.start(ctx, "cube", s.rt.Node, []string{"server.js"}, cubeEnv, app, base+analytics.CubeAPIPath+analytics.CubeMetaPath, http.StatusUnauthorized); err != nil {
		return err
	}
	s.CubeURL = base + analytics.CubeAPIPath
	return nil
}

func (s *AnalyticsSupervisor) start(ctx context.Context, name, bin string, args, env []string, dir, readyURL string, readyCode int) error {
	logs := &bytes.Buffer{}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Dir = dir
	cmd.Stdout = logs
	cmd.Stderr = logs
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting %s: %w", name, err)
	}
	pgid, _ := syscall.Getpgid(cmd.Process.Pid)
	s.procs = append(s.procs, &obsProc{name: name, cmd: cmd, pgid: pgid, logs: logs})
	deadline := time.Now().Add(60 * time.Second)
	probe := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if res, err := probe.Get(readyURL); err == nil {
			_ = res.Body.Close()
			if res.StatusCode == readyCode {
				return nil
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("%s not ready at %s within 60s; logs:\n%s", name, readyURL, RedactSecrets(lastChars(logs.String(), 4000)))
}

// Stop stops the reconciler, the servers and the processes.
func (s *AnalyticsSupervisor) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.wg.Wait()
	for _, srv := range s.servers {
		_ = srv.Close()
	}
	for i := len(s.procs) - 1; i >= 0; i-- {
		p := s.procs[i]
		if p.pgid > 0 {
			_ = syscall.Kill(-p.pgid, syscall.SIGTERM)
		}
		done := make(chan struct{})
		go func() { _ = p.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = syscall.Kill(-p.pgid, syscall.SIGKILL)
			<-done
		}
	}
}

// ApplyToApp gives a declared workload its variables (and starts refreshing its
// projected tokens), as the platform-workload chart does on a cluster.
func (s *AnalyticsSupervisor) ApplyToApp(app AppSpec, podName string, target *ImageTarget) error {
	if target.Env == nil {
		target.Env = map[string]string{}
	}
	sa := s.saOf[app.Name]
	tokenDir := filepath.Join(s.dir, "tokens", podName)
	if app.Name == s.decl.IngestionWorkload {
		target.Env[EnvAnalyticsDBHost] = s.pgHost
		target.Env[EnvAnalyticsDBPort] = strconv.Itoa(s.pgPort)
		target.Env[EnvAnalyticsDBName] = s.names.Database()
		target.Env[EnvAnalyticsDBUser] = s.names.IngestRole()
		target.Env[EnvAnalyticsDBPasswordFile] = s.ingestPWFile
		target.Env[EnvAnalyticsDBSSLMode] = analytics.SSLModeDisable
	}
	for _, w := range s.decl.CallingWorkloads {
		if w == app.Name {
			target.Env[EnvAnalyticsCubeURL] = s.CubeURL
			target.Env[EnvAnalyticsTokenFile] = filepath.Join(tokenDir, analytics.CubeAudience)
			s.refreshToken(podName, sa, analytics.CubeAudience, target.Env[EnvAnalyticsTokenFile])
		}
	}
	for _, b := range s.decl.Builders {
		if b.Workload == app.Name {
			target.Env[EnvAnalyticsRegistry] = s.RegistryHost
			target.Env[EnvAnalyticsSigningURL] = s.SigningURL
			target.Env[EnvAnalyticsSigningTokenFile] = filepath.Join(tokenDir, analytics.SigningAudience)
			s.refreshToken(podName, sa, analytics.SigningAudience, target.Env[EnvAnalyticsSigningTokenFile])
		}
	}
	return nil
}

// refreshToken keeps a pod-bound projected token for audience at path, as the
// kubelet does: 10-minute tokens, rewritten atomically every 5 minutes. A
// workload reads the file on every request.
func (s *AnalyticsSupervisor) refreshToken(pod, sa, audience, path string) {
	s.recMu.Lock()
	key := pod + "/" + audience
	if s.tokens[key] {
		s.recMu.Unlock()
		return
	}
	s.tokens[key] = true
	s.recMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ctx := s.runCtx
		exp := int64(analyticsTokenSeconds)
		for {
			wait := 300 * time.Millisecond
			p, err := s.clientset.CoreV1().Pods(s.cfg.Namespace).Get(ctx, pod, metav1.GetOptions{})
			if err == nil {
				tr, terr := s.clientset.CoreV1().ServiceAccounts(s.cfg.Namespace).CreateToken(ctx, sa, &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{
					Audiences: []string{audience}, ExpirationSeconds: &exp,
					BoundObjectRef: &authenticationv1.BoundObjectReference{Kind: "Pod", APIVersion: "v1", Name: p.Name, UID: p.UID},
				}}, metav1.CreateOptions{})
				if terr == nil {
					tmp := path + ".tmp"
					if os.WriteFile(tmp, []byte(tr.Status.Token), 0o600) == nil && os.Rename(tmp, path) == nil {
						wait = analyticsTokenSeconds / 2 * time.Second
					}
				}
			} else if !apierrors.IsNotFound(err) {
				wait = 2 * time.Second
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

// AllowedAddrs are the loopback addresses declared workloads reach.
func (s *AnalyticsSupervisor) AllowedAddrs() []string {
	return []string{hostPortFromURL(s.CubeURL), s.RegistryHost, hostPortFromURL(s.SigningURL), net.JoinHostPort(s.pgHost, strconv.Itoa(s.pgPort))}
}

// --- the reconciler's environment (analytics.Environment) ---

func (s *AnalyticsSupervisor) Fetch(ctx context.Context, ref string) (analytics.Fetched, error) {
	host, repo, digest, err := analytics.SplitArtefactRef(ref)
	if err != nil {
		return analytics.Fetched{}, err
	}
	if host != s.RegistryHost {
		return analytics.Fetched{}, fmt.Errorf("admission: %s is not the emulator's registry (%s)", host, s.RegistryHost)
	}
	return analytics.FetchStored(ctx, s.store, s.cfg.AppID, repo, digest)
}

func (s *AnalyticsSupervisor) Runner() analytics.DBTRunner {
	work := filepath.Join(s.dir, "work")
	return analytics.ExecDBT{Executable: s.rt.DBT, WorkDir: work, Env: []string{"PATH=/usr/bin:/bin", "HOME=" + work, "DBT_SEND_ANONYMOUS_USAGE_STATS=false"}}
}

func (s *AnalyticsSupervisor) WorkDir() string { return filepath.Join(s.dir, "work") }

func (s *AnalyticsSupervisor) Publish(_ context.Context, app, digest, schemaName string, models map[string][]byte) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	if err := s.registry.WriteModels(app, digest, models); err != nil {
		return err
	}
	e := s.registry.Apps[app]
	if _, ready := e.Digests[digest]; !ready {
		e.Pending[digest] = schemaName
	}
	s.registry.Apps[app] = e
	return s.registry.Save(s.registryPath)
}

func (s *AnalyticsSupervisor) Activate(_ context.Context, app, digest string) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	e := s.registry.Apps[app]
	if sc, ok := e.Pending[digest]; ok {
		e.Digests[digest] = sc
		delete(e.Pending, digest)
	}
	if _, ok := e.Digests[digest]; !ok {
		return fmt.Errorf("model set %s was never published", digest)
	}
	s.registry.Apps[app] = e
	return s.registry.Save(s.registryPath)
}

func (s *AnalyticsSupervisor) Retire(_ context.Context, app, digest string) error {
	s.regMu.Lock()
	defer s.regMu.Unlock()
	e := s.registry.Apps[app]
	delete(e.Digests, digest)
	delete(e.Pending, digest)
	s.registry.Apps[app] = e
	if err := s.registry.Save(s.registryPath); err != nil {
		return err
	}
	return s.registry.RemoveModels(app, digest)
}

func (s *AnalyticsSupervisor) ProbeCubes(ctx context.Context, app, digest string) ([]string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.CubeURL+analytics.CubeMetaPath, nil)
	req.Header.Set(analytics.HeaderAuthorization, s.statusToken)
	req.Header.Set(analytics.HeaderApp, app)
	req.Header.Set(analytics.HeaderDigest, digest)
	res, err := (&http.Client{Timeout: 2 * time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Cube could not load the models: HTTP %d: %s", res.StatusCode, lastChars(string(b), 1500))
	}
	var meta struct {
		Cubes []struct {
			Name string `json:"name"`
		} `json:"cubes"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return nil, err
	}
	var out []string
	for _, c := range meta.Cubes {
		out = append(out, c.Name)
	}
	return out, nil
}

// --- the controller loop ---

func (s *AnalyticsSupervisor) reconcileApp() analytics.App {
	return analytics.App{
		ID: s.cfg.AppID, Names: s.names, Namespace: s.cfg.Namespace, AdminDBURL: s.adminURL,
		DBT:   analytics.DBTConnection{Host: s.pgHost, Port: s.pgPort, Database: s.names.Database(), User: s.names.DBTRole(), PasswordFile: s.dbtPassword, SSLMode: analytics.SSLModeDisable},
		Trust: s.trust,
	}
}

func (s *AnalyticsSupervisor) controlLoop(ctx context.Context) {
	rec := &analytics.Reconciler{Env: s, Now: time.Now}
	loop := &analytics.ModelSetLoop{Dyn: s.dyn}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		s.maintainRaw(ctx)
		loop.Sync(ctx, s.cfg.Namespace, s.reconcileApp(), rec)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// maintainRaw keeps the raw partitions ahead and applies retention, hourly.
func (s *AnalyticsSupervisor) maintainRaw(ctx context.Context) {
	if time.Since(s.lastRet) < time.Hour {
		return
	}
	if err := s.applyRaw(ctx); err == nil {
		s.lastRet = time.Now()
	}
}

func (s *AnalyticsSupervisor) applyRaw(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.adminURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	if err := analytics.EnsurePartitions(ctx, conn); err != nil {
		return err
	}
	return analytics.ApplyRetention(ctx, conn, s.decl.RetentionDays, s.decl.IdempotencyHorizonDays)
}

func controlError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set(analytics.HeaderContentType, analytics.MediaTypeJSON)
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// ControlHandler serves the emulator-only analytics controls under
// AnalyticsControlPrefix:
//
//	POST AnalyticsClockPath {"advanceDays": n}
//
// moves the platform clock (landing time and retention) forward n days, then
// creates partitions and applies retention at once, waiting for any running
// build. It answers with the platform time and the retention boundary.
func (s *AnalyticsSupervisor) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(http.MethodPost+" "+AnalyticsClockPath, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			AdvanceDays int `json:"advanceDays"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil || req.AdvanceDays < 1 {
			controlError(w, http.StatusBadRequest, "analytics clock: advanceDays must be a positive whole number of days")
			return
		}
		conn, err := pgx.Connect(r.Context(), s.adminURL)
		if err != nil {
			controlError(w, http.StatusBadGateway, "analytics clock: "+err.Error())
			return
		}
		defer conn.Close(r.Context())
		if err := analytics.AdvanceClock(r.Context(), conn, time.Duration(req.AdvanceDays)*24*time.Hour); err != nil {
			controlError(w, http.StatusInternalServerError, "analytics clock: "+err.Error())
			return
		}
		if err := s.applyRaw(r.Context()); err != nil {
			controlError(w, http.StatusInternalServerError, "analytics retention: "+err.Error())
			return
		}
		var now time.Time
		if err := conn.QueryRow(r.Context(), `SELECT raw.platform_now()`).Scan(&now); err != nil {
			controlError(w, http.StatusInternalServerError, err.Error())
			return
		}
		boundary, err := analytics.RetentionBoundary(r.Context(), conn)
		if err != nil {
			controlError(w, http.StatusInternalServerError, err.Error())
			return
		}
		w.Header().Set(analytics.HeaderContentType, analytics.MediaTypeJSON)
		_ = json.NewEncoder(w).Encode(map[string]string{"now": now.UTC().Format(time.RFC3339), "retentionBoundary": boundary})
	})
	return mux
}
