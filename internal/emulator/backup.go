package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kamarkat/kamarkat/internal/platform/environment"
)

// PGExtensionInfo records an installed PostgreSQL extension and version.
type PGExtensionInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// PGTablespaceInfo records a non-default PostgreSQL tablespace dependency.
type PGTablespaceInfo struct {
	Name     string `json:"name"`
	Location string `json:"location"`
}

// PGDatabaseInfo records metadata for one captured non-template database.
type PGDatabaseInfo struct {
	Name       string            `json:"name"`
	Owner      string            `json:"owner"`
	Encoding   string            `json:"encoding"`
	Collate    string            `json:"collate"`
	CType      string            `json:"ctype"`
	Tablespace string            `json:"tablespace"`
	Extensions []PGExtensionInfo `json:"extensions,omitempty"`
	DumpFile   string            `json:"dumpFile"`
}

// PGInventory records the PostgreSQL cluster & database portability contract (ADR-125 §2).
type PGInventory struct {
	ServerVersion    string             `json:"serverVersion"`
	ServerVersionNum int                `json:"serverVersionNum"`
	CapturedAt       time.Time          `json:"capturedAt"`
	GlobalsFile      string             `json:"globalsFile"`
	Tablespaces      []PGTablespaceInfo `json:"tablespaces,omitempty"`
	Databases        []PGDatabaseInfo   `json:"databases"`
}

// Type aliases onto environment.Environment's shared backup contract.
type (
	BackupExportOptions    = environment.BackupExportOptions
	BackupExportResult     = environment.BackupExportResult
	BackupRestoreOptions   = environment.BackupRestoreOptions
	BackupRestoreResult    = environment.BackupRestoreResult
	BackupSnapshotSummary  = environment.BackupSnapshotSummary
	BackupRotateKeyOptions = environment.BackupRotateKeyOptions
)

// EmulatorBackupProvider implements environment.BackupProvider for local envtest/k3s emulators.
type EmulatorBackupProvider struct {
	emu *Emulator
}

var _ environment.BackupProvider = (*EmulatorBackupProvider)(nil)

// Backup returns the environment.BackupProvider implementation for this Emulator.
func (e *Emulator) Backup() environment.BackupProvider {
	return &EmulatorBackupProvider{emu: e}
}

func (p *EmulatorBackupProvider) Export(ctx context.Context, opts environment.BackupExportOptions) (environment.BackupExportResult, error) {
	return BackupExport(ctx, p.emu, opts)
}

func (p *EmulatorBackupProvider) Restore(ctx context.Context, opts environment.BackupRestoreOptions) (environment.BackupRestoreResult, error) {
	return BackupRestore(ctx, opts)
}

func (p *EmulatorBackupProvider) Snapshots(ctx context.Context, repo, passwordFile, rcloneConfigPath string) ([]environment.BackupSnapshotSummary, error) {
	return BackupSnapshots(ctx, repo, passwordFile, rcloneConfigPath)
}

func (p *EmulatorBackupProvider) Check(ctx context.Context, opts environment.BackupCheckOptions) error {
	return BackupCheck(ctx, opts.Repo, opts.PasswordFile, opts.RcloneConfigPath, opts.ReadData)
}

func (p *EmulatorBackupProvider) RotateKey(ctx context.Context, opts environment.BackupRotateKeyOptions) error {
	return BackupRotateKey(ctx, opts)
}

// validateHostRepoOutsideStateDir enforces ADR-125 §4: the host-managed local Restic
// repository must live outside the VM/emulator replaceable <stateDir>.
func validateHostRepoOutsideStateDir(repoPath, stateDir string) error {
	rp := strings.TrimSpace(repoPath)
	if rp == "" {
		return fmt.Errorf("local Restic repository path (--repo) is required and must be host-managed outside stateDir")
	}
	absRepo, err := filepath.Abs(rp)
	if err != nil {
		return err
	}
	absState, err := filepath.Abs(stateDir)
	if err != nil {
		return err
	}
	rel, relErr := filepath.Rel(absState, absRepo)
	if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("local Restic repository %q must reside outside instance stateDir %q", absRepo, absState)
	}
	return nil
}

// backupCaptureDir holds the PostgreSQL and etcd captures under stateDir while Restic reads it.
// A fixed path lets Restic find the parent snapshot and stay incremental.
const backupCaptureDir = "backup-capture"

// durableStatePaths is the ADR-125 §3 durable inventory, relative to stateDir: what
// an instance keeps across `down` and `up`. Everything absent from it is
// regenerated at startup or is runtime scratch.
var durableStatePaths = []string{
	"s3/data",
	"s3/sidecar",
	"s3/versions",
	"state/openfga.json",
	"state/lakehouse-openfga.json",
	"state/gateway.json",
	"state/modelsets.json",
	"state/modes.json",
	// Agent definitions embed platform endpoints, so restored ports are preferred.
	"state/ports.json",
	"workspaces",
	"github",
	"youtube",
	"gitea/data",
	"npm",
	"oci",
	"analytics",
	"kagent/ateapi",
	"kagent/secrets",
	"observability/store",
	// The key the API server encrypts Secrets in etcd with: restored etcd is unreadable without it.
	SecretEncryptionFile,
}

