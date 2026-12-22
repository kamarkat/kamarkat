package environment

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrBackupUnsupported is returned by environments that do not implement coordinated backup/restore.
var ErrBackupUnsupported = errors.New("backup/restore not supported by this environment")

// BackupExportOptions configures a coordinated backup export.
type BackupExportOptions struct {
	InstanceName     string   `json:"instanceName"`
	StateDir         string   `json:"stateDir,omitempty"`
	RepoPath         string   `json:"repoPath"`
	PasswordFile     string   `json:"passwordFile"`
	RemoteRepo       string   `json:"remoteRepo,omitempty"`
	RcloneConfigPath string   `json:"rcloneConfigPath,omitempty"`
	Tags             []string `json:"tags,omitempty"`
}

// BackupExportResult summarizes one committed backup generation.
type BackupExportResult struct {
	SnapshotID       string    `json:"snapshotId"`
	RemoteSnapshotID string    `json:"remoteSnapshotId,omitempty"`
	RepoPath         string    `json:"repoPath"`
	RemoteRepo       string    `json:"remoteRepo,omitempty"`
	CommittedAt      time.Time `json:"committedAt"`
	DatabaseCount    int       `json:"databaseCount"`
	DurablePaths     []string  `json:"durablePaths"`
}

// BackupRestoreOptions configures a staged, crash-safe restore.
type BackupRestoreOptions struct {
	InstanceName     string `json:"instanceName"`
	StateDir         string `json:"stateDir,omitempty"`
	RepoPath         string `json:"repoPath"`
	PasswordFile     string `json:"passwordFile"`
	SnapshotID       string `json:"snapshotId"`
	RemoteRepo       string `json:"remoteRepo,omitempty"`
	RcloneConfigPath string `json:"rcloneConfigPath,omitempty"`
	PGRoot           string `json:"pgRoot,omitempty"`
}

// BackupRestoreResult summarizes a staged, crash-safe restore.
type BackupRestoreResult struct {
	SnapshotID    string    `json:"snapshotId"`
	StateDir      string    `json:"stateDir"`
	RestoredAt    time.Time `json:"restoredAt"`
	DatabaseCount int       `json:"databaseCount"`
}

// BackupSnapshotSummary describes one committed backup snapshot.
type BackupSnapshotSummary struct {
	ID       string    `json:"id"`
	ShortID  string    `json:"short_id"`
	Time     time.Time `json:"time"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags,omitempty"`
	Paths    []string  `json:"paths,omitempty"`
}

// BackupCheckOptions configures repository integrity verification.
type BackupCheckOptions struct {
	Repo             string `json:"repo"`
	PasswordFile     string `json:"passwordFile"`
	RcloneConfigPath string `json:"rcloneConfigPath,omitempty"`
	ReadData         bool   `json:"readData"`
}

// BackupRotateKeyOptions configures backup encryption key rotation.
type BackupRotateKeyOptions struct {
	Repo             string `json:"repo"`
	RemoteRepo       string `json:"remoteRepo,omitempty"`
	OldPasswordFile  string `json:"oldPasswordFile"`
	NewPasswordFile  string `json:"newPasswordFile"`
	RcloneConfigPath string `json:"rcloneConfigPath,omitempty"`
}

// BackupProvider is the shared backup/restore contract exposed by every Environment.
// Implementations vary across targets (e.g. Restic + pg_dump + VersityGW for envtest/k3s,
// or Velero/CNPG for cloud), while consumers refer only to this interface.
type BackupProvider interface {
	Export(ctx context.Context, opts BackupExportOptions) (BackupExportResult, error)
	Restore(ctx context.Context, opts BackupRestoreOptions) (BackupRestoreResult, error)
	Snapshots(ctx context.Context, repo, passwordFile, rcloneConfigPath string) ([]BackupSnapshotSummary, error)
	Check(ctx context.Context, opts BackupCheckOptions) error
	RotateKey(ctx context.Context, opts BackupRotateKeyOptions) error
}

// UnsupportedBackupProvider is a fail-closed BackupProvider for targets without backup wiring.
type UnsupportedBackupProvider struct {
	Target Target
}

func (u UnsupportedBackupProvider) Export(context.Context, BackupExportOptions) (BackupExportResult, error) {
	return BackupExportResult{}, fmt.Errorf("%w: target=%s", ErrBackupUnsupported, u.Target)
}

func (u UnsupportedBackupProvider) Restore(context.Context, BackupRestoreOptions) (BackupRestoreResult, error) {
	return BackupRestoreResult{}, fmt.Errorf("%w: target=%s", ErrBackupUnsupported, u.Target)
}

func (u UnsupportedBackupProvider) Snapshots(context.Context, string, string, string) ([]BackupSnapshotSummary, error) {
	return nil, fmt.Errorf("%w: target=%s", ErrBackupUnsupported, u.Target)
}

func (u UnsupportedBackupProvider) Check(context.Context, BackupCheckOptions) error {
	return fmt.Errorf("%w: target=%s", ErrBackupUnsupported, u.Target)
}

func (u UnsupportedBackupProvider) RotateKey(context.Context, BackupRotateKeyOptions) error {
	return fmt.Errorf("%w: target=%s", ErrBackupUnsupported, u.Target)
}
