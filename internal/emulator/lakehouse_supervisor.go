package emulator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/catalog"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LakehouseSupervisor orchestrates all ADR-118 / ADR-119 platform services:
// versitygw (S3), dedicated Lakekeeper OpenFGA, Lakekeeper 0.15.1, OPA bridge,
// CNPG two-PG18 replication, Trino 484 (Java 25 + PKCS12 truststore + HTTP event listener),
// OLake 1.2.2 (Java 17 + PKCS12 truststore), and the Lease-locked §3 reconciler.
type LakehouseSupervisor struct {
	mu       sync.Mutex
	cfg      Config
	resolved ResolvedLakehousePaths
	pki      *LocalPKI
	trust    *JVMTruststore
	oidc     *OIDCServer
	oidcURL  string
	ctrlURL  string
	events   *EventLog
	k8s      client.Client
	instID   string
	stateDir string

	CNPG          *LakehouseCNPGManager
	OpenFGA       *OpenFGAEngine
	OPA           *LakehouseOPAEngine
	QueryEvents   *QueryEventStore
	Reconciler    *LakehouseReconciler

	// Dynamically bound endpoints
	S3URL          string
	OpenFGAURL     string
	OpenFGAGRPCURL string
	OpenFGAToken   string
	LakekeeperURL  string
	OPAURL         string
	TrinoURL       string

	// Credential files delivered to authorized workloads (mode 0600)
	ReconcilerCredFile string
	ExecutorCredFile   string
	Catalogs           []string

	// Internal secrets (never exported to sandbox EnvMap or logs)
	s3AccessKey        string
	s3SecretKey        string
	lkEncKey           string
	reconcilerSecret   string
	executorSecret     string
	opaSecret          string
	trinoCatalogSecret string
	olakeClientSecret  string
	projectID          string
	warehouseID        string
	olakeCredFile      string
	bucketName       string
	pubName          string
	slotName         string

	procs           map[string]*supervisedProc
	openfgaSrv      *http.Server
	opaSrv          *http.Server
	reconcileCancel context.CancelFunc
}

type supervisedProc struct {
	name string
	cmd  *exec.Cmd
	log  *bytes.Buffer
	mu   sync.Mutex
}

func (p *supervisedProc) stop() {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	pid := p.cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_, _ = p.cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-done
	}
}

func (p *supervisedProc) running() bool {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	if p.cmd.ProcessState != nil && p.cmd.ProcessState.Exited() {
		return false
	}
	return syscall.Kill(p.cmd.Process.Pid, 0) == nil
}

// NewLakehouseSupervisor constructs a supervisor after prerequisites pass.
func NewLakehouseSupervisor(
	ctx context.Context,
	cfg Config,
	resolved ResolvedLakehousePaths,
	pki *LocalPKI,
	oidc *OIDCServer,
	oidcURL, ctrlURL string,
	events *EventLog,
	k8s client.Client,
	instanceID, stateDir string,
) (*LakehouseSupervisor, error) {
	trust, err := BuildLakehouseJVMTruststore(ctx, resolved.Java25Home, filepath.Join(stateDir, "pki"), pki.CACertPath)
	if err != nil {
		return nil, err
	}

	retMin := cfg.Lakehouse.ResolutionWindowMinutes
	if retMin <= 0 {
		retMin = 1440
	}
	for _, d := range cfg.Lakehouse.Data {
		if d.ResolutionWindowMinutes > retMin {
			retMin = d.ResolutionWindowMinutes
		}
	}
	marginMin := cfg.Lakehouse.RetentionMarginMinutes
	if marginMin <= 0 {
		marginMin = 60
	}
	qStore, err := NewQueryEventStore(stateDir, time.Duration(retMin+marginMin)*time.Minute)
	if err != nil {
		return nil, err
	}

	cnpg, err := NewLakehouseCNPGManager(ctx, k8s, events, instanceID, cfg.Lakehouse.SourcePostgresURL, cfg.Lakehouse.AnalyticsPostgresURL)
	if err != nil {
		return nil, err
	}

	catalogs := append([]string(nil), cfg.Lakehouse.Catalogs...)
	if len(catalogs) == 0 {
		catalogs = []string{sanitizePGIdent(cfg.TenantID + "_" + cfg.AppID)}
	}
	primaryCat := catalogs[0]

	s := &LakehouseSupervisor{
		cfg:              cfg,
		resolved:         resolved,
		pki:              pki,
		trust:            trust,
		oidc:             oidc,
		oidcURL:          oidcURL,
		ctrlURL:          ctrlURL,
		events:           events,
		k8s:              k8s,
		instID:           instanceID,
		stateDir:         stateDir,
		CNPG:             cnpg,
		QueryEvents:      qStore,
		Catalogs:         catalogs,
		bucketName:       sanitizeS3Bucket(primaryCat + "-" + strings.ToLower(instanceID)),
		pubName:          sanitizePGIdent(primaryCat + "_olake_pub"),
		slotName:         sanitizePGIdent(primaryCat + "_olake_slot"),
		s3AccessKey:      "lk-" + randomHex(8),
		s3SecretKey:      randomHex(24),
		lkEncKey:           randomHex(16),
		reconcilerSecret:   randomHex(20),
		executorSecret:     randomHex(20),
		opaSecret:          randomHex(20),
		trinoCatalogSecret: randomHex(20),
		olakeClientSecret:  randomHex(20),
		procs:              map[string]*supervisedProc{},
	}

	if err := s.writeCredentialFiles(); err != nil {
		_ = cnpg.Teardown(ctx)
		return nil, err
	}
	return s, nil
}