// durableStateExcludes are the regenerated parts inside durableStatePaths.
var durableStateExcludes = []string{
	"s3/data/.vgwlocks",
	"github/shims",
	"github/work",
	"github/tokens",
	"youtube/clients",
	"analytics/cube-app",
	"analytics/cubestore",
	"analytics/tokens",
	"analytics/work",
	"kagent/ateapi/golden/*/rootfs",
	"kagent/ateapi/actors/*/*/rootfs/scratch",
	"observability/store/cache",
	"observability/store/snapshots",
	"observability/store/tmp",
	"observability/store/flock.lock",
	"observability/store/.vm_app_running",
}

// cacheTag marks a folder whose contents are never backed up (bford.info/cachedir):
// a workload excludes its own folders with it, and the platform knows none of them.
const (
	cacheTag          = "CACHEDIR.TAG"
	cacheTagSignature = "Signature: 8a477f597d28d172789f06886806bc55"
)

// existingPaths returns the candidates present under stateDir.
func existingPaths(stateDir string, candidates []string) ([]string, error) {
	var out []string
	for _, rel := range candidates {
		_, err := os.Stat(filepath.Join(stateDir, rel))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rel)
	}
	return out, nil
}

// DumpPostgresLogical captures globals, dynamic non-template DBs, and pg-inventory.json (ADR-125 §2).
func DumpPostgresLogical(ctx context.Context, clientBin, adminURL, outDir string) (PGInventory, error) {
	if err := os.MkdirAll(filepath.Join(outDir, "dbs"), 0o755); err != nil {
		return PGInventory{}, err
	}
	conn, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		return PGInventory{}, fmt.Errorf("connecting to postgres for inventory: %w", err)
	}
	defer conn.Close(ctx)

	var srvVer, srvVerNumStr string
	if err := conn.QueryRow(ctx, "SHOW server_version").Scan(&srvVer); err != nil {
		return PGInventory{}, fmt.Errorf("querying server_version: %w", err)
	}
	if err := conn.QueryRow(ctx, "SHOW server_version_num").Scan(&srvVerNumStr); err != nil {
		return PGInventory{}, fmt.Errorf("querying server_version_num: %w", err)
	}
	srvVerNum, err := strconv.Atoi(strings.TrimSpace(srvVerNumStr))
	if err != nil {
		return PGInventory{}, fmt.Errorf("parsing server_version_num: %w", err)
	}

	inv := PGInventory{
		ServerVersion:    strings.TrimSpace(srvVer),
		ServerVersionNum: srvVerNum,
		CapturedAt:       time.Now().UTC(),
		GlobalsFile:      "globals.sql",
	}

	tsRows, err := conn.Query(ctx, `
		SELECT spcname, pg_catalog.pg_tablespace_location(oid)
		FROM pg_catalog.pg_tablespace
		WHERE spcname NOT IN ('pg_default', 'pg_global')
		ORDER BY spcname
	`)
	if err != nil {
		return PGInventory{}, fmt.Errorf("querying tablespaces: %w", err)
	}
	for tsRows.Next() {
		var ts PGTablespaceInfo
		if err := tsRows.Scan(&ts.Name, &ts.Location); err != nil {
			tsRows.Close()
			return PGInventory{}, err
		}
		inv.Tablespaces = append(inv.Tablespaces, ts)
	}
	if err := tsRows.Err(); err != nil {
		return PGInventory{}, err
	}

	dbRows, err := conn.Query(ctx, `
		SELECT d.datname,
		       pg_catalog.pg_get_userbyid(d.datdba),
		       pg_catalog.pg_encoding_to_char(d.encoding),
		       d.datcollate,
		       d.datctype,
		       COALESCE(t.spcname, 'pg_default')
		FROM pg_catalog.pg_database d
		LEFT JOIN pg_catalog.pg_tablespace t ON d.dattablespace = t.oid
		WHERE NOT d.datistemplate
		ORDER BY d.datname
	`)
	if err != nil {
		return PGInventory{}, fmt.Errorf("discovering databases: %w", err)
	}
	var dbs []PGDatabaseInfo
	for dbRows.Next() {
		var d PGDatabaseInfo
		if err := dbRows.Scan(&d.Name, &d.Owner, &d.Encoding, &d.Collate, &d.CType, &d.Tablespace); err != nil {
			dbRows.Close()
			return PGInventory{}, err
		}
		dbs = append(dbs, d)
	}
	if err := dbRows.Err(); err != nil {
		return PGInventory{}, err
	}

	// Export one snapshot per database before dumping any, so every dump reads the
	// same moment even if an in-cluster writer keeps committing (ADR-125 §2).
	urls := make([]string, len(dbs))
	snapshots := make([]string, len(dbs))
	for i := range dbs {
		dbURL, err := replaceURLDatabase(adminURL, dbs[i].Name)
		if err != nil {
			return PGInventory{}, err
		}
		dbConn, err := pgx.Connect(ctx, dbURL)
		if err != nil {
			return PGInventory{}, fmt.Errorf("connecting to database %q: %w", dbs[i].Name, err)
		}
		defer dbConn.Close(context.Background())
		if _, err := dbConn.Exec(ctx, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"); err != nil {
			return PGInventory{}, fmt.Errorf("opening snapshot in %q: %w", dbs[i].Name, err)
		}
		if err := dbConn.QueryRow(ctx, "SELECT pg_export_snapshot()").Scan(&snapshots[i]); err != nil {
			return PGInventory{}, fmt.Errorf("exporting snapshot in %q: %w", dbs[i].Name, err)
		}
		urls[i] = dbURL
		extRows, err := dbConn.Query(ctx, `SELECT extname, extversion FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql' ORDER BY extname`)
		if err != nil {
			return PGInventory{}, fmt.Errorf("querying extensions in %q: %w", dbs[i].Name, err)
		}
		for extRows.Next() {
			var ext PGExtensionInfo
			if err := extRows.Scan(&ext.Name, &ext.Version); err != nil {
				extRows.Close()
				return PGInventory{}, err
			}
			dbs[i].Extensions = append(dbs[i].Extensions, ext)
		}
		if err := extRows.Err(); err != nil {
			return PGInventory{}, err
		}
	}

	globalsPath := filepath.Join(outDir, "globals.sql")
	if out, err := exec.CommandContext(ctx, filepath.Join(clientBin, "pg_dumpall"), "--globals-only", "--dbname", adminURL, "-f", globalsPath).CombinedOutput(); err != nil {
		return PGInventory{}, fmt.Errorf("pg_dumpall --globals-only failed (%w): %s", err, RedactSecrets(string(out), adminURL))
	}
	for i := range dbs {
		dumpRel := filepath.Join("dbs", dbs[i].Name+".dump")
		// Fast compression bounds the disk a dump needs. Output is a stable stream per
		// table, so Restic still deduplicates everything before the first changed row.
		// The lock timeout covers a suspended writer that holds a table lock.
		if out, err := exec.CommandContext(ctx, filepath.Join(clientBin, "pg_dump"), "-Fc", "--compress=zstd:1",
			"--snapshot="+snapshots[i], "--lock-wait-timeout=60s", "-f", filepath.Join(outDir, dumpRel), urls[i]).CombinedOutput(); err != nil {
			return PGInventory{}, fmt.Errorf("pg_dump %q failed (%w): %s", dbs[i].Name, err, RedactSecrets(string(out), urls[i]))
		}
		dbs[i].DumpFile = dumpRel
	}
	inv.Databases = dbs

	if err := writeJSONFileAtomic(filepath.Join(outDir, "pg-inventory.json"), inv); err != nil {
		return PGInventory{}, err
	}
	return inv, nil
}

