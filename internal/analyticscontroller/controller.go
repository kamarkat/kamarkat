// Package analyticscontroller is analytics-controller (ADR-123 §5): the
// managed-cluster runtime of the analytics capability. The capability's logic
// is internal/platform/analytics, the same code `kakt emu` runs; this package
// supplies the cluster's half of it — the per-application databases' schema
// and retention, the platform registry and signing (OpenBao transit), dbt
// builds as Jobs, Cube's serving bundle, and which serving components run.
package analyticscontroller

import (
	"archive/tar"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// Paths inside the Cube pod, shared by the controller (which names them in the
// serving registry) and the platform-analytics chart (which mounts them).
const (
	// CubeServingDir is the sync sidecar's emptyDir: registry.json, models/, jwks.json.
	CubeServingDir = "/var/run/kamarkat/analytics/serving"
	// CubeStatusTokenFile is the controller's /meta probe credential.
	CubeStatusTokenFile = "/var/run/kamarkat/analytics/status/token"
	// CubeCredentialsDir holds one file per application: its Cube password.
	CubeCredentialsDir = "/var/run/kamarkat/analytics/cube-credentials"
	// StatusTokenKey is the key of the status token Secret.
	StatusTokenKey = "token"
)

// Config is analytics-controller's configuration; every field is required.
type Config struct {
	Namespace string // platform-analytics
	Cluster   string // the managed cluster's name
	Listen    string // the HTTP listener, e.g. :8080
	// ServiceHost is host:port as workloads reach the controller: the registry
	// builders push to (ANALYTICS_REGISTRY) and the signing URL's host.
	ServiceHost string
	DBHost      string // analytics-cnpg-rw.<namespace>.svc
	DBPort      int
	// SuperuserDir holds the CNPG superuser's username and password files.
	SuperuserDir string
	// OpenBao: its address, the cluster's auth mount, the projected token
	// (audience openbao) and an extra CA file (empty: system roots only).
	OpenBaoAddr      string
	OpenBaoCAFile    string
	OpenBaoTokenFile string
	DBTImage         string // the analytics-dbt image, by digest
	CubeURL          string // Cube's Service base, http://host:port
	// The serving components the controller scales, and their running size.
	CubeDeployment       string
	CubeStoreStatefulSet string
	CubeReplicas         int32
	CubeStoreReplicas    int32
	// StatusTokenSecret holds the probe credential Cube mounts.
	StatusTokenSecret string
	// CubeServiceAccount is the only identity the serving bundle is served to.
	CubeServiceAccount string
	WorkDir            string // writable scratch
}

// Validate refuses a missing field.
func (c Config) Validate() error {
	var missing []string
	for name, v := range map[string]string{
		"namespace": c.Namespace, "cluster": c.Cluster, "listen": c.Listen, "service-host": c.ServiceHost,
		"db-host": c.DBHost, "superuser-dir": c.SuperuserDir, "openbao-addr": c.OpenBaoAddr,
		"openbao-token-file": c.OpenBaoTokenFile, "dbt-image": c.DBTImage, "cube-url": c.CubeURL,
		"cube-deployment": c.CubeDeployment, "cubestore-statefulset": c.CubeStoreStatefulSet,
		"status-token-secret": c.StatusTokenSecret, "cube-service-account": c.CubeServiceAccount, "work-dir": c.WorkDir,
	} {
		if strings.TrimSpace(v) == "" {
			missing = append(missing, "--"+name)
		}
	}
	if c.DBPort <= 0 {
		missing = append(missing, "--db-port")
	}
	if c.CubeReplicas < 1 || c.CubeStoreReplicas < 1 {
		missing = append(missing, "--cube-replicas and --cubestore-replicas (at least 1)")
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return fmt.Errorf("analytics-controller: required: %s", strings.Join(missing, ", "))
	}
	return nil
}

// Controller is the running analytics-controller.
type Controller struct {
	cfg    Config
	client kubernetes.Interface
	dyn    dynamic.Interface
	store  *PGStore
	bao    *OpenBao
	svc    *artefacttrust.Service
	loop   *analytics.ModelSetLoop
	issuer string

	superUser, superPassword string
	statusToken              string

	mu       sync.Mutex
	tenants  map[string]Tenant
	keys     map[string]appKey  // app -> its signing key
	registry analytics.Registry // ModelsRoot is the controller's own copy
	builds   map[string]string  // app -> the project dir its running build serves
	schemaOK map[string]bool    // app -> raw schema provisioned this run
	lastRaw  map[string]time.Time
	lastGC   time.Time
}

type appKey struct {
	pub     *ecdsa.PublicKey
	signer  artefacttrust.Signer
	fetched time.Time
}

// keyRefresh is how often a transit public key is re-read.
const keyRefresh = time.Hour

// New connects to the cluster, analytics-cnpg and OpenBao.
func New(ctx context.Context, cfg Config, client kubernetes.Interface, dyn dynamic.Interface) (*Controller, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := &Controller{cfg: cfg, client: client, dyn: dyn, loop: &analytics.ModelSetLoop{Dyn: dyn},
		tenants: map[string]Tenant{}, keys: map[string]appKey{}, builds: map[string]string{},
		schemaOK: map[string]bool{}, lastRaw: map[string]time.Time{}}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"username", &c.superUser}, {"password", &c.superPassword}} {
		b, err := os.ReadFile(filepath.Join(cfg.SuperuserDir, f.name))
		if err != nil {
			return nil, fmt.Errorf("read the analytics-cnpg superuser %s: %w", f.name, err)
		}
		*f.dst = strings.TrimSpace(string(b))
	}
	var err error
	if c.store, err = OpenPGStore(ctx, c.dbURL("postgres"), c.dbURL(ArtefactsDatabase)); err != nil {
		return nil, err
	}
	if c.bao, err = NewOpenBao(cfg.OpenBaoAddr, "spoke-"+cfg.Cluster, cfg.OpenBaoTokenFile, cfg.OpenBaoCAFile); err != nil {
		return nil, err
	}
	if c.statusToken, err = c.ensureStatusToken(ctx); err != nil {
		return nil, err
	}
	disc, err := client.CoreV1().RESTClient().Get().AbsPath("/.well-known/openid-configuration").DoRaw(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the service-account issuer: %w", err)
	}
	var oidc struct {
		Issuer string `json:"issuer"`
	}
	if err := json.Unmarshal(disc, &oidc); err != nil || oidc.Issuer == "" {
		return nil, fmt.Errorf("the API server publishes no service-account issuer")
	}
	c.issuer = oidc.Issuer
	models := filepath.Join(cfg.WorkDir, "models")
	if err := os.MkdirAll(models, 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(cfg.WorkDir, "work"), 0o700); err != nil {
		return nil, err
	}
	c.registry = analytics.Registry{ModelsRoot: models, Audience: analytics.CubeAudience, Issuer: c.issuer,
		JWKSFile: filepath.Join(CubeServingDir, "jwks.json"), StatusTokenFile: CubeStatusTokenFile,
		Apps: map[string]analytics.RegistryApp{}}
	c.svc = &artefacttrust.Service{Reviewer: analytics.KubeReviewer{Client: client}, Builders: c.builderApp, Store: c.store, Host: cfg.ServiceHost}
	return c, nil
}

