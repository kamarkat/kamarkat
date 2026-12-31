package emulator

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/ulikunitz/xz"
)

const pinnedPostgresVersion = "18.7.0"

// PostgresArtifact describes the pinned native PostgreSQL binary bundle for the
// current host OS/architecture (zero Docker).
type PostgresArtifact struct {
	Version   string `json:"version"`
	AssetName string `json:"assetName"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
}

// PostgresSupervisor manages either an external consumer-provided Postgres endpoint
// (validated hard on startup) or an emulator-supervised native PostgreSQL process
// with one isolated database and role per declared databases[] key (ADR-120 §6).
type PostgresSupervisor struct {
	URL          string
	AdminURL     string // superuser; capabilities.analytics provisions its own database with it
	DatabaseURLs map[string]string
	DatabaseKeys []string
	TenantID     string
	AppID        string
	Managed      bool
	DataDir      string
	Port         int
	pgRoot     string
	listenHost string
	k3sBounded bool
	mu         sync.Mutex
	cmd          *exec.Cmd
	pgid         int
	logs         *bytes.Buffer
	credential   *syscall.Credential
}

// PinnedPostgresArtifact returns the Maven Central embedded-postgres binary bundle
// and SHA-256 pin matching goos/goarch.
func PinnedPostgresArtifact(goos, goarch string) (PostgresArtifact, error) {
	var platform string
	switch goos + "/" + goarch {
	case "darwin/arm64":
		platform = "darwin-arm64v8"
	case "darwin/amd64":
		platform = "darwin-amd64"
	case "linux/arm64":
		platform = "linux-arm64v8"
	case "linux/amd64":
		platform = "linux-amd64"
	default:
		return PostgresArtifact{}, fmt.Errorf("unsupported host platform %s/%s for supervised postgres", goos, goarch)
	}
	pins := map[string]string{
		"darwin-arm64v8": "42b3812af4fd991ba3b06378590069b082a5912c77ee35b54b25800fcfc52af1",
		"darwin-amd64":   "b30057b89dcf6d9c45b22d1f9acddd1a0c8999193d00e7fad8058b6863c6620b",
		"linux-arm64v8":  "762b7e43792918748e1e19c027f3ea2b294e8574c58a110faeef0e239affac0f",
		"linux-amd64":    "10a1954a80519c634b59a9c452c3a4c5ea24c409fa0a65ba28b76f36157edecc",
	}
	asset := fmt.Sprintf("embedded-postgres-binaries-%s-%s.jar", platform, pinnedPostgresVersion)
	return PostgresArtifact{
		Version:   pinnedPostgresVersion,
		AssetName: asset,
		URL:       fmt.Sprintf("https://repo1.maven.org/maven2/io/zonky/test/postgres/embedded-postgres-binaries-%s/%s/%s", platform, pinnedPostgresVersion, asset),
		SHA256:    pins[platform],
	}, nil
}

// PostgresCacheDir returns the shared download/unpacked binary cache outside instance stateDir.
func PostgresCacheDir(cfg Config) (string, error) {
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_POSTGRES_CACHE")); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(cfg.Lakehouse.OfflineCacheDir); p != "" {
		return filepath.Join(filepath.Dir(p), "postgres"), nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "postgres"), nil
}

// FetchPostgresArtifacts downloads (cache-first), SHA-256 verifies, and unpacks
// the pinned native PostgreSQL binaries for the current host.
func FetchPostgresArtifacts(ctx context.Context, cfg Config) (string, error) {
	art, err := PinnedPostgresArtifact(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	cacheDir, err := PostgresCacheDir(cfg)
	if err != nil {
		return "", err
	}
	archivesDir := filepath.Join(cacheDir, "archives")
	unpackedDir := filepath.Join(cacheDir, "unpacked", fmt.Sprintf("postgres-%s-%s-%s", art.Version, runtime.GOOS, runtime.GOARCH))
	if err := os.MkdirAll(archivesDir, 0o755); err != nil {
		return "", err
	}
	stampFile := unpackedDir + ".sha256"
	if data, rErr := os.ReadFile(stampFile); rErr == nil && strings.EqualFold(strings.TrimSpace(string(data)), art.SHA256) {
		if _, stErr := os.Stat(filepath.Join(unpackedDir, "bin", "postgres")); stErr == nil {
			if _, st2 := os.Stat(filepath.Join(unpackedDir, "bin", "initdb")); st2 == nil {
				return unpackedDir, nil
			}
		}
	}

	jarPath := filepath.Join(archivesDir, art.AssetName)
	url := art.URL
	if mirror := strings.TrimSpace(cfg.Lakehouse.ArtifactMirrors["postgres"]); mirror != "" {
		url = mirror
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	if err := downloadAndVerify(ctx, client, url, jarPath, art.SHA256); err != nil {
		return "", fmt.Errorf("fetching pinned postgres %s: %w", art.Version, err)
	}
	if err := unpackPostgresJar(jarPath, unpackedDir, art.SHA256); err != nil {
		return "", fmt.Errorf("unpacking postgres %s: %w", art.Version, err)
	}
	return unpackedDir, nil
}

// ResolveCachedPostgresDir verifies the pinned PostgreSQL binaries exist in local
// cache without touching the network (ADR-119 cache-first / fail-closed invariant).
func ResolveCachedPostgresDir(cfg Config) (string, error) {
	art, err := PinnedPostgresArtifact(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return "", err
	}
	cacheDir, err := PostgresCacheDir(cfg)
	if err != nil {
		return "", err
	}
	unpackedDir := filepath.Join(cacheDir, "unpacked", fmt.Sprintf("postgres-%s-%s-%s", art.Version, runtime.GOOS, runtime.GOARCH))
	stampFile := unpackedDir + ".sha256"
	stampData, rErr := os.ReadFile(stampFile)
	if rErr == nil && strings.EqualFold(strings.TrimSpace(string(stampData)), postgresUnpackStamp(art.SHA256)) {
		if _, err := os.Stat(filepath.Join(unpackedDir, "bin", "postgres")); err == nil {
			if _, err := os.Stat(filepath.Join(unpackedDir, "bin", "initdb")); err == nil {
				return unpackedDir, nil
			}
		}
	}
	// Allow hydrating from a cached archive on disk if present and checksum-valid.
	jarPath := filepath.Join(cacheDir, "archives", art.AssetName)
	if err := verifyFileSHA256(jarPath, art.SHA256); err == nil {
		if uErr := unpackPostgresJar(jarPath, unpackedDir, art.SHA256); uErr == nil {
			return unpackedDir, nil
		}
	}
	return "", fmt.Errorf("missing cached native PostgreSQL %s binaries under %s; run `kakt emu fetch postgres` or configure postgresUrl", art.Version, cacheDir)
}

func unpackPostgresJar(jarPath, destDir, wantSHA string) error {
	zr, err := zip.OpenReader(jarPath)
	if err != nil {
		return err
	}
	defer zr.Close()

	var txzFile *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(f.Name, ".txz") {
			txzFile = f
			break
		}
	}
	if txzFile == nil {
		return fmt.Errorf("archive %s contains no postgres .txz payload", jarPath)
	}
	rc, err := txzFile.Open()
	if err != nil {
		return err
	}
	defer rc.Close()

	xzr, err := xz.NewReader(rc)
	if err != nil {
		return err
	}
	_ = os.RemoveAll(destDir)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	if err := extractTarStream(xzr, destDir); err != nil {
		_ = os.RemoveAll(destDir)
		return err
	}
	if err := unhardenPostgresExecutables(destDir); err != nil {
		_ = os.RemoveAll(destDir)
		return err
	}
	return os.WriteFile(destDir+".sha256", []byte(postgresUnpackStamp(wantSHA)+"\n"), 0o644)
}

// postgresUnpackFormat names how an unpacked build was prepared: a build unpacked another way is unpacked again.
const postgresUnpackFormat = "adhoc-signed"

func postgresUnpackStamp(archiveSHA string) string { return archiveSHA + " " + postgresUnpackFormat }

// unhardenPostgresExecutables re-signs the build's executables ad hoc on macOS. The build is signed with the hardened
// runtime, under which the loader ignores DYLD_INSERT_LIBRARIES: a consumer's Actor running it (a sandbox image that
// installs PostgreSQL) would escape actorShimCSource, seeing the host's files instead of the Actor's and binding the
// host's ports instead of its own. The archive's checksum is verified before this; the code is unchanged.
func unhardenPostgresExecutables(dir string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	binDir := filepath.Join(dir, "bin")
	entries, err := os.ReadDir(binDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		path := filepath.Join(binDir, e.Name())
		if out, err := exec.Command("codesign", "--force", "--sign", "-", path).CombinedOutput(); err != nil {
			return fmt.Errorf("re-signing %s: %w: %s", path, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// StartPostgresSupervisor validates an external postgresUrl (when provided) or
// starts an isolated native PostgreSQL instance in stateDir (when databases[] is non-empty).
func StartPostgresSupervisor(ctx context.Context, cfg Config, stateDir, resolvedExternalURL string) (*PostgresSupervisor, error) {
	return StartPostgresSupervisorWithPort(ctx, cfg, stateDir, resolvedExternalURL, 0, nil)
}

// StartPostgresSupervisorWithPort behaves like StartPostgresSupervisor while
// preferring preferredPort when free on loopback (for stable ports across resume).
func StartPostgresSupervisorWithPort(ctx context.Context, cfg Config, stateDir, resolvedExternalURL string, preferredPort int, reserved map[int]bool) (*PostgresSupervisor, error) {
	if cfg.Capabilities.Postgres != nil {
		return nil, fmt.Errorf("capabilities.postgres is removed (ADR-120): declare entries in databases[] with key instead")
	}
	dbKeys := make([]string, 0, len(cfg.Databases))
	for _, d := range cfg.Databases {
		dbKeys = append(dbKeys, d.Key)
	}
	if strings.TrimSpace(resolvedExternalURL) != "" {
		if err := pingPostgresURL(ctx, resolvedExternalURL, 8*time.Second); err != nil {
			return nil, fmt.Errorf("postgresUrl is unreachable (%s): %w", RedactSecrets(resolvedExternalURL), err)
		}
		urls := make(map[string]string, len(dbKeys))
		for _, k := range dbKeys {
			dbName := emuDatabaseName(cfg.TenantID, cfg.AppID, k)
			_ = execPostgresSQL(ctx, resolvedExternalURL, fmt.Sprintf(`CREATE DATABASE %s`, quotePGIdent(dbName)))
			_ = execPostgresSQL(ctx, resolvedExternalURL, fmt.Sprintf(`ALTER DATABASE %s SET TimeZone TO 'UTC'`, quotePGIdent(dbName)))
			if u, err := replaceURLDatabase(resolvedExternalURL, dbName); err == nil {
				urls[k] = u
			} else {
				urls[k] = resolvedExternalURL
			}
		}
		return &PostgresSupervisor{
			URL:          resolvedExternalURL,
			AdminURL:     resolvedExternalURL,
			DatabaseURLs: urls,
			DatabaseKeys: dbKeys,
			TenantID:     cfg.TenantID,
			AppID:        cfg.AppID,
			Managed:      false,
		}, nil
	}
	if len(dbKeys) == 0 && !cfg.Capabilities.Analytics && !cfg.Capabilities.Kagent {
		return nil, nil
	}

	pgRoot, err := ResolveCachedPostgresDir(cfg)
	if err != nil {
		return nil, err
	}
	var port int
	if preferredPort > 0 {
		port, err = FindAvailablePort(preferredPort, reserved, os.Stderr)
	} else {
		port, err = allocFreePort()
	}
	if err != nil {
		return nil, fmt.Errorf("allocating postgres port: %w", err)
	}
	pgDir := filepath.Join(stateDir, "postgres")
	dataDir := filepath.Join(pgDir, "data")
	resuming := false
	if _, err := os.Stat(filepath.Join(dataDir, "PG_VERSION")); err == nil {
		resuming = true
	}
	if !resuming {
		_ = os.RemoveAll(pgDir)
		if err := os.MkdirAll(pgDir, 0o755); err != nil {
			return nil, err
		}
	}
	cred, chownErr := resolvePostgresCredential(pgDir)
	if chownErr != nil {
		return nil, chownErr
	}

	if !resuming {
		initCmd := exec.CommandContext(ctx, filepath.Join(pgRoot, "bin", "initdb"),
			"-D", dataDir, "-U", "kakt", "--auth=trust", "--encoding=UTF8", "--no-sync",
		)
		initCmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
		if cred != nil {
			initCmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
		}
		if out, err := initCmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("initdb failed (%w):\n%s", err, strings.TrimSpace(string(out)))
		}
	} else {
		// Remove stale lockfile from an unclean exit before booting postgres on the retained PGDATA.
		_ = os.Remove(filepath.Join(dataDir, "postmaster.pid"))
	}
	if cfg.EffectiveSubstrate() == SubstrateK3s {
		if err := allowK3sPodNetworks(dataDir); err != nil {
			return nil, err
		}
	}

	prov, pErr := NewSubstrateProvider(cfg)
	if pErr != nil {
		return nil, pErr
	}
	listenHost := prov.PostgresListenHost()
	sup := &PostgresSupervisor{
		DatabaseURLs: make(map[string]string, len(dbKeys)),
		DatabaseKeys: dbKeys,
		TenantID:     cfg.TenantID,
		AppID:        cfg.AppID,
		Managed:      true,
		DataDir:      dataDir,
		Port:         port,
		pgRoot:       pgRoot,
		credential:   cred,
		listenHost:   listenHost,
		k3sBounded:   prov.PostgresBounded(),
		AdminURL:     fmt.Sprintf("postgres://kakt@127.0.0.1:%d/postgres?sslmode=disable", port),
	}
	if err := sup.startPGProcess(ctx); err != nil {
		return nil, err
	}
	for _, k := range dbKeys {
		dbName := emuDatabaseName(cfg.TenantID, cfg.AppID, k)
		roleName := emuDatabaseRole(cfg.TenantID, cfg.AppID, k)
		if err := createIsolatedDatabase(ctx, sup.AdminURL, dbName, roleName); err != nil {
			sup.Stop()
			return nil, fmt.Errorf("creating database %q: %w", k, err)
		}
		sup.DatabaseURLs[k] = fmt.Sprintf("postgres://%s@127.0.0.1:%d/%s?sslmode=disable", roleName, port, dbName)
	}
	if len(dbKeys) > 0 {
		sup.URL = sup.DatabaseURLs[dbKeys[0]]
	}
	return sup, nil
}

// allowK3sPodNetworks lets k3s pods and guest node addresses connect. It runs on
// every start because a restored PGDATA is initialised outside this function.
func allowK3sPodNetworks(dataDir string) error {
	const rules = "\n# Allow k3s pod CIDR (Cilium/Flannel) & guest node connections inside VM\nhost all all 10.42.0.0/16 trust\nhost all all 10.0.0.0/8 trust\n"
	hbaPath := filepath.Join(dataDir, "pg_hba.conf")
	raw, err := os.ReadFile(hbaPath)
	if err != nil {
		return fmt.Errorf("reading pg_hba.conf: %w", err)
	}
	if strings.Contains(string(raw), rules) {
		return nil
	}
	f, err := os.OpenFile(hbaPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening pg_hba.conf: %w", err)
	}
	if _, err := f.WriteString(rules); err != nil {
		_ = f.Close()
		return fmt.Errorf("writing pg_hba.conf: %w", err)
	}
	return f.Close()
}

func (s *PostgresSupervisor) startPGProcess(ctx context.Context) error {
	logBuf := &bytes.Buffer{}
	pgBin := filepath.Join(s.pgRoot, "bin", "postgres")
	listenHost := s.listenHost
	if listenHost == "" {
		listenHost = "127.0.0.1"
	}
	args := []string{
		"-D", s.DataDir,
		"-h", listenHost,
		"-p", strconv.Itoa(s.Port),
		"-k", "", // Disable Unix domain sockets so deep stateDir paths never exceed sun_path limits
		"-c", "max_connections=100",
		"-c", "timezone=UTC",
	}
	if s.k3sBounded {
		args = append(args,
			"-c", "max_wal_size=256MB",
			"-c", "wal_keep_size=64MB",
			"-c", "shared_buffers=64MB",
		)
	} else {
		args = append(args, "-F") // Skip fsync for ephemeral test speed
	}
	pgCmd := exec.Command(pgBin, args...)
	pgCmd.Env = append(os.Environ(), "TZ=UTC")
	pgCmd.Stdout = logBuf
	pgCmd.Stderr = logBuf
	attr := &syscall.SysProcAttr{Setpgid: true}
	if s.credential != nil {
		attr.Credential = s.credential
	}
	pgCmd.SysProcAttr = attr
	if err := pgCmd.Start(); err != nil {
		return fmt.Errorf("starting supervised postgres: %w", err)
	}
	pgid, _ := syscall.Getpgid(pgCmd.Process.Pid)
	s.cmd = pgCmd
	s.pgid = pgid
	s.logs = logBuf

	if err := pingPostgresURL(ctx, s.AdminURL, 15*time.Second); err != nil {
		s.stopPGProcess()
		return fmt.Errorf("supervised postgres failed readiness (%w); logs:\n%s", err, strings.TrimSpace(logBuf.String()))
	}
	return nil
}

func (s *PostgresSupervisor) stopPGProcess() {
	if s == nil || !s.Managed || s.cmd == nil || s.cmd.Process == nil {
		return
	}
	if s.pgRoot != "" {
		pgCtl := filepath.Join(s.pgRoot, "bin", "pg_ctl")
		stopCmd := exec.Command(pgCtl, "-D", s.DataDir, "-m", "fast", "-w", "-t", "5", "stop")
		if s.credential != nil {
			stopCmd.SysProcAttr = &syscall.SysProcAttr{Credential: s.credential}
		}
		_ = stopCmd.Run()
	}
	_ = syscall.Kill(s.cmd.Process.Pid, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- s.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if s.pgid > 0 {
			_ = syscall.Kill(-s.pgid, syscall.SIGKILL)
		} else {
			_ = s.cmd.Process.Kill()
		}
		<-done
	}
	s.cmd = nil
	s.pgid = 0
}

func emuDatabaseName(tenantID, appID, key string) string {
	return fmt.Sprintf("%s-%s-%s-db", tenantID, appID, key)
}

func emuDatabaseRole(tenantID, appID, key string) string {
	return fmt.Sprintf("tenant_%s_%s_%s_user", tenantID, appID, key)
}

func replaceURLDatabase(rawURL, dbName string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.Path = "/" + dbName
	return u.String(), nil
}

func createIsolatedDatabase(ctx context.Context, adminURL, dbName, roleName string) error {
	qRole := quotePGIdent(roleName)
	qDB := quotePGIdent(dbName)
	roleSQL := fmt.Sprintf(`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '%s') THEN CREATE ROLE %s WITH LOGIN; END IF; END $$;`, strings.ReplaceAll(roleName, "'", "''"), qRole)
	if err := execPostgresSQL(ctx, adminURL, roleSQL); err != nil {
		return err
	}
	if err := execPostgresSQL(ctx, adminURL, fmt.Sprintf(`CREATE DATABASE %s OWNER %s`, qDB, qRole)); err != nil {
		if !strings.Contains(strings.ToLower(err.Error()), "already exists") {
			return err
		}
	}
	if err := execPostgresSQL(ctx, adminURL, fmt.Sprintf(`ALTER DATABASE %s SET TimeZone TO 'UTC'`, qDB)); err != nil {
		return err
	}
	if err := execPostgresSQL(ctx, adminURL, fmt.Sprintf(`REVOKE ALL ON DATABASE %s FROM PUBLIC`, qDB)); err != nil {
		return err
	}
	return execPostgresSQL(ctx, adminURL, fmt.Sprintf(`GRANT CONNECT ON DATABASE %s TO %s`, qDB, qRole))
}

// EnsureDatabases creates any newly declared logical databases on an already
// running supervised Postgres instance (or resolves URLs on an external one)
// and updates s.DatabaseURLs without touching existing databases.
func (s *PostgresSupervisor) EnsureDatabases(ctx context.Context, tenantID, appID string, dbKeys []string) error {
	if s == nil {
		return nil
	}
	if s.DatabaseURLs == nil {
		s.DatabaseURLs = map[string]string{}
	}
	for _, k := range dbKeys {
		if _, exists := s.DatabaseURLs[k]; exists {
			continue
		}
		if !s.Managed {
			s.DatabaseURLs[k] = s.URL
			continue
		}
		adminURL := fmt.Sprintf("postgres://kakt@127.0.0.1:%d/postgres?sslmode=disable", s.Port)
		dbName := emuDatabaseName(tenantID, appID, k)
		roleName := emuDatabaseRole(tenantID, appID, k)
		if err := createIsolatedDatabase(ctx, adminURL, dbName, roleName); err != nil {
			return fmt.Errorf("creating database %q: %w", k, err)
		}
		s.DatabaseURLs[k] = fmt.Sprintf("postgres://%s@127.0.0.1:%d/%s?sslmode=disable", roleName, s.Port, dbName)
	}
	s.DatabaseKeys = append([]string{}, dbKeys...)
	if len(dbKeys) > 0 && s.URL == "" {
		s.URL = s.DatabaseURLs[dbKeys[0]]
	}
	return nil
}

// Reset wipes and recreates each declared database on a supervised Postgres instance.
func (s *PostgresSupervisor) Reset(ctx context.Context) error {
	if s == nil || !s.Managed || s.Port <= 0 {
		return nil
	}
	adminURL := fmt.Sprintf("postgres://kakt@127.0.0.1:%d/postgres?sslmode=disable", s.Port)
	for _, k := range s.DatabaseKeys {
		dbName := emuDatabaseName(s.TenantID, s.AppID, k)
		roleName := emuDatabaseRole(s.TenantID, s.AppID, k)
		qDB := quotePGIdent(dbName)
		if err := execPostgresSQL(ctx, adminURL, fmt.Sprintf(`DROP DATABASE IF EXISTS %s WITH (FORCE)`, qDB)); err != nil {
			return err
		}
		if err := createIsolatedDatabase(ctx, adminURL, dbName, roleName); err != nil {
			return err
		}
	}
	return nil
}

// SnapshotPGDATA quiesces the supervised Postgres server cleanly, copies PGDATA
// into destDir, and restarts Postgres on the exact same port.
func (s *PostgresSupervisor) SnapshotPGDATA(ctx context.Context, destDir string) error {
	if s == nil || !s.Managed || s.DataDir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopPGProcess()
	_ = os.Remove(filepath.Join(s.DataDir, "postmaster.pid"))
	_ = os.RemoveAll(destDir)
	copyErr := copyDir(s.DataDir, destDir)
	if startErr := s.startPGProcess(ctx); startErr != nil && copyErr == nil {
		return startErr
	}
	return copyErr
}

// RestorePGDATA stops the supervised Postgres server, replaces PGDATA with srcDir,
// and restarts Postgres on the exact same port so DATABASE_URLs remain valid.
func (s *PostgresSupervisor) RestorePGDATA(ctx context.Context, srcDir string) error {
	if s == nil || !s.Managed || s.DataDir == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopPGProcess()
	if err := os.RemoveAll(s.DataDir); err != nil {
		return err
	}
	if err := copyDir(srcDir, s.DataDir); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(s.DataDir, "postmaster.pid"))
	if _, err := resolvePostgresCredential(filepath.Dir(s.DataDir)); err != nil {
		return err
	}
	return s.startPGProcess(ctx)
}

// Stop cleanly shuts down a supervised Postgres process group.
func (s *PostgresSupervisor) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopPGProcess()
}

func resolvePostgresCredential(dir string) (*syscall.Credential, error) {
	if os.Geteuid() != 0 {
		return nil, nil
	}
	for _, uname := range []string{"postgres", "nobody"} {
		u, err := user.Lookup(uname)
		if err != nil {
			continue
		}
		uid, uErr := strconv.ParseUint(u.Uid, 10, 32)
		gid, gErr := strconv.ParseUint(u.Gid, 10, 32)
		if uErr != nil || gErr != nil {
			continue
		}
		if err := os.Chown(dir, int(uid), int(gid)); err != nil {
			return nil, fmt.Errorf("chown %s for postgres user %s: %w", dir, uname, err)
		}
		return &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)}, nil
	}
	return nil, fmt.Errorf("running supervised postgres as root requires a non-root 'postgres' or 'nobody' user")
}

func pingPostgresURL(ctx context.Context, rawURL string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		conn, err := pgx.Connect(pctx, rawURL)
		if err == nil {
			err = conn.Ping(pctx)
			_ = conn.Close(pctx)
		}
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	return lastErr
}

func execPostgresSQL(ctx context.Context, rawURL, sqlStmt string) error {
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(pctx, rawURL)
	if err != nil {
		return err
	}
	defer conn.Close(pctx)
	_, err = conn.Exec(pctx, sqlStmt)
	return err
}