// ValidatePGInventory checks target cluster portability against the captured PGInventory (ADR-125 §2).
func ValidatePGInventory(ctx context.Context, targetAdminURL string, inv PGInventory) error {
	if len(inv.Tablespaces) > 0 {
		names := make([]string, 0, len(inv.Tablespaces))
		for _, ts := range inv.Tablespaces {
			names = append(names, fmt.Sprintf("%s (%s)", ts.Name, ts.Location))
		}
		return fmt.Errorf("incompatible non-default tablespaces in backup (%s); explicit tablespace mapping required", strings.Join(names, ", "))
	}

	conn, err := pgx.Connect(ctx, targetAdminURL)
	if err != nil {
		return fmt.Errorf("connecting to target postgres for inventory validation: %w", err)
	}
	defer conn.Close(ctx)

	var targetVerNumStr string
	if err := conn.QueryRow(ctx, "SHOW server_version_num").Scan(&targetVerNumStr); err != nil {
		return err
	}
	targetVerNum, err := strconv.Atoi(strings.TrimSpace(targetVerNumStr))
	if err != nil {
		return fmt.Errorf("parsing target server_version_num: %w", err)
	}
	if targetVerNum/10000 < inv.ServerVersionNum/10000 {
		return fmt.Errorf("target PostgreSQL major version (%d) is older than backup (%d / %s)", targetVerNum/10000, inv.ServerVersionNum/10000, inv.ServerVersion)
	}

	avail := map[string]bool{}
	rows, err := conn.Query(ctx, `SELECT name FROM pg_catalog.pg_available_extensions`)
	if err != nil {
		return fmt.Errorf("querying pg_available_extensions: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		avail[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, db := range inv.Databases {
		if db.Tablespace != "" && db.Tablespace != "pg_default" {
			return fmt.Errorf("database %q requires non-default tablespace %q", db.Name, db.Tablespace)
		}
		for _, ext := range db.Extensions {
			if !avail[ext.Name] {
				return fmt.Errorf("database %q requires extension %q (%s) which is unavailable on target PostgreSQL", db.Name, ext.Name, ext.Version)
			}
		}
	}
	return nil
}

// RestorePostgresLogical initializes a clean PG cluster in stagePGDir, validates pg-inventory.json,
// applies globals.sql, restores every non-template DB via pg_restore --create, and stops PG cleanly.
func RestorePostgresLogical(ctx context.Context, pgRoot, clientBin, stagePGDir string, port int, captureDir string) (PGInventory, error) {
	rawInv, err := os.ReadFile(filepath.Join(captureDir, "pg-inventory.json"))
	if err != nil {
		return PGInventory{}, fmt.Errorf("reading pg-inventory.json: %w", err)
	}
	var inv PGInventory
	if err := json.Unmarshal(rawInv, &inv); err != nil {
		return PGInventory{}, fmt.Errorf("parsing pg-inventory.json: %w", err)
	}

	dataDir := filepath.Join(stagePGDir, "data")
	_ = os.RemoveAll(stagePGDir)
	if err := os.MkdirAll(stagePGDir, 0o755); err != nil {
		return PGInventory{}, err
	}
	cred, err := resolvePostgresCredential(stagePGDir)
	if err != nil {
		return PGInventory{}, err
	}

	initCmd := exec.CommandContext(ctx, filepath.Join(pgRoot, "bin", "initdb"),
		"-D", dataDir, "-U", "kakt", "--auth=trust", "--encoding=UTF8",
	)
	initCmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	if cred != nil {
		initCmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
	}
	if out, err := initCmd.CombinedOutput(); err != nil {
		return PGInventory{}, fmt.Errorf("staged initdb failed (%w): %s", err, strings.TrimSpace(string(out)))
	}

	sup := &PostgresSupervisor{
		Managed:    true,
		DataDir:    dataDir,
		Port:       port,
		pgRoot:     pgRoot,
		credential: cred,
		AdminURL:   fmt.Sprintf("postgres://kakt@127.0.0.1:%d/postgres?sslmode=disable", port),
	}
	if err := sup.startPGProcess(ctx); err != nil {
		return PGInventory{}, err
	}
	defer sup.Stop()

	if err := ValidatePGInventory(ctx, sup.AdminURL, inv); err != nil {
		return PGInventory{}, err
	}

	// initdb already created the bootstrap superuser; every other statement must succeed.
	globals, err := os.ReadFile(filepath.Join(captureDir, inv.GlobalsFile))
	if err != nil {
		return PGInventory{}, fmt.Errorf("reading %s: %w", inv.GlobalsFile, err)
	}
	psql := exec.CommandContext(ctx, filepath.Join(clientBin, "psql"), "-X", "-q", "-v", "ON_ERROR_STOP=1", "--dbname", sup.AdminURL)
	psql.Stdin = strings.NewReader(strings.Replace(string(globals), "CREATE ROLE kakt;\n", "", 1))
	if out, err := psql.CombinedOutput(); err != nil {
		return PGInventory{}, fmt.Errorf("restoring globals.sql failed (%w): %s", err, RedactSecrets(string(out), sup.AdminURL))
	}

	for _, db := range inv.Databases {
		args := []string{"--exit-on-error", "--dbname", sup.AdminURL}
		if db.Name != "postgres" { // initdb already created it
			args = append(args, "--create")
		}
		args = append(args, filepath.Join(captureDir, db.DumpFile))
		if out, err := exec.CommandContext(ctx, filepath.Join(clientBin, "pg_restore"), args...).CombinedOutput(); err != nil {
			return PGInventory{}, fmt.Errorf("pg_restore %q failed (%w): %s", db.Name, err, RedactSecrets(string(out), sup.AdminURL))
		}
	}

	return inv, nil
}

// Named refusals a consumer matches on (ADR-125 §4).
var (
	ErrBackupRepositoryNotFound = errors.New("BackupRepositoryNotFound")
	ErrBackupWrongPassword      = errors.New("BackupWrongPassword")
)

// resticExitErrors maps Restic's documented exit codes to named refusals.
var resticExitErrors = map[int]error{
	10: ErrBackupRepositoryNotFound,
	12: ErrBackupWrongPassword,
}

func resticCommand(ctx context.Context, bins BackupBinaries, repo, passwordFile, rcloneConfigPath string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bins.Restic, append([]string{"-r", repo, "--password-file", passwordFile}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+filepath.Dir(bins.Rclone)+string(os.PathListSeparator)+os.Getenv("PATH"))
	if strings.TrimSpace(rcloneConfigPath) != "" {
		cmd.Env = append(cmd.Env, "RCLONE_CONFIG="+rcloneConfigPath)
	}
	return cmd
}

func runResticCmd(ctx context.Context, bins BackupBinaries, dir, repo, passwordFile, rcloneConfigPath string, args ...string) ([]byte, error) {
	cmd := resticCommand(ctx, bins, repo, passwordFile, rcloneConfigPath, args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && resticExitErrors[exit.ExitCode()] != nil {
			err = resticExitErrors[exit.ExitCode()]
		}
		return nil, fmt.Errorf("%w: %s", err, RedactSecrets(strings.TrimSpace(stderr.String()), passwordFile, rcloneConfigPath))
	}
	return stdout.Bytes(), nil
}

// ensureResticRepoInitialized creates repo only when Restic reports that none exists;
// a wrong password or an unreachable remote is an error. chunkerArgs apply on creation.
func ensureResticRepoInitialized(ctx context.Context, bins BackupBinaries, repo, passwordFile, rcloneConfigPath string, chunkerArgs ...string) error {
	_, err := runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, "cat", "config")
	if err == nil {
		return nil
	}
	if !errors.Is(err, ErrBackupRepositoryNotFound) {
		return fmt.Errorf("opening restic repo %q: %w", repo, err)
	}
	if _, err := runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, append([]string{"init"}, chunkerArgs...)...); err != nil {
		return fmt.Errorf("initializing restic repo %q: %w", repo, err)
	}
	return nil
}