func (c *Controller) dbURL(database string) string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.superUser, c.superPassword), Host: fmt.Sprintf("%s:%d", c.cfg.DBHost, c.cfg.DBPort),
		Path: "/" + database, RawQuery: "sslmode=" + analytics.SSLModeRequire}
	return u.String()
}

// ensureStatusToken creates the probe credential once and returns it.
func (c *Controller) ensureStatusToken(ctx context.Context) (string, error) {
	secrets := c.client.CoreV1().Secrets(c.cfg.Namespace)
	s, err := secrets.Get(ctx, c.cfg.StatusTokenSecret, metav1.GetOptions{})
	if err == nil {
		if v := strings.TrimSpace(string(s.Data[StatusTokenKey])); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("secret %s has no %s", c.cfg.StatusTokenSecret, StatusTokenKey)
	}
	if !apierrors.IsNotFound(err) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	v := hex.EncodeToString(b)
	_, err = secrets.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: c.cfg.StatusTokenSecret, Namespace: c.cfg.Namespace},
		Data: map[string][]byte{StatusTokenKey: []byte(v)}}, metav1.CreateOptions{})
	if err != nil {
		return "", err
	}
	return v, nil
}

// builderApp resolves an authenticated builder to its application.
func (c *Controller) builderApp(id string) (artefacttrust.BuilderApp, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for app, t := range c.tenants {
		if t.Builders()[id] {
			return artefacttrust.BuilderApp{App: app, Signer: c.signer(app)}, true
		}
	}
	return artefacttrust.BuilderApp{}, false
}