// SetupWithManager registers the CNPG Publication/Subscription controllers.
func (s *LakehouseSupervisor) SetupWithManager(mgr ctrl.Manager) error {
	return s.CNPG.SetupWithManager(mgr)
}

// SetControlURL updates the emulator control URL after the HTTP control server binds `:0`.
func (s *LakehouseSupervisor) SetControlURL(ctrlURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctrlURL = ctrlURL
}

// Start brings up versitygw, dedicated Lakekeeper OpenFGA, Lakekeeper, OPA,
// runs the §3 reconciler, and starts Trino 484 + OLake 1.2.2 in dependency order.
func (s *LakehouseSupervisor) Start(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.startVersityGWLocked(ctx); err != nil {
		return err
	}
	if err := s.startOpenFGALocked(); err != nil {
		return err
	}
	if err := s.startLakekeeperLocked(ctx); err != nil {
		return err
	}

	s.Reconciler = NewLakehouseReconciler(LakehouseReconcilerConfig{
		K8s:                         s.k8s,
		Namespace:                   s.cfg.PlatformNamespace,
		Events:                      s.events,
		HolderID:                    "kakt-emu-" + s.instID,
		LeaseTTL:                    time.Duration(maxInt(s.cfg.Lakehouse.ReconcileLeaseTTLSeconds, 30)) * time.Second,
		LakekeeperURL:               s.LakekeeperURL,
		OIDCServer:                  s.oidc,
		CNPG:                        s.CNPG,
		S3Endpoint:                  s.S3URL,
		S3Region:                    "us-east-1",
		S3AccessKey:                 s.s3AccessKey,
		S3SecretKey:                 s.s3SecretKey,
		Bucket:                      s.bucketName,
		CatalogName:                 s.Catalogs[0],
		PubName:                     s.pubName,
		SlotName:                    s.slotName,
		SoftDeleteExpirationSeconds: catalog.DefaultSoftDeleteExpirationSeconds,
		Principals: catalog.Principals{
			Reconciler:  "oidc~reconciler",
			Executor:    "oidc~executor",
			OLake:       "oidc~olake",
			Maintenance: "oidc~maintenance",
		},
		Domains: s.cfg.Lakehouse.Data,
	})
	recRes, err := s.Reconciler.Reconcile(ctx, "kakt-emu-init-"+s.instID)
	if err != nil {
		return err
	}
	s.projectID = recRes.ProjectID
	s.warehouseID = recRes.WarehouseID
	if err := s.grantEngineServiceAccountsLocked(ctx, recRes.ProjectID, recRes.WarehouseID); err != nil {
		return err
	}

	if err := s.startOPALocked(ctx); err != nil {
		return err
	}
	if err := s.startTrinoLocked(ctx); err != nil {
		return err
	}
	if err := s.startOLakeLocked(ctx); err != nil {
		return err
	}
	s.startReconcileLoopLocked(ctx)
	return nil
}

func (s *LakehouseSupervisor) startReconcileLoopLocked(parentCtx context.Context) {
	if s.reconcileCancel != nil {
		s.reconcileCancel()
	}
	loopCtx, cancel := context.WithCancel(parentCtx)
	s.reconcileCancel = cancel
	intervalSecs := s.cfg.Lakehouse.ReconcileIntervalSeconds
	if intervalSecs <= 0 {
		intervalSecs = 10
	}
	go func() {
		t := time.NewTicker(time.Duration(intervalSecs) * time.Second)
		defer t.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-t.C:
				_, _ = s.Reconciler.Reconcile(loopCtx, "kakt-emu-interval-"+s.instID)
			}
		}
	}()
}

// RestartTrino re-runs §3 reconciliation (for declaration changes per ADR-118 §2)
// and restarts only Trino (preserving versitygw, Lakekeeper, and query-events.jsonl).
func (s *LakehouseSupervisor) RestartTrino(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Reconciler != nil {
		if _, err := s.Reconciler.Reconcile(ctx, "kakt-emu-decl-"+s.instID); err != nil {
			return err
		}
	}
	if p, ok := s.procs["trino"]; ok {
		p.stop()
		delete(s.procs, "trino")
	}
	return s.startTrinoLocked(ctx)
}