// absolutePaths makes caller-supplied file paths independent of the working directory.
func absolutePaths(paths ...*string) error {
	for _, p := range paths {
		if strings.TrimSpace(*p) == "" {
			continue
		}
		abs, err := filepath.Abs(*p)
		if err != nil {
			return err
		}
		*p = abs
	}
	return nil
}

// BackupExport captures one coordinated recovery point of a running instance into the
// host-managed local Restic repo, releases the write barrier, and then optionally
// transfers the snapshot with `restic copy`.
func BackupExport(ctx context.Context, e *Emulator, opts BackupExportOptions) (BackupExportResult, error) {
	if e == nil {
		return BackupExportResult{}, fmt.Errorf("backup export needs a running instance: PostgreSQL is captured from the live server")
	}
	if e.Postgres != nil && !e.Postgres.Managed {
		return BackupExportResult{}, fmt.Errorf("backup export does not cover an external postgresUrl")
	}
	if strings.TrimSpace(opts.PasswordFile) == "" {
		return BackupExportResult{}, fmt.Errorf("passwordFile is required")
	}
	if err := absolutePaths(&opts.RepoPath, &opts.PasswordFile, &opts.RcloneConfigPath); err != nil {
		return BackupExportResult{}, err
	}
	if err := validateHostRepoOutsideStateDir(opts.RepoPath, e.stateDir); err != nil {
		return BackupExportResult{}, err
	}
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return BackupExportResult{}, err
	}
	if err := ensureResticRepoInitialized(ctx, bins, opts.RepoPath, opts.PasswordFile, ""); err != nil {
		return BackupExportResult{}, err
	}

	res, err := e.captureSnapshot(ctx, bins, opts)
	if err != nil {
		return BackupExportResult{}, err
	}
	if strings.TrimSpace(opts.RemoteRepo) != "" {
		res.RemoteRepo = opts.RemoteRepo
		if res.RemoteSnapshotID, err = copySnapshotToRemote(ctx, bins, opts, res.SnapshotID); err != nil {
			return res, fmt.Errorf("local snapshot %s is committed, but the remote copy failed: %w", res.SnapshotID, err)
		}
	}
	return res, nil
}