// signer is the application's transit signer, or one that names why it can't
// sign yet. Called with mu held.
func (c *Controller) signer(app string) artefacttrust.Signer {
	if k, ok := c.keys[app]; ok {
		return k.signer
	}
	return missingKey(app)
}

type missingKey string

func (m missingKey) Sign(context.Context, []byte) ([]byte, error) {
	return nil, fmt.Errorf("application %s has no signing key yet: hub-operator provisions it in OpenBao transit", string(m))
}
func (m missingKey) KeyID() string { return "" }

// Handler serves the registry, signing, the serving bundle and build projects.
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	svc := c.svc.Handler()
	mux.Handle(artefacttrust.RegistryAPIPrefix, svc)
	mux.Handle(http.MethodPost+" "+artefacttrust.SignPath, svc)
	mux.HandleFunc(http.MethodGet+" "+analytics.ServingBundlePath, c.handleBundle)
	mux.HandleFunc(http.MethodGet+" "+analytics.BuildProjectPath, c.handleProject)
	mux.HandleFunc(http.MethodGet+" /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

// platformCaller authenticates a platform token and returns its ServiceAccount
// name in the controller's namespace.
func (c *Controller) platformCaller(r *http.Request) (string, int) {
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get(artefacttrust.HeaderAuthorization), artefacttrust.BearerPrefix))
	if token == "" {
		return "", http.StatusUnauthorized
	}
	user, err := c.svc.Reviewer.Review(r.Context(), token, analytics.ServingAudience)
	if errors.Is(err, artefacttrust.ErrUnauthenticated) {
		return "", http.StatusUnauthorized
	}
	if err != nil {
		return "", http.StatusBadGateway
	}
	sa, ok := strings.CutPrefix(user, artefacttrust.ServiceAccountUserPrefix+c.cfg.Namespace+":")
	if !ok {
		return "", http.StatusForbidden
	}
	return sa, 0
}

// Bundle is what Cube's sync sidecar mirrors: the registry, with Cube-side
// paths, and every served model file under models/<app>/<digest hex>/.
type Bundle struct {
	Version  string             `json:"version"`
	Registry analytics.Registry `json:"registry"`
	Models   map[string]string  `json:"models"`
}

func (c *Controller) bundle() (Bundle, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reg := c.registry
	reg.ModelsRoot = filepath.Join(CubeServingDir, "models")
	models := map[string]string{}
	err := filepath.WalkDir(c.registry.ModelsRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasSuffix(filepath.Dir(p), ".tmp") {
			return err
		}
		rel, _ := filepath.Rel(c.registry.ModelsRoot, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		models[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		return Bundle{}, err
	}
	b, err := json.Marshal(struct {
		R analytics.Registry
		M map[string]string
	}{reg, models})
	if err != nil {
		return Bundle{}, err
	}
	return Bundle{Version: artefacttrust.DigestOf(b), Registry: reg, Models: models}, nil
}

func (c *Controller) handleBundle(w http.ResponseWriter, r *http.Request) {
	sa, code := c.platformCaller(r)
	if code == 0 && sa != c.cfg.CubeServiceAccount {
		code = http.StatusForbidden
	}
	if code != 0 {
		http.Error(w, "analytics serving: refused", code)
		return
	}
	b, err := c.bundle()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if r.Header.Get("If-None-Match") == b.Version {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("ETag", b.Version)
	w.Header().Set(artefacttrust.HeaderContentType, artefacttrust.MediaTypeJSON)
	_ = json.NewEncoder(w).Encode(b)
}

// handleProject streams the running build's dbt project to its Job, as a tar,
// to the application's own dbt ServiceAccount only.
func (c *Controller) handleProject(w http.ResponseWriter, r *http.Request) {
	sa, code := c.platformCaller(r)
	app, isDBT := strings.CutPrefix(sa, DBTServiceAccount(""))
	if code == 0 && !isDBT {
		code = http.StatusForbidden
	}
	if code != 0 {
		http.Error(w, "analytics build: refused", code)
		return
	}
	c.mu.Lock()
	dir, ok := c.builds[app]
	c.mu.Unlock()
	if !ok {
		http.Error(w, "analytics build: no build is running for "+app, http.StatusNotFound)
		return
	}
	tw := tar.NewWriter(w)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(&tar.Header{Name: filepath.ToSlash(rel), Mode: 0o644, Size: int64(len(b)), Typeflag: tar.TypeReg}); err != nil {
			return err
		}
		_, err = tw.Write(b)
		return err
	})
	if err != nil {
		log.Printf("analytics build: streaming the project of %s: %v", app, err)
		return
	}
	_ = tw.Close()
}

// Run reconciles until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	srv := &http.Server{Addr: c.cfg.Listen, Handler: c.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		c.pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case err := <-errc:
			return err
		case <-tick.C:
		}
	}
}