// Stop terminates all supervised child processes in reverse dependency order and cleans CNPG DBs.
func (s *LakehouseSupervisor) Stop(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.reconcileCancel != nil {
		s.reconcileCancel()
		s.reconcileCancel = nil
	}
	for _, name := range []string{"olake", "trino", "lakekeeper", "versitygw"} {
		if p, ok := s.procs[name]; ok {
			p.stop()
			delete(s.procs, name)
		}
	}
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if s.opaSrv != nil {
		_ = s.opaSrv.Shutdown(sctx)
	}
	if s.openfgaSrv != nil {
		_ = s.openfgaSrv.Shutdown(sctx)
	}
	if s.OpenFGA != nil {
		s.OpenFGA.CloseGRPC()
		s.OpenFGA.Close()
	}
	if s.CNPG != nil {
		return s.CNPG.Teardown(ctx)
	}
	return nil
}

// Reset cleans lakehouse state (OLake, Trino, Lakekeeper DB/OpenFGA, versitygw data/sidecar,
// CNPG DBs, and query-events.jsonl) and brings the lakehouse cleanly back online.
func (s *LakehouseSupervisor) Reset(ctx context.Context) error {
	s.mu.Lock()
	if s.reconcileCancel != nil {
		s.reconcileCancel()
		s.reconcileCancel = nil
	}
	for _, name := range []string{"olake", "trino", "lakekeeper"} {
		if p, ok := s.procs[name]; ok {
			p.stop()
			delete(s.procs, name)
		}
	}
	if s.QueryEvents != nil {
		_ = s.QueryEvents.Reset()
	}
	if p, ok := s.procs["versitygw"]; ok {
		p.stop()
		delete(s.procs, "versitygw")
	}
	// Shut down HTTP/gRPC listeners and Postgres OpenFGA datastore before dropping DBs.
	sctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if s.opaSrv != nil {
		_ = s.opaSrv.Shutdown(sctx)
		s.opaSrv = nil
	}
	if s.openfgaSrv != nil {
		_ = s.openfgaSrv.Shutdown(sctx)
		s.openfgaSrv = nil
	}
	if s.OpenFGA != nil {
		s.OpenFGA.CloseGRPC()
		s.OpenFGA.Close()
		s.OpenFGA = nil
	}
	_ = os.RemoveAll(filepath.Join(s.stateDir, "lakehouse", "versitygw"))
	_ = os.RemoveAll(filepath.Join(s.stateDir, "lakehouse", "trino-data"))
	_ = os.RemoveAll(filepath.Join(s.stateDir, "lakehouse", "olake", "state"))
	if s.CNPG != nil {
		if err := s.CNPG.Reset(ctx); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.projectID = ""
	s.warehouseID = ""
	s.mu.Unlock()
	return s.Start(ctx)
}

func (s *LakehouseSupervisor) startVersityGWLocked(ctx context.Context) error {
	port, err := FindAvailablePort(0, nil, nil)
	if err != nil {
		return err
	}
	vgwRoot := filepath.Join(s.stateDir, "lakehouse", "versitygw")
	dataDir := filepath.Join(vgwRoot, "data")
	sidecarDir := filepath.Join(vgwRoot, "sidecar")
	bucketDir := filepath.Join(dataDir, s.bucketName)
	for _, d := range []string{bucketDir, sidecarDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	addr := fmt.Sprintf("127.0.0.1:%d", port)
	s.S3URL = "https://" + addr
	proc, err := s.spawnLocked("versitygw", s.resolved.VersityGWBin, []string{
		"--port", addr,
		"--cert", s.pki.ServerCertPath,
		"--key", s.pki.ServerKeyPath,
		"posix",
		"--sidecar", sidecarDir,
		"--object-lock-mode", "flock",
		dataDir,
	}, map[string]string{
		"ROOT_ACCESS_KEY_ID":     s.s3AccessKey,
		"ROOT_SECRET_ACCESS_KEY": s.s3SecretKey,
	})
	if err != nil {
		return err
	}
	s.procs["versitygw"] = proc
	return waitHTTPSReady(ctx, s.S3URL, s.pki.CACertPEM, 15*time.Second, proc)
}

func (s *LakehouseSupervisor) startOpenFGALocked() error {
	if s.openfgaSrv != nil {
		return nil
	}
	fga, err := NewPostgresOpenFGAEngine(s.CNPG.LakekeeperOpenFGADBURL(), "", s.events)
	if err != nil {
		return err
	}
	urlStr, srv, err := startHTTP(fga.Handler())
	if err != nil {
		fga.Close()
		return err
	}
	grpcURL, gErr := fga.StartGRPC()
	if gErr != nil {
		_ = srv.Close()
		fga.Close()
		return gErr
	}
	s.OpenFGA = fga
	s.OpenFGAURL = urlStr
	s.OpenFGAGRPCURL = grpcURL
	s.OpenFGAToken = fga.Token()
	s.openfgaSrv = srv
	return nil
}

func (s *LakehouseSupervisor) startLakekeeperLocked(ctx context.Context) error {
	port, err := FindAvailablePort(0, nil, nil)
	if err != nil {
		return err
	}
	s.LakekeeperURL = fmt.Sprintf("http://127.0.0.1:%d", port)

	// Point Lakekeeper at its isolated OpenFGA gRPC endpoint with API key auth;
	// omit authorization_model_version so `lakekeeper migrate` creates the model cleanly.
	lkEnv := map[string]string{
		"LAKEKEEPER__LISTEN_PORT":           strconv.Itoa(port),
		"LAKEKEEPER__BASE_URI":              s.LakekeeperURL,
		"LAKEKEEPER__PG_DATABASE_URL_READ":  s.CNPG.LakekeeperDBURL(),
		"LAKEKEEPER__PG_DATABASE_URL_WRITE": s.CNPG.LakekeeperDBURL(),
		"LAKEKEEPER__PG_ENCRYPTION_KEY":     s.lkEncKey,
		"LAKEKEEPER__OPENID_PROVIDER_URI":   s.oidcURL,
		"LAKEKEEPER__OPENID_AUDIENCE":       "kakt-gateway,kakt-app,local-app,local-bff,lakehouse-reconciler,opa-bridge,trino-catalog,olake",
		"LAKEKEEPER__AUTHZ_BACKEND":         "openfga",
		"LAKEKEEPER__OPENFGA__ENDPOINT":     s.OpenFGAGRPCURL,
		"LAKEKEEPER__OPENFGA__API_KEY":      s.OpenFGAToken,
		"SSL_CERT_FILE":                     s.pki.CABundlePath,
	}

	// Run Lakekeeper migrations before starting server.
	migCmd := exec.CommandContext(ctx, s.resolved.LakekeeperBin, "migrate")
	migCmd.Env = mergeEnv(lkEnv)
	if out, mErr := migCmd.CombinedOutput(); mErr != nil {
		return fmt.Errorf("lakekeeper migrate failed (%w): %s", mErr, RedactSecrets(string(out), s.s3SecretKey, s.lkEncKey, s.OpenFGAToken))
	}

	proc, err := s.spawnLocked("lakekeeper", s.resolved.LakekeeperBin, []string{"serve"}, lkEnv)
	if err != nil {
		return err
	}
	s.procs["lakekeeper"] = proc
	return waitHTTPReady(ctx, s.LakekeeperURL+"/health", 25*time.Second, proc)
}

func (s *LakehouseSupervisor) startOPALocked(ctx context.Context) error {
	catMap := map[string]string{}
	for _, c := range s.Catalogs {
		if s.projectID != "" {
			catMap[c] = s.projectID + "/" + c
		} else {
			catMap[c] = c
		}
	}
	opaEng, err := NewLakehouseOPAEngine(ctx, LakehouseOPAConfig{
		LakekeeperURL:      s.LakekeeperURL,
		OIDCTokenEndpoint:  s.oidcURL + "/oauth/v2/token",
		ClientID:           "opa-bridge",
		ClientSecret:       s.opaSecret,
		CatalogToWarehouse: catMap,
		AdminUsers:         []string{"maintenance"},
		MaintenanceUsers:   []string{"maintenance"},
		ExecutorUsers:      []string{"executor"},
		ReconcilerUsers:    []string{"reconciler"},
		OLakeUsers:         []string{"olake"},
		Events:             s.events,
	})
	if err != nil {
		return err
	}
	urlStr, srv, err := startHTTP(opaEng.Handler())
	if err != nil {
		return err
	}
	s.OPA = opaEng
	s.OPAURL = urlStr
	s.opaSrv = srv
	return nil
}

func (s *LakehouseSupervisor) grantEngineServiceAccountsLocked(ctx context.Context, projID, whID string) error {
	if s.oidc == nil || s.LakekeeperURL == "" || whID == "" {
		return nil
	}
	token, err := s.oidc.MintToken(TokenRequest{
		Subject: "lakekeeper-admin",
		Azp:     "lakehouse-reconciler",
		Roles:   []string{"admin", "lakekeeper"},
	})
	if err != nil {
		return err
	}
	postAssign := func(path string, writes []map[string]any) error {
		b, _ := json.Marshal(map[string]any{"writes": writes})
		req, rErr := http.NewRequestWithContext(ctx, http.MethodPost, s.LakekeeperURL+path, strings.NewReader(string(b)))
		if rErr != nil {
			return rErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			return dErr
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 400 {
			raw, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("POST %s -> HTTP %d: %s", path, resp.StatusCode, string(raw))
		}
		return nil
	}

	if err := postAssign("/management/v1/permissions/server/assignments", []map[string]any{
		{"user": "oidc~sa:opa-bridge", "type": "operator"},
	}); err != nil {
		return err
	}
	if err := postAssign("/management/v1/permissions/warehouse/"+whID+"/assignments", []map[string]any{
		{"user": "oidc~sa:opa-bridge", "type": "describe"},
		{"user": "oidc~sa:trino-catalog", "type": "create"},
		{"user": "oidc~sa:trino-catalog", "type": "modify"},
		{"user": "oidc~sa:trino-catalog", "type": "select"},
		{"user": "oidc~sa:trino-catalog", "type": "describe"},
	}); err != nil {
		return err
	}
	if projID != "" {
		_ = postAssign("/management/v1/permissions/project/"+projID+"/assignments", []map[string]any{
			{"user": "oidc~sa:opa-bridge", "type": "security_admin"},
		})
	}
	// Resolve _raw namespace UUID to grant OLake service-account identity access.
	nsReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.LakekeeperURL+"/catalog/v1/"+whID+"/namespaces?returnUuids=true", nil)
	nsReq.Header.Set("Authorization", "Bearer "+token)
	if nsResp, nsErr := http.DefaultClient.Do(nsReq); nsErr == nil {
		var nsOut struct {
			Namespaces     [][]string `json:"namespaces"`
			NamespaceUUIDs []string   `json:"namespace-uuids"`
		}
		_ = json.NewDecoder(nsResp.Body).Decode(&nsOut)
		_ = nsResp.Body.Close()
		for i, parts := range nsOut.Namespaces {
			if len(parts) == 1 && parts[0] == "_raw" && i < len(nsOut.NamespaceUUIDs) && nsOut.NamespaceUUIDs[i] != "" {
				_ = postAssign("/management/v1/permissions/namespace/"+nsOut.NamespaceUUIDs[i]+"/assignments", []map[string]any{
					{"user": "oidc~sa:olake", "type": "create"},
					{"user": "oidc~sa:olake", "type": "modify"},
					{"user": "oidc~sa:olake", "type": "select"},
					{"user": "oidc~sa:olake", "type": "describe"},
				})
			}
		}
	}
	return nil
}

func (s *LakehouseSupervisor) startTrinoLocked(ctx context.Context) error {
	port, err := FindAvailablePort(0, nil, nil)
	if err != nil {
		return err
	}
	etcDir := filepath.Join(s.stateDir, "lakehouse", "trino-etc")
	dataDir := filepath.Join(s.stateDir, "lakehouse", "trino-data")
	catDir := filepath.Join(etcDir, "catalog")
	pluginsDir := filepath.Join(s.stateDir, "lakehouse", "trino-plugins")
	for _, d := range []string{etcDir, dataDir, catDir, pluginsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := s.linkTrinoPlugins(pluginsDir); err != nil {
		return err
	}

	heapMB := s.cfg.Lakehouse.TrinoMemoryHeapMB
	if heapMB <= 0 {
		heapMB = 512
	}
	if err := s.renderTrinoConfigs(etcDir, dataDir, pluginsDir, catDir, port, heapMB); err != nil {
		return err
	}

	s.TrinoURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	launcher := filepath.Join(s.resolved.TrinoHome, "bin", "launcher")
	trinoEnv := map[string]string{
		"JAVA_HOME": s.resolved.Java25Home,
		"PATH":      filepath.Join(s.resolved.Java25Home, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	proc, err := s.spawnLocked("trino", launcher, []string{
		"run",
		"--etc-dir=" + etcDir,
		"--data-dir=" + dataDir,
		"--node-config=" + filepath.Join(etcDir, "node.properties"),
		"--jvm-config=" + filepath.Join(etcDir, "jvm.config"),
		"--config=" + filepath.Join(etcDir, "config.properties"),
	}, trinoEnv)
	if err != nil {
		return err
	}
	s.procs["trino"] = proc
	return waitTrinoReady(ctx, s.TrinoURL+"/v1/info", 180*time.Second, proc)
}

func (s *LakehouseSupervisor) startOLakeLocked(ctx context.Context) error {
	// ADR-118 §5 startup invariant: OLake refuses to start if §3 has not created
	// its publication and logical replication slot.
	if err := s.CNPG.VerifyOLakeSlotAndPublication(ctx, s.pubName, s.slotName); err != nil {
		return err
	}
	olakeDir := filepath.Join(s.stateDir, "lakehouse", "olake")
	stateSubDir := filepath.Join(olakeDir, "state")
	if err := os.MkdirAll(stateSubDir, 0o755); err != nil {
		return err
	}
	if err := s.renderOLakeConfigs(olakeDir, stateSubDir); err != nil {
		return err
	}
	olakeBin := s.resolved.OLakeBin
	heapMB := s.cfg.Lakehouse.OLakeMemoryHeapMB
	if heapMB <= 0 {
		heapMB = 256
	}
	olakeEnv := map[string]string{
		"JAVA_HOME": s.resolved.Java17Home,
		"PATH":      filepath.Join(s.resolved.Java17Home, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
		"JAVA_TOOL_OPTIONS": fmt.Sprintf(
			"-Xmx%dm -Djavax.net.ssl.trustStore=%s -Djavax.net.ssl.trustStorePassword=%s -Djavax.net.ssl.trustStoreType=PKCS12",
			heapMB, s.trust.Path, s.trust.Password,
		),
	}
	// Run OLake discover first when tables/streams exist; supervise sync if streams configured.
	args := []string{
		"check",
		"--config", filepath.Join(olakeDir, "source.json"),
		"--destination", filepath.Join(olakeDir, "destination.json"),
	}
	if _, err := os.Stat(filepath.Join(olakeDir, "streams.json")); err == nil {
		args = []string{
			"sync",
			"--config", filepath.Join(olakeDir, "source.json"),
			"--destination", filepath.Join(olakeDir, "destination.json"),
			"--catalog", filepath.Join(olakeDir, "streams.json"),
			"--state", filepath.Join(stateSubDir, "state.json"),
		}
	}
	proc, err := s.spawnLocked("olake", olakeBin, args, olakeEnv)
	if err != nil {
		return err
	}
	s.procs["olake"] = proc
	return nil
}

func (s *LakehouseSupervisor) linkTrinoPlugins(pluginsDir string) error {
	srcRoot := filepath.Join(s.resolved.TrinoHome, "plugin")
	for _, name := range []string{
		"iceberg",
		"opa",
		"http-event-listener",
		"resource-group-managers",
		"session-property-managers",
		"memory",
		"jmx",
	} {
		src := filepath.Join(srcRoot, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		dst := filepath.Join(pluginsDir, name)
		_ = os.Remove(dst)
		if err := os.Symlink(src, dst); err != nil {
			return fmt.Errorf("symlinking trino plugin %s: %w", name, err)
		}
	}
	return nil
}

func (s *LakehouseSupervisor) renderTrinoConfigs(etcDir, dataDir, pluginsDir, catDir string, port, heapMB int) error {
	if err := os.WriteFile(filepath.Join(etcDir, "node.properties"), []byte(fmt.Sprintf(
		"node.environment=kakt_emu\nnode.id=%s\nnode.data-dir=%s\nnode.internal-address=127.0.0.1\n", s.instID, dataDir,
	)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(etcDir, "jvm.config"), []byte(fmt.Sprintf(
		"-server\n-Xmx%dm\n-XX:+ExitOnOutOfMemoryError\n-Djavax.net.ssl.trustStore=%s\n-Djavax.net.ssl.trustStorePassword=%s\n-Djavax.net.ssl.trustStoreType=PKCS12\n-Djdk.attach.allowAttachSelf=true\n",
		heapMB, s.trust.Path, s.trust.Password,
	)), 0o600); err != nil {
		return err
	}

	opaCfgPath := filepath.Join(etcDir, "opa-access-control.properties")
	rgCfgPath := filepath.Join(etcDir, "resource-groups.properties")
	rgJSONPath := filepath.Join(etcDir, "resource-groups.json")
	evtCfgPath := filepath.Join(etcDir, "http-event-listener.properties")
	userMapPath := filepath.Join(etcDir, "user-mapping.json")

	if err := os.WriteFile(opaCfgPath, []byte(fmt.Sprintf(
		"access-control.name=opa\nopa.policy.uri=%s/v1/data/trino/allow\nopa.policy.batched-uri=%s/v1/data/trino/batch\nopa.log-requests=true\n",
		s.OPAURL, s.OPAURL,
	)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(evtCfgPath, []byte(fmt.Sprintf(
		"event-listener.name=http\nhttp-event-listener.connect-ingest-uri=%s/__emu/lakehouse/query-events\nhttp-event-listener.log-created=true\nhttp-event-listener.log-completed=true\n",
		strings.TrimRight(s.ctrlURL, "/"),
	)), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(rgCfgPath, []byte(fmt.Sprintf(
		"resource-groups.configuration-manager=file\nresource-groups.config-file=%s\n",
		rgJSONPath,
	)), 0o644); err != nil {
		return err
	}
	rgSpec := map[string]any{
		"rootGroups": []map[string]any{{
			"name":                  "global",
			"softMemoryLimit":       "80%",
			"hardConcurrencyLimit":  16,
			"maxQueued":             64,
			"schedulingPolicy":      "weighted",
			"subGroups": []map[string]any{
				{"name": "maintenance", "softMemoryLimit": "40%", "hardConcurrencyLimit": 4, "maxQueued": 16},
				{"name": "app_executor", "softMemoryLimit": "60%", "hardConcurrencyLimit": 6, "maxQueued": 32},
				{"name": "app_interactive", "softMemoryLimit": "50%", "hardConcurrencyLimit": 8, "maxQueued": 32},
			},
		}},
		"selectors": []map[string]any{
			{"user": "maintenance", "group": "global.maintenance"},
			{"user": "executor", "group": "global.app_executor"},
			{"user": ".*", "group": "global.app_interactive"},
		},
	}
	rgBytes, _ := json.MarshalIndent(rgSpec, "", "  ")
	if err := os.WriteFile(rgJSONPath, rgBytes, 0o644); err != nil {
		return err
	}

	userMapSpec := map[string]any{
		"rules": []map[string]any{
			{"user": "^oidc~.*$", "allow": true},
			{"user": "^(reconciler|executor|olake|maintenance)$", "allow": true},
		},
	}
	umBytes, _ := json.MarshalIndent(userMapSpec, "", "  ")
	if err := os.WriteFile(userMapPath, umBytes, 0o644); err != nil {
		return err
	}

	configProps := fmt.Sprintf(
		"coordinator=true\nnode-scheduler.include-coordinator=true\nplugin.dir=%s\nhttp-server.http.port=%d\ndiscovery.uri=http://127.0.0.1:%d\naccess-control.config-files=%s\nevent-listener.config-files=%s\nhttp-server.authentication.allow-insecure-over-http=true\n",
		pluginsDir, port, port, opaCfgPath, evtCfgPath,
	)
	if err := os.WriteFile(filepath.Join(etcDir, "config.properties"), []byte(configProps), 0o644); err != nil {
		return err
	}

	for _, cat := range s.Catalogs {
		whRef := cat
		if s.projectID != "" {
			whRef = s.projectID + "/" + cat
		}
		catProps := fmt.Sprintf(
			"connector.name=iceberg\n"+
				"iceberg.catalog.type=rest\n"+
				"iceberg.rest-catalog.uri=%s/catalog\n"+
				"iceberg.rest-catalog.warehouse=%s\n"+
				"iceberg.rest-catalog.security=OAUTH2\n"+
				"iceberg.rest-catalog.oauth2.server-uri=%s/oauth/v2/token\n"+
				"iceberg.rest-catalog.oauth2.credential=trino-catalog:%s\n"+
				"iceberg.rest-catalog.oauth2.scope=lakekeeper\n"+
				"iceberg.rest-catalog.view-endpoints-enabled=true\n"+
				"iceberg.add-files-procedure.enabled=false\n"+
				"iceberg.register-table-procedure.enabled=false\n"+
				"fs.native-s3.enabled=true\n"+
				"s3.endpoint=%s\n"+
				"s3.path-style-access=true\n"+
				"s3.region=us-east-1\n"+
				"s3.aws-access-key=%s\n"+
				"s3.aws-secret-key=%s\n",
			s.LakekeeperURL, whRef, strings.TrimRight(s.oidcURL, "/"), s.trinoCatalogSecret, s.S3URL, s.s3AccessKey, s.s3SecretKey,
		)
		if err := os.WriteFile(filepath.Join(catDir, cat+".properties"), []byte(catProps), 0o600); err != nil {
			return err
		}
	}
	return nil
}

func (s *LakehouseSupervisor) renderOLakeConfigs(olakeDir, _ string) error {
	pgCfg, err := pgconn.ParseConfig(s.CNPG.AnalyticsDBURL())
	if err != nil {
		return fmt.Errorf("parsing analytics DB URL for OLake source.json: %w", err)
	}
	srcCfg := map[string]any{
		"host":     pgCfg.Host,
		"port":     pgCfg.Port,
		"database": pgCfg.Database,
		"username": pgCfg.User,
		"password": pgCfg.Password,
		"ssl":      map[string]any{"mode": "disable"},
		"update_method": map[string]any{
			"replication_slot":  s.slotName,
			"publication":       s.pubName,
			"initial_wait_time": 1,
		},
	}
	whRef := s.Catalogs[0]
	if s.projectID != "" {
		whRef = s.projectID + "/" + s.Catalogs[0]
	}
	dstCfg := map[string]any{
		"type": "ICEBERG",
		"writer": map[string]any{
			"catalog_type":     "rest",
			"catalog_name":     s.Catalogs[0],
			"rest_catalog_url": s.LakekeeperURL + "/catalog",
			"iceberg_db":       "_raw",
			"iceberg_s3_path":  whRef,
			"rest_auth_type":   "oauth2",
			"oauth2_uri":       strings.TrimRight(s.oidcURL, "/") + "/oauth/v2/token",
			"credential":       "olake:" + s.olakeClientSecret,
			"scope":            "lakekeeper",
			"s3_endpoint":      s.S3URL,
			"s3_use_ssl":       true,
			"s3_path_style":    true,
			"aws_region":       "us-east-1",
			"aws_access_key":   s.s3AccessKey,
			"aws_secret_key":   s.s3SecretKey,
			"sink_jar_path":    s.resolved.OLakeWriterJar,
		},
	}
	bSrc, _ := json.MarshalIndent(srcCfg, "", "  ")
	bDst, _ := json.MarshalIndent(dstCfg, "", "  ")
	if err := os.WriteFile(filepath.Join(olakeDir, "source.json"), bSrc, 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(olakeDir, "destination.json"), bDst, 0o600)
}

func (s *LakehouseSupervisor) writeCredentialFiles() error {
	credDir := filepath.Join(s.stateDir, "lakehouse", "creds")
	if err := os.MkdirAll(credDir, 0o700); err != nil {
		return err
	}
	s.ReconcilerCredFile = filepath.Join(credDir, "reconciler.json")
	s.ExecutorCredFile = filepath.Join(credDir, "executor.json")
	s.olakeCredFile = filepath.Join(credDir, "olake.json")

	writeCred := func(path string, obj map[string]any) error {
		b, _ := json.MarshalIndent(obj, "", "  ")
		return os.WriteFile(path, b, 0o600)
	}
	if err := writeCred(s.ReconcilerCredFile, map[string]any{
		"principal":     "reconciler",
		"clientId":      "reconciler",
		"clientSecret":  s.reconcilerSecret,
		"tokenEndpoint": s.oidcURL + "/oauth/v2/token",
		"catalogs":      s.Catalogs,
	}); err != nil {
		return err
	}
	if err := writeCred(s.ExecutorCredFile, map[string]any{
		"principal":     "executor",
		"clientId":      "executor",
		"clientSecret":  s.executorSecret,
		"tokenEndpoint": s.oidcURL + "/oauth/v2/token",
		"catalogs":      s.Catalogs,
	}); err != nil {
		return err
	}
	return writeCred(s.olakeCredFile, map[string]any{
		"principal":     "olake",
		"publication":   s.pubName,
		"slot":          s.slotName,
	})
}

func (s *LakehouseSupervisor) spawnLocked(name, bin string, args []string, extraEnv map[string]string) (*supervisedProc, error) {
	cmd := exec.Command(bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = mergeEnv(extraEnv)
	buf := &bytes.Buffer{}
	cmd.Stdout = buf
	cmd.Stderr = buf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s (%s): %w", name, bin, err)
	}
	p := &supervisedProc{name: name, cmd: cmd, log: buf}
	go func() {
		_ = cmd.Wait()
	}()
	return p, nil
}

// Status returns a redacted operational status snapshot for GET /__emu/lakehouse/status.
func (s *LakehouseSupervisor) Status() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	procs := map[string]any{}
	for name, p := range s.procs {
		pid := 0
		if p.cmd != nil && p.cmd.Process != nil {
			pid = p.cmd.Process.Pid
		}
		procs[name] = map[string]any{"pid": pid, "running": p.running()}
	}
	var lastRec *LakehouseReconcileResult
	if s.Reconciler != nil {
		lastRec = s.Reconciler.LastResult()
	}
	return map[string]any{
		"catalogs":      s.Catalogs,
		"trinoUrl":      s.TrinoURL,
		"lakekeeperUrl": s.LakekeeperURL,
		"opaUrl":        s.OPAURL,
		"openfgaUrl":    s.OpenFGAURL,
		"versitygwUrl":  s.S3URL,
		"processes":     procs,
		"lastReconcile": lastRec,
	}
}

func waitTrinoReady(ctx context.Context, infoURL string, timeout time.Duration, proc *supervisedProc) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 5 * time.Second}
	stmtURL := strings.TrimSuffix(infoURL, "/v1/info") + "/v1/statement"
	for time.Now().Before(deadline) {
		if !proc.running() {
			return fmt.Errorf("trino exited before becoming ready:\n%s", strings.TrimSpace(proc.log.String()))
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, infoURL, nil)
		if resp, err := client.Do(req); err == nil {
			info := struct {
				Starting bool `json:"starting"`
			}{Starting: true}
			decErr := json.NewDecoder(resp.Body).Decode(&info)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil && !info.Starting {
				sreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, stmtURL, strings.NewReader("SELECT 1"))
				sreq.Header.Set("X-Trino-User", "executor")
				if sresp, serr := client.Do(sreq); serr == nil {
					var sOut struct {
						NextURI string `json:"nextUri"`
						Error   *struct {
							ErrorName string `json:"errorName"`
						} `json:"error"`
					}
					sDecErr := json.NewDecoder(sresp.Body).Decode(&sOut)
					_ = sresp.Body.Close()
					if sresp.StatusCode == http.StatusOK && sDecErr == nil && sOut.Error == nil {
						nextURL := sOut.NextURI
						for nextURL != "" {
							nReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
							nResp, nErr := client.Do(nReq)
							if nErr != nil {
								sOut.Error = &struct {
									ErrorName string `json:"errorName"`
								}{ErrorName: nErr.Error()}
								break
							}
							sOut.NextURI = ""
							nDecErr := json.NewDecoder(nResp.Body).Decode(&sOut)
							_ = nResp.Body.Close()
							if nResp.StatusCode != http.StatusOK || nDecErr != nil || sOut.Error != nil {
								if sOut.Error == nil {
									sOut.Error = &struct {
										ErrorName string `json:"errorName"`
									}{ErrorName: fmt.Sprintf("status=%d", nResp.StatusCode)}
								}
								break
							}
							nextURL = sOut.NextURI
						}
						if sOut.Error == nil {
							return nil
						}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for trino at %s:\n%s", infoURL, strings.TrimSpace(proc.log.String()))
}

func waitHTTPReady(ctx context.Context, targetURL string, timeout time.Duration, proc *supervisedProc) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		if !proc.running() {
			return fmt.Errorf("%s exited before becoming ready:\n%s", proc.name, strings.TrimSpace(proc.log.String()))
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode < 500 {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for %s at %s", proc.name, targetURL)
}

func waitHTTPSReady(ctx context.Context, targetURL string, caPEM []byte, timeout time.Duration, proc *supervisedProc) error {
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !proc.running() {
			return fmt.Errorf("%s exited before becoming ready:\n%s", proc.name, strings.TrimSpace(proc.log.String()))
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if resp, err := client.Do(req); err == nil {
			_ = resp.Body.Close()
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for %s TLS listener at %s", proc.name, targetURL)
}

func mergeEnv(extra map[string]string) []string {
	env := os.Environ()
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func sanitizeS3Bucket(s string) string {
	s = strings.ToLower(strings.ReplaceAll(s, "_", "-"))
	s = strings.Trim(s, "-")
	if len(s) < 3 {
		s = "lh-" + s
	}
	if len(s) > 63 {
		s = s[:63]
	}
	return s
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