// withCapture holds the write barrier while store saves the captured state. store
// gets the paths to save, relative to stateDir.
func (e *Emulator) withCapture(ctx context.Context, clientBin string, store func(paths []string) error) (PGInventory, error) {
	resume, err := e.quiesceWriters(ctx)
	defer resume()
	if err != nil {
		return PGInventory{}, err
	}
	if err := e.persistRuntimeState(ctx); err != nil {
		return PGInventory{}, fmt.Errorf("flushing runtime state: %w", err)
	}
	if e.Analytics != nil {
		if err := e.Analytics.PersistState(); err != nil {
			return PGInventory{}, fmt.Errorf("flushing analytics state: %w", err)
		}
	}

	capture := filepath.Join(e.stateDir, backupCaptureDir)
	if err := os.RemoveAll(capture); err != nil {
		return PGInventory{}, err
	}
	defer os.RemoveAll(capture)
	isK3s := e.Config.EffectiveSubstrate() == SubstrateK3s
	candidates := durableStatePaths
	if isK3s {
		candidates = append(append([]string(nil), durableStatePaths...), k3sDurableStatePaths...)
	}
	durable, err := existingPaths(e.stateDir, candidates)
	if err != nil {
		return PGInventory{}, err
	}
	if len(durable) == 0 {
		return PGInventory{}, fmt.Errorf("no durable state found under %s", e.stateDir)
	}
	if err := os.MkdirAll(capture, 0o700); err != nil {
		return PGInventory{}, err
	}
	// PostgreSQL first: its rows name objects, which are already held still.
	var inv PGInventory
	if e.Postgres != nil {
		if inv, err = DumpPostgresLogical(ctx, clientBin, e.Postgres.AdminURL, filepath.Join(capture, "pg")); err != nil {
			return PGInventory{}, err
		}
	}
	if isK3s {
		err = captureK3sDatastore(ctx, filepath.Join(filepath.Dir(e.stateDir), k3sDataSubdir), filepath.Join(capture, k3sDataSubdir))
	} else {
		err = captureEtcd(filepath.Join(e.stateDir, "etcd"), filepath.Join(capture, "etcd"))
	}
	if err != nil {
		return PGInventory{}, err
	}
	return inv, store(append([]string{backupCaptureDir}, durable...))
}