// pass is one reconciliation of every declaring application.
func (c *Controller) pass(ctx context.Context) {
	tenants, refused, err := ListTenants(ctx, c.dyn, c.cfg.Cluster)
	if err != nil {
		log.Printf("analytics: listing TenantAnalytics: %v", err)
		return
	}
	for app, e := range refused {
		log.Printf("analytics: refusing TenantAnalytics %s: %v", app, e)
	}
	c.mu.Lock()
	c.tenants = tenants
	for app := range c.registry.Apps {
		if _, ok := tenants[app]; !ok {
			delete(c.registry.Apps, app)
		}
	}
	c.mu.Unlock()

	total := 0
	for app, t := range tenants {
		n, err := c.modelSetCount(ctx, t.Spec.Namespace)
		if err != nil {
			log.Printf("analytics: %s: listing model sets: %v", app, err)
		}
		total += n
	}
	c.scale(ctx, total > 0)

	for app, t := range tenants {
		if err := c.prepare(ctx, app, t); err != nil {
			log.Printf("analytics: %s: %v", app, err)
			continue
		}
		env := &appEnv{c: c, t: t}
		rec := &analytics.Reconciler{Env: env, Now: time.Now}
		c.loop.Sync(ctx, t.Spec.Namespace, c.reconcileApp(app, t), rec)
	}
	if time.Since(c.lastGC) > 24*time.Hour {
		c.sweep(ctx, tenants)
		c.lastGC = time.Now()
	}
}

func (c *Controller) modelSetCount(ctx context.Context, ns string) (int, error) {
	list, err := c.dyn.Resource(analytics.ModelSetGVR).Namespace(ns).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, err
	}
	return len(list.Items), nil
}

// scale runs Cube and Cube Store only while the cluster has a model set
// (ADR-123 §1, the resource scope).
func (c *Controller) scale(ctx context.Context, on bool) {
	cube, store := int32(0), int32(0)
	if on {
		cube, store = c.cfg.CubeReplicas, c.cfg.CubeStoreReplicas
	}
	if s, err := c.client.AppsV1().StatefulSets(c.cfg.Namespace).GetScale(ctx, c.cfg.CubeStoreStatefulSet, metav1.GetOptions{}); err == nil && s.Spec.Replicas != store {
		s.Spec.Replicas = store
		if _, err := c.client.AppsV1().StatefulSets(c.cfg.Namespace).UpdateScale(ctx, c.cfg.CubeStoreStatefulSet, s, metav1.UpdateOptions{}); err != nil {
			log.Printf("analytics: scaling %s to %d: %v", c.cfg.CubeStoreStatefulSet, store, err)
		}
	}
	if s, err := c.client.AppsV1().Deployments(c.cfg.Namespace).GetScale(ctx, c.cfg.CubeDeployment, metav1.GetOptions{}); err == nil && s.Spec.Replicas != cube {
		s.Spec.Replicas = cube
		if _, err := c.client.AppsV1().Deployments(c.cfg.Namespace).UpdateScale(ctx, c.cfg.CubeDeployment, s, metav1.UpdateOptions{}); err != nil {
			log.Printf("analytics: scaling %s to %d: %v", c.cfg.CubeDeployment, cube, err)
		}
	}
}

