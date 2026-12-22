package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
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
	BackupExportOptions   = environment.BackupExportOptions
	BackupExportResult    = environment.BackupExportResult
	BackupRestoreOptions  = environment.BackupRestoreOptions
	BackupRestoreResult   = environment.BackupRestoreResult
	BackupSnapshotSummary = environment.BackupSnapshotSummary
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
	if err := BackupRotateKey(ctx, opts.Repo, opts.OldPasswordFile, opts.NewPasswordFile, ""); err != nil {
		return err
	}
	if strings.TrimSpace(opts.RemoteRepo) != "" {
		return BackupRotateKey(ctx, opts.RemoteRepo, opts.OldPasswordFile, opts.NewPasswordFile, opts.RcloneConfigPath)
	}
	return nil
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

// durableStateSubpaths lists the exact <stateDir> paths captured per ADR-125 §3.
// Regeneratable paths (s3/secrets, pki, kubeconfig, k3s-kagent-secrets, state/openfga.token,
// state/ports.json, state/modes.json, instance.json) and ephemeral paths (postgres, logs,
// snapshots, oci, etcd) are intentionally excluded.
var durableStateJSONFiles = []string{
	"openfga.json",
	"lakehouse-openfga.json",
	"gateway.json",
	"modelsets.json",
}

// StageDurableState copies only the ADR-125 §3 durable state from stateDir into dstInstanceDir.
func StageDurableState(stateDir, dstInstanceDir string) ([]string, error) {
	var captured []string

	// 1. VersityGW durable directories (exclude s3/secrets).
	for _, sub := range []string{"data", "sidecar", "versions"} {
		src := filepath.Join(stateDir, "s3", sub)
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			dst := filepath.Join(dstInstanceDir, "s3", sub)
			if err := copyDir(src, dst); err != nil {
				return nil, fmt.Errorf("copying s3/%s: %w", sub, err)
			}
			captured = append(captured, filepath.Join("s3", sub))
		}
	}

	// 2. Durable runtime state JSONs under <stateDir>/state/.
	for _, name := range durableStateJSONFiles {
		src := filepath.Join(stateDir, "state", name)
		if st, err := os.Stat(src); err == nil && !st.IsDir() {
			dst := filepath.Join(dstInstanceDir, "state", name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, err
			}
			if err := copySingleFile(src, dst); err != nil {
				return nil, fmt.Errorf("copying state/%s: %w", name, err)
			}
			captured = append(captured, filepath.Join("state", name))
		}
	}

	// 3. Workspaces and GitHub stand-in repositories.
	for _, dirName := range []string{"workspaces", "github"} {
		src := filepath.Join(stateDir, dirName)
		if st, err := os.Stat(src); err == nil && st.IsDir() {
			dst := filepath.Join(dstInstanceDir, dirName)
			if err := copyDir(src, dst); err != nil {
				return nil, fmt.Errorf("copying %s: %w", dirName, err)
			}
			captured = append(captured, dirName)
		}
	}

	return captured, nil
}

func copySingleFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, st.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// DumpPostgresLogical captures globals, dynamic non-template DBs, and pg-inventory.json (ADR-125 §2).
func DumpPostgresLogical(ctx context.Context, pgRoot, adminURL, outDir string) (PGInventory, error) {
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
	srvVerNum, _ := strconv.Atoi(strings.TrimSpace(srvVerNumStr))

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
	tsRows.Close()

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
	dbRows.Close()

	// Dump globals once.
	globalsPath := filepath.Join(outDir, "globals.sql")
	pgDumpAll := filepath.Join(pgRoot, "bin", "pg_dumpall")
	if out, err := exec.CommandContext(ctx, pgDumpAll, "--globals-only", "--dbname", adminURL, "-f", globalsPath).CombinedOutput(); err != nil {
		return PGInventory{}, fmt.Errorf("pg_dumpall --globals-only failed (%w): %s", err, RedactSecrets(string(out), adminURL))
	}

	pgDump := filepath.Join(pgRoot, "bin", "pg_dump")
	for i := range dbs {
		dbCfg, err := pgx.ParseConfig(adminURL)
		if err != nil {
			return PGInventory{}, err
		}
		dbURL := fmt.Sprintf("postgres://%s@%s:%d/%s?sslmode=disable", dbCfg.User, dbCfg.Host, dbCfg.Port, dbs[i].Name)
		dbConn, err := pgx.Connect(ctx, dbURL)
		if err != nil {
			return PGInventory{}, fmt.Errorf("connecting to database %q for extension inventory: %w", dbs[i].Name, err)
		}
		extRows, eErr := dbConn.Query(ctx, `SELECT extname, extversion FROM pg_catalog.pg_extension WHERE extname <> 'plpgsql' ORDER BY extname`)
		if eErr != nil {
			_ = dbConn.Close(ctx)
			return PGInventory{}, fmt.Errorf("querying extensions in %q: %w", dbs[i].Name, eErr)
		}
		for extRows.Next() {
			var ext PGExtensionInfo
			if err := extRows.Scan(&ext.Name, &ext.Version); err != nil {
				extRows.Close()
				_ = dbConn.Close(ctx)
				return PGInventory{}, err
			}
			dbs[i].Extensions = append(dbs[i].Extensions, ext)
		}
		extRows.Close()
		_ = dbConn.Close(ctx)

		dumpRel := filepath.Join("dbs", dbs[i].Name+".dump")
		dumpAbs := filepath.Join(outDir, dumpRel)
		if out, err := exec.CommandContext(ctx, pgDump, "-Fc", "-f", dumpAbs, dbURL).CombinedOutput(); err != nil {
			return PGInventory{}, fmt.Errorf("pg_dump %q failed (%w): %s", dbs[i].Name, err, RedactSecrets(string(out), dbURL))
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
	targetVerNum, _ := strconv.Atoi(strings.TrimSpace(targetVerNumStr))
	if inv.ServerVersionNum > 0 && targetVerNum/10000 < inv.ServerVersionNum/10000 {
		return fmt.Errorf("target PostgreSQL major version (%d) is older than backup (%d / %s)", targetVerNum/10000, inv.ServerVersionNum/10000, inv.ServerVersion)
	}

	avail := map[string]bool{}
	rows, err := conn.Query(ctx, `SELECT name FROM pg_catalog.pg_available_extensions`)
	if err != nil {
		return fmt.Errorf("querying pg_available_extensions: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil {
			avail[name] = true
		}
	}
	rows.Close()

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
func RestorePostgresLogical(ctx context.Context, pgRoot, stagePGDir string, port int, captureDir string) (PGInventory, error) {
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
	initCmd.Env = append(os.Environ(), "LC_ALL=C")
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

	psqlBin := filepath.Join(pgRoot, "bin", "psql")
	globalsPath := filepath.Join(captureDir, inv.GlobalsFile)
	if out, err := exec.CommandContext(ctx, psqlBin, "-v", "ON_ERROR_STOP=0", "--dbname", sup.AdminURL, "-f", globalsPath).CombinedOutput(); err != nil {
		return PGInventory{}, fmt.Errorf("restoring globals.sql failed (%w): %s", err, RedactSecrets(string(out), sup.AdminURL))
	}

	pgRestoreBin := filepath.Join(pgRoot, "bin", "pg_restore")
	for _, db := range inv.Databases {
		if db.Name == "postgres" {
			continue
		}
		dumpAbs := filepath.Join(captureDir, db.DumpFile)
		if out, err := exec.CommandContext(ctx, pgRestoreBin, "--create", "--clean", "--if-exists", "--dbname", sup.AdminURL, dumpAbs).CombinedOutput(); err != nil {
			return PGInventory{}, fmt.Errorf("pg_restore %q failed (%w): %s", db.Name, err, RedactSecrets(string(out), sup.AdminURL))
		}
	}

	return inv, nil
}

// quiesceWriters holds lifecycleMu and snapMu while stopping active workload pods during local capture (ADR-125 §1).
func (e *Emulator) quiesceWriters() (resume func()) {
	if e == nil {
		return func() {}
	}
	e.lifecycleMu.Lock()
	e.snapMu.Lock()
	if e.PodRunner != nil {
		e.PodRunner.StopAll()
	}
	return func() {
		e.snapMu.Unlock()
		e.lifecycleMu.Unlock()
	}
}

func runResticCmd(ctx context.Context, bins BackupBinaries, repo, passwordFile, rcloneConfigPath string, args ...string) ([]byte, error) {
	allArgs := append([]string{"-r", repo, "--password-file", passwordFile}, args...)
	cmd := exec.CommandContext(ctx, bins.Restic, allArgs...)
	env := os.Environ()
	if bins.Rclone != "" {
		rcloneDir := filepath.Dir(bins.Rclone)
		env = append(env, "PATH="+rcloneDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if strings.TrimSpace(rcloneConfigPath) != "" {
		env = append(env, "RCLONE_CONFIG="+rcloneConfigPath)
	}
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	if err != nil {
		return buf.Bytes(), fmt.Errorf("%w: %s", err, RedactSecrets(strings.TrimSpace(buf.String()), passwordFile, rcloneConfigPath))
	}
	return buf.Bytes(), nil
}

func ensureResticRepoInitialized(ctx context.Context, bins BackupBinaries, repo, passwordFile, rcloneConfigPath string) error {
	if _, err := runResticCmd(ctx, bins, repo, passwordFile, rcloneConfigPath, "snapshots", "--json"); err == nil {
		return nil
	}
	if _, err := runResticCmd(ctx, bins, repo, passwordFile, rcloneConfigPath, "init"); err != nil {
		return fmt.Errorf("initializing restic repo %q: %w", repo, err)
	}
	return nil
}

// BackupExport captures one coordinated application recovery point into the host-managed local Restic repo,
// releases the quiescence barrier immediately, and optionally copies the snapshot via `restic copy`.
func BackupExport(ctx context.Context, e *Emulator, opts BackupExportOptions) (BackupExportResult, error) {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return BackupExportResult{}, err
	}
	stateDir := strings.TrimSpace(opts.StateDir)
	if stateDir == "" && e != nil {
		stateDir = e.stateDir
	}
	if stateDir == "" {
		stateDir, err = resolveInstanceStateDir(opts.InstanceName)
		if err != nil {
			return BackupExportResult{}, err
		}
	}
	if err := validateHostRepoOutsideStateDir(opts.RepoPath, stateDir); err != nil {
		return BackupExportResult{}, err
	}
	if strings.TrimSpace(opts.PasswordFile) == "" {
		return BackupExportResult{}, fmt.Errorf("passwordFile is required")
	}

	stageCapture, err := os.MkdirTemp("", "kakt-backup-capture-*")
	if err != nil {
		return BackupExportResult{}, err
	}
	defer os.RemoveAll(stageCapture)

	var inv PGInventory
	var durablePaths []string
	var snapID string

	// Quiesce writers -> flush runtime state -> PG logical dump + durable filesystem stage -> local restic commit -> resume writers.
	func() {
		resume := e.quiesceWriters()
		defer resume()

		if e != nil {
			if pErr := e.persistRuntimeState(ctx); pErr != nil {
				err = fmt.Errorf("flushing runtime state: %w", pErr)
				return
			}
			if e.Postgres != nil && e.Postgres.Managed {
				inv, err = DumpPostgresLogical(ctx, e.Postgres.pgRoot, e.Postgres.AdminURL, filepath.Join(stageCapture, "pg"))
				if err != nil {
					return
				}
			}
		}

		durablePaths, err = StageDurableState(stateDir, filepath.Join(stageCapture, "fs"))
		if err != nil {
			return
		}

		if err = ensureResticRepoInitialized(ctx, bins, opts.RepoPath, opts.PasswordFile, ""); err != nil {
			return
		}

		backupArgs := []string{"backup", "--json", stageCapture}
		for _, tag := range opts.Tags {
			if t := strings.TrimSpace(tag); t != "" {
				backupArgs = append(backupArgs, "--tag", t)
			}
		}
		out, bErr := runResticCmd(ctx, bins, opts.RepoPath, opts.PasswordFile, "", backupArgs...)
		if bErr != nil {
			err = fmt.Errorf("restic backup failed: %w", bErr)
			return
		}
		snapID = parseResticSummarySnapshotID(out)
	}()

	if err != nil {
		return BackupExportResult{}, err
	}

	res := BackupExportResult{
		SnapshotID:    snapID,
		RepoPath:      opts.RepoPath,
		RemoteRepo:    opts.RemoteRepo,
		CommittedAt:   time.Now().UTC(),
		DatabaseCount: len(inv.Databases),
		DurablePaths:  durablePaths,
	}

	// Phase 2: Remote transfer after quiescence barrier is released (ADR-125 §4).
	if strings.TrimSpace(opts.RemoteRepo) != "" {
		if err := ensureResticRepoInitialized(ctx, bins, opts.RemoteRepo, opts.PasswordFile, opts.RcloneConfigPath); err != nil {
			return res, err
		}
		copyArgs := []string{
			"copy",
			"--from-repo", opts.RepoPath,
			"--from-password-file", opts.PasswordFile,
		}
		if snapID != "" {
			copyArgs = append(copyArgs, snapID)
		}
		if _, err := runResticCmd(ctx, bins, opts.RemoteRepo, opts.PasswordFile, opts.RcloneConfigPath, copyArgs...); err != nil {
			return res, fmt.Errorf("restic copy failed: %w", err)
		}
		res.RemoteSnapshotID = snapID
	}

	return res, nil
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
	restoreTarget := filepath.Join(stageBase, "restored")
	nextInstanceDir := filepath.Join(stageBase, "instance")
	if err := os.MkdirAll(restoreTarget, 0o755); err != nil {
		return BackupRestoreResult{}, err
	}
	if err := os.MkdirAll(nextInstanceDir, 0o755); err != nil {
		return BackupRestoreResult{}, err
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageBase)
		}
	}()

	if _, err := runResticCmd(ctx, bins, repo, opts.PasswordFile, rcloneCfg, "restore", snapID, "--target", restoreTarget); err != nil {
		return BackupRestoreResult{}, fmt.Errorf("restic restore %q failed: %w", snapID, err)
	}

	// Locate extracted capture root (restic preserves absolute path hierarchy inside target).
	captureRoot, err := findRestoredCaptureRoot(restoreTarget)
	if err != nil {
		return BackupRestoreResult{}, err
	}

	// Restore filesystem durable state (excluding s3/secrets so StartS3 regenerates fresh keys).
	fsSrc := filepath.Join(captureRoot, "fs")
	if st, sErr := os.Stat(fsSrc); sErr == nil && st.IsDir() {
		if err := copyDir(fsSrc, nextInstanceDir); err != nil {
			return BackupRestoreResult{}, fmt.Errorf("staging restored durable state: %w", err)
		}
	}
	_ = os.RemoveAll(filepath.Join(nextInstanceDir, "s3", "secrets"))

	// Restore PostgreSQL logically if pg capture exists.
	var dbCount int
	pgCaptureDir := filepath.Join(captureRoot, "pg")
	if _, pErr := os.Stat(filepath.Join(pgCaptureDir, "pg-inventory.json")); pErr == nil {
		pgRoot := strings.TrimSpace(opts.PGRoot)
		if pgRoot == "" {
			resolved, rErr := ResolveCachedPostgresDir(Config{})
			if rErr != nil {
				return BackupRestoreResult{}, fmt.Errorf("resolving postgres binaries for restore: %w", rErr)
			}
			pgRoot = resolved
		}
		port, pErr := allocFreePort()
		if pErr != nil {
			return BackupRestoreResult{}, pErr
		}
		inv, rErr := RestorePostgresLogical(ctx, pgRoot, filepath.Join(nextInstanceDir, "postgres"), port, pgCaptureDir)
		if rErr != nil {
			return BackupRestoreResult{}, rErr
		}
		dbCount = len(inv.Databases)
	}

	if err := PublishRestoredGeneration(stateDir, nextInstanceDir); err != nil {
		return BackupRestoreResult{}, err
	}
	cleanupStage = false
	_ = os.RemoveAll(stageBase)

	return BackupRestoreResult{
		SnapshotID:    snapID,
		StateDir:      stateDir,
		RestoredAt:    time.Now().UTC(),
		DatabaseCount: dbCount,
	}, nil
}

func findRestoredCaptureRoot(restoreTarget string) (string, error) {
	var found string
	_ = filepath.WalkDir(restoreTarget, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if _, statErr := os.Stat(filepath.Join(path, "fs")); statErr == nil {
			found = path
			return filepath.SkipAll
		}
		if _, statErr := os.Stat(filepath.Join(path, "pg", "pg-inventory.json")); statErr == nil {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", fmt.Errorf("restored snapshot in %s does not contain expected pg/ or fs/ capture directories", restoreTarget)
	}
	return found, nil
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
	out, err := runResticCmd(ctx, bins, repo, passwordFile, rcloneConfigPath, "snapshots", "--json")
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
	_, err = runResticCmd(ctx, bins, repo, passwordFile, rcloneConfigPath, args...)
	return err
}

// BackupRotateKey adds newPasswordFile and removes the previous key on the given repository.
func BackupRotateKey(ctx context.Context, repo, oldPasswordFile, newPasswordFile, rcloneConfigPath string) error {
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return err
	}
	if _, err := runResticCmd(ctx, bins, repo, oldPasswordFile, rcloneConfigPath, "key", "add", "--new-password-file", newPasswordFile); err != nil {
		return fmt.Errorf("adding new restic key: %w", err)
	}
	out, err := runResticCmd(ctx, bins, repo, newPasswordFile, rcloneConfigPath, "key", "list", "--json")
	if err != nil {
		return fmt.Errorf("listing restic keys after add: %w", err)
	}
	var keys []struct {
		ID      string `json:"id"`
		Current bool   `json:"current"`
	}
	if err := json.Unmarshal(out, &keys); err != nil {
		return err
	}
	for _, k := range keys {
		if !k.Current && k.ID != "" {
			if _, rErr := runResticCmd(ctx, bins, repo, newPasswordFile, rcloneConfigPath, "key", "remove", k.ID); rErr != nil {
				return fmt.Errorf("removing old restic key %s: %w", k.ID, rErr)
			}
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