// captureSnapshot commits the local Restic snapshot under the write barrier.
func (e *Emulator) captureSnapshot(ctx context.Context, bins BackupBinaries, opts BackupExportOptions) (BackupExportResult, error) {
	var snapID string
	var saved []string
	inv, err := e.withCapture(ctx, bins.PGClientBin, func(paths []string) error {
		saved = paths[1:]
		args := append([]string{"backup", "--json", "--exclude-caches"}, paths...)
		for _, ex := range durableStateExcludes {
			args = append(args, "--exclude", filepath.Join(e.stateDir, ex))
		}
		for _, tag := range opts.Tags {
			if t := strings.TrimSpace(tag); t != "" {
				args = append(args, "--tag", t)
			}
		}
		out, err := runResticCmd(ctx, bins, e.stateDir, opts.RepoPath, opts.PasswordFile, "", args...)
		if err != nil {
			return fmt.Errorf("restic backup failed: %w", err)
		}
		if snapID = parseResticSummarySnapshotID(out); snapID == "" {
			return fmt.Errorf("restic backup reported no snapshot id")
		}
		return nil
	})
	if err != nil {
		return BackupExportResult{}, err
	}
	if err := refuseExcludedState(ctx, bins, opts, snapID); err != nil {
		return BackupExportResult{}, err
	}
	return BackupExportResult{
		SnapshotID:    snapID,
		RepoPath:      opts.RepoPath,
		CommittedAt:   time.Now().UTC(),
		DatabaseCount: len(inv.Databases),
		DurablePaths:  saved,
	}, nil
}

// refuseExcludedState reads back what the snapshot holds. A snapshot holding state
// durableStateExcludes names, or anything in a folder marked with cacheTag, is removed, and the backup fails before any remote copy.
func refuseExcludedState(ctx context.Context, bins BackupBinaries, opts BackupExportOptions, snapID string) error {
	out, err := runResticCmd(ctx, bins, "", opts.RepoPath, opts.PasswordFile, "", "ls", snapID)
	if err != nil {
		return fmt.Errorf("reading back snapshot %s: %w", snapID, err)
	}
	lines := strings.Split(string(out), "\n")
	tagged := map[string]bool{}
	for _, line := range lines {
		if path.Base(line) == cacheTag {
			tagged[path.Dir(line)] = true
		}
	}
	for _, line := range lines {
		rel, ok := strings.CutPrefix(line, "/")
		if !ok {
			continue
		}
		if tagged[path.Dir(line)] && path.Base(line) != cacheTag {
			return dropSnapshot(ctx, bins, opts, snapID, rel)
		}
		for _, ex := range durableStateExcludes {
			held, err := filepath.Match(ex, rel)
			if err != nil {
				return err
			}
			if !held {
				continue
			}
			return dropSnapshot(ctx, bins, opts, snapID, rel)
		}
	}
	return nil
}

func dropSnapshot(ctx context.Context, bins BackupBinaries, opts BackupExportOptions, snapID, held string) error {
	if _, err := runResticCmd(ctx, bins, "", opts.RepoPath, opts.PasswordFile, "", "forget", snapID); err != nil {
		return fmt.Errorf("snapshot %s holds %s, which is never backed up, and could not be removed: %w", snapID, held, err)
	}
	return fmt.Errorf("the snapshot held %s, which is never backed up: it was removed", held)
}

// copySnapshotToRemote transfers one snapshot and returns its id in the remote
// repository, which differs from the local id.
func copySnapshotToRemote(ctx context.Context, bins BackupBinaries, opts BackupExportOptions, snapID string) (string, error) {
	from := []string{"--from-repo", opts.RepoPath, "--from-password-file", opts.PasswordFile}
	// Shared chunker parameters are what let the remote deduplicate copied data.
	if err := ensureResticRepoInitialized(ctx, bins, opts.RemoteRepo, opts.PasswordFile, opts.RcloneConfigPath,
		append([]string{"--copy-chunker-params"}, from...)...); err != nil {
		return "", err
	}
	if _, err := runResticCmd(ctx, bins, "", opts.RemoteRepo, opts.PasswordFile, opts.RcloneConfigPath, append(append([]string{"copy"}, from...), snapID)...); err != nil {
		return "", fmt.Errorf("restic copy failed: %w", err)
	}
	out, err := runResticCmd(ctx, bins, "", opts.RemoteRepo, opts.PasswordFile, opts.RcloneConfigPath, "snapshots", "--json")
	if err != nil {
		return "", err
	}
	var snaps []struct {
		ID       string `json:"id"`
		Original string `json:"original"`
	}
	if err := json.Unmarshal(out, &snaps); err != nil {
		return "", fmt.Errorf("parsing remote snapshots: %w", err)
	}
	for _, sn := range snaps {
		if sn.ID == snapID || sn.Original == snapID {
			return sn.ID, nil
		}
	}
	return "", fmt.Errorf("snapshot %s is not in the remote repository after copy", snapID)
}

func resolveInstanceStateDir(instanceName string) (string, error) {
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(instanceName)
	if name == "" {
		name = "default"
	}
	return filepath.Join(base, "data", name), nil
}

func parseResticSummarySnapshotID(out []byte) string {
	for _, line := range bytes.Split(out, []byte("\n")) {
		var msg struct {
			MessageType string `json:"message_type"`
			SnapshotID  string `json:"snapshot_id"`
		}
		if json.Unmarshal(line, &msg) == nil && msg.MessageType == "summary" && msg.SnapshotID != "" {
			return msg.SnapshotID
		}
	}
	return ""
}