// prepare provisions the raw schema once per run, keeps the partitions and
// retention current hourly, refreshes the signing key, and the registry entry.
func (c *Controller) prepare(ctx context.Context, app string, t Tenant) error {
	adminURL := c.dbURL(t.Spec.Database)
	if !c.schemaOK[app] {
		// Crossplane makes the database and roles; until they exist this fails
		// and is retried.
		if err := analytics.ProvisionSchema(ctx, adminURL, t.Names, t.Spec.Declaration.Limits); err != nil {
			return fmt.Errorf("raw schema: %w", err)
		}
		c.schemaOK[app] = true
	}
	if time.Since(c.lastRaw[app]) > time.Hour {
		conn, err := pgx.Connect(ctx, adminURL)
		if err != nil {
			return err
		}
		err = analytics.EnsurePartitions(ctx, conn)
		if err == nil {
			err = analytics.ApplyRetention(ctx, conn, t.Spec.Declaration.RetentionDays, t.Spec.Declaration.IdempotencyHorizonDays)
		}
		conn.Close(ctx)
		if err != nil {
			return fmt.Errorf("partitions and retention: %w", err)
		}
		c.lastRaw[app] = time.Now()
	}
	c.mu.Lock()
	k, have := c.keys[app]
	c.mu.Unlock()
	if !have || time.Since(k.fetched) > keyRefresh {
		name := TransitKeyName(c.cfg.Cluster, app)
		pub, err := c.bao.PublicKey(ctx, name)
		if err != nil {
			return fmt.Errorf("signing key: %w", err)
		}
		id, err := artefacttrust.KeyID(pub)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.keys[app] = appKey{pub: pub, signer: TransitSigner{Bao: c.bao, Key: name, ID: id}, fetched: time.Now()}
		c.mu.Unlock()
	}
	callers := map[string][]string{}
	for _, w := range t.Spec.Declaration.CallingWorkloads {
		callers[t.Spec.ServiceAccounts[w]] = []string{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.registry.Apps[app]
	if !ok {
		e = analytics.RegistryApp{Digests: map[string]string{}, Pending: map[string]string{}}
	}
	e.Namespace, e.Workloads, e.Limits = t.Spec.Namespace, callers, t.Spec.Declaration.Limits
	e.DB = analytics.RegistryDB{Host: c.cfg.DBHost, Port: c.cfg.DBPort, Database: t.Spec.Database, User: t.Spec.Roles.Cube,
		PasswordFile: filepath.Join(CubeCredentialsDir, app), SSLMode: analytics.SSLModeRequire}
	c.registry.Apps[app] = e
	return nil
}

func (c *Controller) reconcileApp(app string, t Tenant) analytics.App {
	c.mu.Lock()
	pub := c.keys[app].pub
	c.mu.Unlock()
	return analytics.App{
		ID: app, Names: t.Names, Namespace: t.Spec.Namespace, AdminDBURL: c.dbURL(t.Spec.Database),
		DBT: analytics.DBTConnection{Host: c.cfg.DBHost, Port: c.cfg.DBPort, Database: t.Spec.Database, User: t.Spec.Roles.DBT,
			PasswordFile: BuildPasswordFile, SSLMode: analytics.SSLModeRequire},
		Trust: artefacttrust.TrustPolicy{PublicKey: pub, Builders: t.Builders(), Repositories: t.Spec.Declaration.SourceRepositories},
	}
}

// sweep removes artefacts no model set names, past their retention.
func (c *Controller) sweep(ctx context.Context, tenants map[string]Tenant) {
	for app, t := range tenants {
		list, err := c.dyn.Resource(analytics.ModelSetGVR).Namespace(t.Spec.Namespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			continue
		}
		keep := map[string]bool{}
		for _, ms := range list.Items {
			ref := unstructuredString(ms.Object, "spec", "artefact")
			if _, repo, digest, err := artefacttrust.SplitArtefactRef(ref); err == nil {
				keep[repo+"@"+digest] = true
			}
		}
		if err := c.store.Sweep(ctx, app, keep); err != nil {
			log.Printf("analytics: %s: removing unreferenced artefacts: %v", app, err)
		}
	}
}

func unstructuredString(obj map[string]any, path ...string) string {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = m[p]
	}
	s, _ := cur.(string)
	return s
}

// appEnv is one application's analytics.Environment on a cluster.
type appEnv struct {
	c *Controller
	t Tenant
}

func (e *appEnv) app() string { return e.t.Spec.AppID }

func (e *appEnv) Fetch(ctx context.Context, ref string) (artefacttrust.Fetched, error) {
	host, repo, digest, err := artefacttrust.SplitArtefactRef(ref)
	if err != nil {
		return artefacttrust.Fetched{}, err
	}
	if host != e.c.cfg.ServiceHost {
		return artefacttrust.Fetched{}, fmt.Errorf("admission: %s is not the platform registry (%s)", host, e.c.cfg.ServiceHost)
	}
	return analytics.FetchStored(ctx, e.c.store, e.app(), repo, digest)
}

func (e *appEnv) Runner() analytics.DBTRunner {
	return JobDBT{Client: e.c.client, Namespace: e.c.cfg.Namespace, Image: e.c.cfg.DBTImage,
		ControllerURL: "http://" + e.c.cfg.ServiceHost, App: e.app(),
		Prepare: func(app, dir string) { e.c.mu.Lock(); e.c.builds[app] = dir; e.c.mu.Unlock() },
		Done:    func(app string) { e.c.mu.Lock(); delete(e.c.builds, app); e.c.mu.Unlock() }}
}

func (e *appEnv) WorkDir() string { return filepath.Join(e.c.cfg.WorkDir, "work") }

func (e *appEnv) Publish(_ context.Context, app, digest, schemaName string, models map[string][]byte) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	if err := e.c.registry.WriteModels(app, digest, models); err != nil {
		return err
	}
	a := e.c.registry.Apps[app]
	if _, ready := a.Digests[digest]; !ready {
		a.Pending[digest] = schemaName
	}
	e.c.registry.Apps[app] = a
	return nil
}

