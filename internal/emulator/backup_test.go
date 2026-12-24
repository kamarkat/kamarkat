package emulator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPinnedBackupArtifactsAllPlatforms(t *testing.T) {
	for _, tc := range []struct{ goos, goarch string }{
		{"darwin", "arm64"},
		{"darwin", "amd64"},
		{"linux", "arm64"},
		{"linux", "amd64"},
	} {
		arts, err := PinnedBackupArtifacts(tc.goos, tc.goarch)
		if err != nil {
			t.Fatalf("PinnedBackupArtifacts(%s, %s) failed: %v", tc.goos, tc.goarch, err)
		}
		if len(arts) != 3 {
			t.Fatalf("expected 3 backup artifacts for %s/%s, got %d", tc.goos, tc.goarch, len(arts))
		}
		for _, a := range arts {
			if len(a.SHA256) != 64 {
				t.Fatalf("invalid sha256 length for %s on %s/%s: %q", a.ID, tc.goos, tc.goarch, a.SHA256)
			}
			if strings.Contains(a.Version, "-dev") {
				t.Fatalf("ADR-125 §4 forbids -dev restic/rclone versions: %s", a.Version)
			}
		}
	}
}

func TestValidateHostRepoOutsideStateDir(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "emu-state")
	if err := validateHostRepoOutsideStateDir(filepath.Join(stateDir, "backup-repo"), stateDir); err == nil {
		t.Fatalf("expected error when local restic repo is inside stateDir")
	}
	if err := validateHostRepoOutsideStateDir(filepath.Join(filepath.Dir(stateDir), "host-backup-repo"), stateDir); err != nil {
		t.Fatalf("expected repo outside stateDir to succeed, got: %v", err)
	}
}

func TestPublishAndRecoverInterruptedRestore(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "waypoint")
	if err := os.MkdirAll(filepath.Join(stateDir, "s3", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "s3", "data", "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	nextDir := filepath.Join(root, "waypoint.restore-staging.1", "instance")
	if err := os.MkdirAll(filepath.Join(nextDir, "s3", "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nextDir, "s3", "data", "new.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := PublishRestoredGeneration(stateDir, nextDir); err != nil {
		t.Fatalf("PublishRestoredGeneration failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "s3", "data", "new.txt")); err != nil {
		t.Fatalf("expected new.txt in published stateDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "s3", "data", "old.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected old.txt to be replaced")
	}

	// Simulate crash mid-publish where stateDir was moved to .prev.* and new generation wasn't renamed yet.
	prevDir := stateDir + ".prev.999"
	if err := os.Rename(stateDir, prevDir); err != nil {
		t.Fatal(err)
	}
	abandonedStaging := stateDir + ".restore-staging.999"
	if err := os.MkdirAll(abandonedStaging, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RecoverInterruptedRestore(stateDir); err != nil {
		t.Fatalf("RecoverInterruptedRestore failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "s3", "data", "new.txt")); err != nil {
		t.Fatalf("expected stateDir recovered from .prev: %v", err)
	}
	if _, err := os.Stat(abandonedStaging); !os.IsNotExist(err) {
		t.Fatalf("expected abandoned staging dir cleaned up")
	}
}