// finishStagedInstance turns an unpacked snapshot into a startable instance: it
// rebuilds PostgreSQL from its capture and puts the cluster state in place.
func finishStagedInstance(ctx context.Context, next, pgRoot, clientBin string) (int, error) {
	durable, err := existingPaths(next, durableStatePaths)
	if err != nil {
		return 0, err
	}
	if len(durable) == 0 {
		return 0, fmt.Errorf("the backup holds no emulator state")
	}

	var dbCount int
	capture := filepath.Join(next, backupCaptureDir)
	if _, sErr := os.Stat(filepath.Join(capture, "pg")); sErr == nil {
		if pgRoot == "" {
			if pgRoot, err = ResolveCachedPostgresDir(Config{}); err != nil {
				return 0, fmt.Errorf("resolving postgres binaries for restore: %w", err)
			}
		}
		port, err := allocFreePort()
		if err != nil {
			return 0, err
		}
		inv, err := RestorePostgresLogical(ctx, pgRoot, clientBin, filepath.Join(next, "postgres"), port, filepath.Join(capture, "pg"))
		if err != nil {
			return 0, err
		}
		dbCount = len(inv.Databases)
	} else if !os.IsNotExist(sErr) {
		return 0, sErr
	}
	if err := os.Rename(filepath.Join(capture, "etcd"), filepath.Join(next, "etcd")); err != nil && !os.IsNotExist(err) {
		return 0, fmt.Errorf("staging etcd: %w", err)
	}
	if err := os.RemoveAll(capture); err != nil {
		return 0, err
	}
	return dbCount, nil
}

// BackupRestore performs a staged, crash-safe restore into an isolated generation directory (ADR-125 §5).
func BackupRestore(ctx context.Context, opts BackupRestoreOptions) (BackupRestoreResult, error) {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return BackupRestoreResult{}, err
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" {
		stateDir, err = resolveInstanceStateDir(opts.InstanceName)
		if err != nil {
			return BackupRestoreResult{}, err
		}
	}
	if err := absolutePaths(&opts.RepoPath, &opts.PasswordFile, &opts.RcloneConfigPath); err != nil {
		return BackupRestoreResult{}, err
	}
	repo := strings.TrimSpace(opts.RepoPath)
	rcloneCfg := ""
	if strings.TrimSpace(opts.RemoteRepo) != "" && repo == "" {
		repo = strings.TrimSpace(opts.RemoteRepo)
		rcloneCfg = opts.RcloneConfigPath
	} else if repo != "" {
		if err := validateHostRepoOutsideStateDir(repo, stateDir); err != nil {
			return BackupRestoreResult{}, err
		}
	}
	if repo == "" || strings.TrimSpace(opts.PasswordFile) == "" {
		return BackupRestoreResult{}, fmt.Errorf("repoPath (or remoteRepo) and passwordFile are required")
	}

	snapID := strings.TrimSpace(opts.SnapshotID)
	if snapID == "" {
		snapID = "latest"
	}

	if err := RecoverInterruptedRestore(stateDir); err != nil {
		return BackupRestoreResult{}, err
	}

	stageBase := fmt.Sprintf("%s.restore-staging.%d", stateDir, time.Now().UnixNano())
	next := filepath.Join(stageBase, "instance")
	if err := os.MkdirAll(next, 0o755); err != nil {
		return BackupRestoreResult{}, err
	}
	defer os.RemoveAll(stageBase)

	if _, err := runResticCmd(ctx, bins, "", repo, opts.PasswordFile, rcloneCfg, "restore", snapID, "--target", next); err != nil {
		return BackupRestoreResult{}, fmt.Errorf("restic restore %q failed: %w", snapID, err)
	}
	dbCount, err := finishStagedInstance(ctx, next, strings.TrimSpace(opts.PGRoot), bins.PGClientBin)
	if err != nil {
		return BackupRestoreResult{}, err
	}

	if err := PublishRestoredGeneration(stateDir, next); err != nil {
		return BackupRestoreResult{}, err
	}

	return BackupRestoreResult{
		SnapshotID:    snapID,
		StateDir:      stateDir,
		RestoredAt:    time.Now().UTC(),
		DatabaseCount: dbCount,
	}, nil
}

// PublishRestoredGeneration atomically activates nextInstanceDir at stateDir, keeping the prior
// state recoverable until publication commits (ADR-125 §5).
func PublishRestoredGeneration(stateDir, nextInstanceDir string) error {
	parent := filepath.Dir(stateDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	marker := filepath.Join(nextInstanceDir, ".restore-committed")
	if err := os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o644); err != nil {
		return err
	}
	// The staged PostgreSQL ran with fsync off, so flush everything before the
	// previous generation can be removed.
	syscall.Sync()
	prevDir := fmt.Sprintf("%s.prev.%d", stateDir, time.Now().UnixNano())
	hasPrev := false
	if _, err := os.Stat(stateDir); err == nil {
		if err := os.Rename(stateDir, prevDir); err != nil {
			return fmt.Errorf("archiving prior instance state before publish: %w", err)
		}
		hasPrev = true
	}
	if err := os.Rename(nextInstanceDir, stateDir); err != nil {
		if hasPrev {
			_ = os.Rename(prevDir, stateDir)
		}
		return fmt.Errorf("publishing restored generation: %w", err)
	}
	syncDir(parent)
	_ = os.Remove(filepath.Join(stateDir, ".restore-committed"))
	if hasPrev {
		_ = os.RemoveAll(prevDir)
	}
	return nil
}

