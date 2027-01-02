package emulator

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The Local VM's backup (ADR-125 §4a). The guest streams one archive to the host, and
// Restic runs on the host: the recovery secret, the repository and the cloud
// credentials never enter the VM.
const (
	vmArchiveName      = "waypoint-vm.tar"
	backupStreamPath   = "/__emu/backup/stream"
	k3sServiceUnit     = "k3s.service"
	k3sDataSubdir      = "k3s"
	emuDataSubdir      = "emu-data"
	vmRestoreSubdir    = "restore"
	vmRestoreCommitted = "COMMITTED"
)

// K3sNodePasswordPath is where k3s keeps the password its node registers with.
const K3sNodePasswordPath = "/etc/rancher/node/password"

// k3sDurableStatePaths are durable only on substrate: k3s: Secrets in the captured
// cluster datastore carry these same credentials, so the two are kept together.
var k3sDurableStatePaths = []string{"s3/secrets", "k3s-kagent-secrets"}

// captureK3sDatastore copies the k3s datastore, its token and the node's password
// while k3s is suspended. The copy equals what a killed k3s leaves on disk, which
// SQLite recovers from.
func captureK3sDatastore(ctx context.Context, k3sDir, dst string) (err error) {
	out, err := exec.CommandContext(ctx, "systemctl", "show", "--property=MainPID", "--value", k3sServiceUnit).Output()
	if err != nil {
		return fmt.Errorf("finding k3s: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("k3s is not running (MainPID %q)", strings.TrimSpace(string(out)))
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		return fmt.Errorf("suspending k3s: %w", err)
	}
	defer func() { err = errors.Join(err, syscall.Kill(pid, syscall.SIGCONT)) }()
	if err := copyDir(filepath.Join(k3sDir, "server", "db"), filepath.Join(dst, "db")); err != nil {
		return fmt.Errorf("copying the k3s datastore: %w", err)
	}
	for src, name := range map[string]string{filepath.Join(k3sDir, "server", "token"): "token", K3sNodePasswordPath: "node-password"} {
		raw, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dst, name), raw, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writeStateArchive writes the paths under root, minus durableStateExcludes, as a tar.
func writeStateArchive(w io.Writer, root string, paths []string) error {
	tw := tar.NewWriter(w)
	for _, top := range paths {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			for _, ex := range durableStateExcludes {
				if ok, err := filepath.Match(ex, rel); err != nil {
					return err
				} else if ok && d.IsDir() {
					return filepath.SkipDir
				} else if ok {
					return nil
				}
			}
			if dir := filepath.Dir(path); filepath.Base(path) != cacheTag {
				if head, err := os.ReadFile(filepath.Join(dir, cacheTag)); err == nil && strings.HasPrefix(string(head), cacheTagSignature) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			link := ""
			if info.Mode()&fs.ModeSymlink != 0 {
				if link, err = os.Readlink(path); err != nil {
					return err
				}
			} else if !info.IsDir() && !info.Mode().IsRegular() {
				return nil // sockets and the like hold no state
			}
			hdr, err := tar.FileInfoHeader(info, link)
			if err != nil {
				return err
			}
			hdr.Name = rel
			hdr.Uname, hdr.Gname = "", "" // ids are what the guest restores
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.Copy(tw, f); err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return tw.Close()
}

// handleBackupStream answers with a tar of the captured state. The connection is
// aborted when the archive fails part-way, so a reader never takes it for complete.
func (e *Emulator) handleBackupStream(w http.ResponseWriter, r *http.Request) {
	clientBin, err := ResolveCachedPGClient()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	started := false
	_, err = e.withCapture(r.Context(), clientBin, func(paths []string) error {
		started = true
		return writeStateArchive(w, e.stateDir, paths)
	})
	if err == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "backup stream failed: %v\n", err)
	if started {
		panic(http.ErrAbortHandler)
	}
	http.Error(w, err.Error(), http.StatusInternalServerError)
}

// GuestBackup writes the running guest emulator's backup archive to w.
func GuestBackup(ctx context.Context, dataDir string, w io.Writer) error {
	port := loadPersistedPorts(filepath.Join(dataDir, emuDataSubdir)).Control
	if port == 0 {
		return fmt.Errorf("the guest emulator has not started")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", port, backupStreamPath), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("reaching the guest emulator: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return fmt.Errorf("capturing: %s", strings.TrimSpace(string(msg)))
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return fmt.Errorf("the backup stream broke: %w", err)
	}
	return nil
}

// GuestRestoreStage unpacks an archive beside the live state and rebuilds PostgreSQL
// from it. Nothing the guest runs on is touched.
func GuestRestoreStage(ctx context.Context, dataDir string, archive io.Reader) error {
	dir := filepath.Join(dataDir, vmRestoreSubdir)
	if _, err := os.Stat(filepath.Join(dir, vmRestoreCommitted)); err == nil {
		return fmt.Errorf("a committed restore is waiting for the VM to restart")
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	next := filepath.Join(dir, emuDataSubdir)
	if err := os.MkdirAll(next, 0o755); err != nil {
		return err
	}
	untar := exec.CommandContext(ctx, "tar", "--extract", "--file=-", "--numeric-owner", "--preserve-permissions", "--directory", next)
	untar.Stdin = archive
	if out, err := untar.CombinedOutput(); err != nil {
		return fmt.Errorf("unpacking the backup: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := os.Rename(filepath.Join(next, backupCaptureDir, k3sDataSubdir), filepath.Join(dir, k3sDataSubdir)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("staging the k3s datastore: %w", err)
	}
	clientBin, err := ResolveCachedPGClient()
	if err != nil {
		return err
	}
	if _, err := finishStagedInstance(ctx, next, "", clientBin); err != nil {
		return err
	}
	syscall.Sync()
	return nil
}

// GuestRestoreCommit marks the staged state to replace the live state at the next boot.
func GuestRestoreCommit(dataDir string) error {
	dir := filepath.Join(dataDir, vmRestoreSubdir)
	if _, err := os.Stat(filepath.Join(dir, emuDataSubdir)); err != nil {
		return fmt.Errorf("no staged restore: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, vmRestoreCommitted), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		return err
	}
	syscall.Sync()
	return nil
}

// GuestRestoreApply swaps a committed restore in. It runs before k3s starts, on every
// boot, and picks up where an interrupted run stopped. The replaced state stays in
// restore/previous until GuestRestoreFinish.
func GuestRestoreApply(dataDir, nodePasswordPath string) error {
	dir := filepath.Join(dataDir, vmRestoreSubdir)
	marker := filepath.Join(dir, vmRestoreCommitted)
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	previous := filepath.Join(dir, "previous")
	if err := os.MkdirAll(previous, 0o700); err != nil {
		return err
	}
	// Each swap moves the live state aside once, then the staged state in.
	swap := func(staged, live, aside string) error {
		if _, err := os.Stat(staged); os.IsNotExist(err) {
			return nil // done by an earlier run
		} else if err != nil {
			return err
		}
		if _, err := os.Stat(aside); os.IsNotExist(err) {
			if err := os.Rename(live, aside); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
		return os.Rename(staged, live)
	}
	if err := swap(filepath.Join(dir, emuDataSubdir), filepath.Join(dataDir, emuDataSubdir), filepath.Join(previous, emuDataSubdir)); err != nil {
		return fmt.Errorf("swapping in the emulator state: %w", err)
	}

	if err := applyK3sDatastore(dataDir, dir, previous, nodePasswordPath, swap); err != nil {
		return err
	}
	syscall.Sync()
	return os.Remove(marker)
}

func applyK3sDatastore(dataDir, dir, previous, nodePasswordPath string, swap func(staged, live, aside string) error) error {
	server := filepath.Join(dataDir, k3sDataSubdir, "server")
	if err := swap(filepath.Join(dir, k3sDataSubdir), server, filepath.Join(previous, "k3s-server")); err != nil {
		return fmt.Errorf("swapping in the k3s datastore: %w", err)
	}
	// The kubelet's certificates belong to the replaced cluster; k3s reissues them from
	// the restored datastore. The node's password must match the one stored there.
	password, err := os.ReadFile(filepath.Join(server, "node-password"))
	if os.IsNotExist(err) {
		return nil // no k3s here
	}
	if err != nil {
		return err
	}
	if err := os.WriteFile(nodePasswordPath, password, 0o600); err != nil {
		return err
	}
	for _, pattern := range []string{"*.crt", "*.key", "*.kubeconfig"} {
		files, err := filepath.Glob(filepath.Join(dataDir, k3sDataSubdir, "agent", pattern))
		if err != nil {
			return err
		}
		for _, f := range files {
			if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// GuestRestoreFinish deletes the state a verified restore replaced.
func GuestRestoreFinish(dataDir string) error {
	return os.RemoveAll(filepath.Join(dataDir, vmRestoreSubdir))
}

// BackupExportStream stores what guestBackup, a command, writes to stdout as one
// snapshot, then copies it to the remote when one is given. Restic discards the
// snapshot when the command fails. committed runs once the local snapshot is committed.
func BackupExportStream(ctx context.Context, opts BackupExportOptions, guestBackup []string, committed func()) (BackupExportResult, error) {
	if strings.TrimSpace(opts.RepoPath) == "" || strings.TrimSpace(opts.PasswordFile) == "" {
		return BackupExportResult{}, fmt.Errorf("repoPath and passwordFile are required")
	}
	if err := absolutePaths(&opts.RepoPath, &opts.PasswordFile, &opts.RcloneConfigPath); err != nil {
		return BackupExportResult{}, err
	}
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return BackupExportResult{}, err
	}
	if err := ensureResticRepoInitialized(ctx, bins, opts.RepoPath, opts.PasswordFile, ""); err != nil {
		return BackupExportResult{}, err
	}
	args := []string{"backup", "--json", "--stdin-filename", vmArchiveName}
	for _, tag := range opts.Tags {
		if t := strings.TrimSpace(tag); t != "" {
			args = append(args, "--tag", t)
		}
	}
	args = append(append(args, "--stdin-from-command", "--"), guestBackup...)
	out, err := runResticCmd(ctx, bins, "", opts.RepoPath, opts.PasswordFile, "", args...)
	if err != nil {
		return BackupExportResult{}, fmt.Errorf("backing up the VM: %w", err)
	}
	res := BackupExportResult{SnapshotID: parseResticSummarySnapshotID(out), RepoPath: opts.RepoPath, CommittedAt: time.Now().UTC(), DurablePaths: []string{vmArchiveName}}
	if res.SnapshotID == "" {
		return BackupExportResult{}, fmt.Errorf("restic backup reported no snapshot id")
	}
	committed()
	if strings.TrimSpace(opts.RemoteRepo) != "" {
		res.RemoteRepo = opts.RemoteRepo
		if res.RemoteSnapshotID, err = copySnapshotToRemote(ctx, bins, opts, res.SnapshotID); err != nil {
			return res, fmt.Errorf("local snapshot %s is committed, but the remote copy failed: %w", res.SnapshotID, err)
		}
	}
	return res, nil
}

// BackupRestoreStream feeds a snapshot's archive to guestStage, a command, on stdin.
// Both sides must succeed before the caller may commit the staged state.
func BackupRestoreStream(ctx context.Context, opts BackupRestoreOptions, guestStage []string) error {
	if err := absolutePaths(&opts.RepoPath, &opts.PasswordFile, &opts.RcloneConfigPath); err != nil {
		return err
	}
	repo, rcloneCfg := opts.RepoPath, ""
	if repo == "" {
		repo, rcloneCfg = opts.RemoteRepo, opts.RcloneConfigPath
	}
	if repo == "" || opts.PasswordFile == "" {
		return fmt.Errorf("repoPath (or remoteRepo) and passwordFile are required")
	}
	bins, err := ResolveCachedBackupTools()
	if err != nil {
		return err
	}
	snap := opts.SnapshotID
	if snap == "" {
		snap = "latest"
	}
	// Refuse a wrong secret, an unknown snapshot or another kind of backup up front.
	listed, err := runResticCmd(ctx, bins, "", repo, opts.PasswordFile, rcloneCfg, "ls", "--json", snap, "/"+vmArchiveName)
	if err != nil {
		return err
	}
	if !strings.Contains(string(listed), `"path":"/`+vmArchiveName+`"`) {
		return fmt.Errorf("snapshot %s is not a Local VM backup", snap)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	dump := resticCommand(ctx, bins, repo, opts.PasswordFile, rcloneCfg, "dump", snap, "/"+vmArchiveName)
	stage := exec.CommandContext(ctx, guestStage[0], guestStage[1:]...)
	var dumpErr, stageOut strings.Builder
	dump.Stderr, stage.Stdout, stage.Stderr = &dumpErr, &stageOut, &stageOut
	if stage.Stdin, err = dump.StdoutPipe(); err != nil {
		return err
	}
	if err := dump.Start(); err != nil {
		return err
	}
	stageFailed := stage.Run()
	if stageFailed != nil {
		cancel()
	}
	dumpFailed := dump.Wait()
	if stageFailed != nil {
		return fmt.Errorf("staging the restore in the VM: %w: %s", stageFailed, strings.TrimSpace(stageOut.String()))
	}
	if dumpFailed != nil {
		return fmt.Errorf("reading snapshot %s: %w: %s", snap, dumpFailed, RedactSecrets(strings.TrimSpace(dumpErr.String()), opts.PasswordFile, rcloneCfg))
	}
	return nil
}