func (e *appEnv) Activate(_ context.Context, app, digest string) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	a := e.c.registry.Apps[app]
	if sc, ok := a.Pending[digest]; ok {
		a.Digests[digest] = sc
		delete(a.Pending, digest)
	}
	if _, ok := a.Digests[digest]; !ok {
		return fmt.Errorf("model set %s was never published", digest)
	}
	e.c.registry.Apps[app] = a
	return nil
}

func (e *appEnv) Retire(_ context.Context, app, digest string) error {
	e.c.mu.Lock()
	defer e.c.mu.Unlock()
	a := e.c.registry.Apps[app]
	delete(a.Digests, digest)
	delete(a.Pending, digest)
	e.c.registry.Apps[app] = a
	return e.c.registry.RemoveModels(app, digest)
}

// probeWindow is how long a compile probe waits for every Cube instance's
// sidecar to mirror a newly published model set.
const probeWindow = 2 * time.Minute

func (e *appEnv) ProbeCubes(ctx context.Context, app, digest string) ([]string, error) {
	deadline := time.Now().Add(probeWindow)
	var last error
	for {
		cubes, err := e.probe(ctx, app, digest)
		if err == nil {
			return cubes, nil
		}
		last = err
		if time.Now().After(deadline) || ctx.Err() != nil {
			return nil, last
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

func (e *appEnv) probe(ctx context.Context, app, digest string) ([]string, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, e.c.cfg.CubeURL+analytics.CubeAPIPath+analytics.CubeMetaPath, nil)
	req.Header.Set(artefacttrust.HeaderAuthorization, e.c.statusToken)
	req.Header.Set(analytics.HeaderApp, app)
	req.Header.Set(analytics.HeaderDigest, digest)
	res, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode != http.StatusOK {
		s := strings.TrimSpace(string(b))
		if len(s) > 1500 {
			s = s[len(s)-1500:]
		}
		return nil, fmt.Errorf("Cube could not load the models: HTTP %d: %s", res.StatusCode, s)
	}
	var meta struct {
		Cubes []struct {
			Name string `json:"name"`
		} `json:"cubes"`
	}
	if err := json.Unmarshal(b, &meta); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(meta.Cubes))
	for _, cb := range meta.Cubes {
		out = append(out, cb.Name)
	}
	return out, nil
}