// RecoverInterruptedRestore deterministically recovers if a prior PublishRestoredGeneration
// crashed mid-swap, and removes abandoned staging directories.
func RecoverInterruptedRestore(stateDir string) error {
	parent := filepath.Dir(stateDir)
	base := filepath.Base(stateDir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	var prevDirs []string
	for _, ent := range entries {
		name := ent.Name()
		if strings.HasPrefix(name, base+".restore-staging.") {
			_ = os.RemoveAll(filepath.Join(parent, name))
		}
		if strings.HasPrefix(name, base+".prev.") {
			prevDirs = append(prevDirs, filepath.Join(parent, name))
		}
	}
	sort.Strings(prevDirs)

	if _, err := os.Stat(stateDir); os.IsNotExist(err) && len(prevDirs) > 0 {
		latestPrev := prevDirs[len(prevDirs)-1]
		if err := os.Rename(latestPrev, stateDir); err != nil {
			return fmt.Errorf("recovering interrupted restore from %s: %w", latestPrev, err)
		}
		prevDirs = prevDirs[:len(prevDirs)-1]
	}
	for _, p := range prevDirs {
		_ = os.RemoveAll(p)
	}
	_ = os.Remove(filepath.Join(stateDir, ".restore-committed"))
	return nil
}

func syncDir(dir string) {
	f, err := os.Open(dir)
	if err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
}

// BackupSnapshots lists Restic snapshots from a local or remote repository.
func BackupSnapshots(ctx context.Context, repo, passwordFile, rcloneConfigPath string) ([]BackupSnapshotSummary, error) {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return nil, err
	}
	out, err := runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, "snapshots", "--json")
	if err != nil {
		return nil, err
	}
	var snaps []BackupSnapshotSummary
	if err := json.Unmarshal(out, &snaps); err != nil {
		return nil, fmt.Errorf("parsing restic snapshots JSON: %w", err)
	}
	return snaps, nil
}

// BackupCheck runs `restic check` (with optional `--read-data` for full packfile verification).
func BackupCheck(ctx context.Context, repo, passwordFile, rcloneConfigPath string, readData bool) error {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return err
	}
	args := []string{"check"}
	if readData {
		args = append(args, "--read-data")
	}
	_, err = runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, args...)
	return err
}

// BackupRotateKey replaces the key on the local and optional remote repositories. The
// new key is added everywhere before any old key is removed, and the local old key
// goes last, so a failure part-way leaves the old password working on both.
func BackupRotateKey(ctx context.Context, opts BackupRotateKeyOptions) error {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return err
	}
	type target struct{ repo, rclone string }
	targets := []target{{repo: opts.Repo}}
	if strings.TrimSpace(opts.RemoteRepo) != "" {
		targets = append([]target{{repo: opts.RemoteRepo, rclone: opts.RcloneConfigPath}}, targets...)
	}
	for _, t := range targets {
		if _, err := runResticCmd(ctx, bins, "", t.repo, opts.OldPasswordFile, t.rclone, "key", "add", "--new-password-file", opts.NewPasswordFile); err != nil {
			return fmt.Errorf("adding new restic key to %q: %w", t.repo, err)
		}
	}
	for _, t := range targets {
		if err := removeOtherResticKeys(ctx, bins, t.repo, opts.NewPasswordFile, t.rclone); err != nil {
			return err
		}
	}
	return nil
}

// removeOtherResticKeys removes every key except the one passwordFile opens.
func removeOtherResticKeys(ctx context.Context, bins BackupBinaries, repo, passwordFile, rcloneConfigPath string) error {
	out, err := runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, "key", "list", "--json")
	if err != nil {
		return fmt.Errorf("listing restic keys of %q: %w", repo, err)
	}
	var keys []struct {
		ID      string `json:"id"`
		Current bool   `json:"current"`
	}
	if err := json.Unmarshal(out, &keys); err != nil {
		return err
	}
	for _, k := range keys {
		if k.Current {
			continue
		}
		if _, err := runResticCmd(ctx, bins, "", repo, passwordFile, rcloneConfigPath, "key", "remove", k.ID); err != nil {
			return fmt.Errorf("removing old restic key %s from %q: %w", k.ID, repo, err)
		}
	}
	return nil
}

func (e *Emulator) handleBackupExport(w http.ResponseWriter, r *http.Request) {
	var opts BackupExportOptions
	if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	res, err := BackupExport(r.Context(), e, opts)
	if err != nil {
		http.Error(w, RedactSecrets(err.Error(), opts.PasswordFile, opts.RcloneConfigPath), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(res)
}
