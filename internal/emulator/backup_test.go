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
		if len(arts) != 2 {
			t.Fatalf("expected 2 backup artifacts for %s/%s, got %d", tc.goos, tc.goarch, len(arts))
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

func TestStageDurableStateExcludesSecretsAndEphemeral(t *testing.T) {
	stateDir := t.TempDir()
	mustWrite := func(rel, content string) {
		p := filepath.Join(stateDir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Durable paths (must be captured)
	mustWrite("s3/data/bucket1/obj.txt", "object-data")
	mustWrite("s3/sidecar/bucket1/meta.json", "{}")
	mustWrite("s3/versions/bucket1/v1", "version-data")
	mustWrite("state/openfga.json", `{"tuples":[]}`)
	mustWrite("state/gateway.json", `{"routes":[]}`)
	mustWrite("workspaces/ns/app/ws1/file.txt", "ws-data")
	mustWrite("github/org/repo.git/HEAD", "ref: refs/heads/main")

	// Regeneratable & ephemeral paths (must be excluded)
	mustWrite("s3/secrets/access-key", "kakt-secret")
	mustWrite("s3/secrets/secret-key", "super-secret")
	mustWrite("pki/ca.key", "private-key")
	mustWrite("kubeconfig", "kubeconfig-data")
	mustWrite("state/openfga.token", "token")
	mustWrite("state/ports.json", "{}")
	mustWrite("logs/app.log", "log-line")
	mustWrite("postgres/data/PG_VERSION", "18")

	dst := filepath.Join(t.TempDir(), "staged")
	captured, err := StageDurableState(stateDir, dst)
	if err != nil {
		t.Fatalf("StageDurableState failed: %v", err)
	}
	if len(captured) == 0 {
		t.Fatalf("expected captured durable paths")
	}

	for _, mustExist := range []string{
		"s3/data/bucket1/obj.txt",
		"s3/sidecar/bucket1/meta.json",
		"s3/versions/bucket1/v1",
		"state/openfga.json",
		"state/gateway.json",
		"workspaces/ns/app/ws1/file.txt",
		"github/org/repo.git/HEAD",
	} {
		if _, err := os.Stat(filepath.Join(dst, mustExist)); err != nil {
			t.Fatalf("expected durable file %s to be staged: %v", mustExist, err)
		}
	}

	for _, mustExclude := range []string{
		"s3/secrets/access-key",
		"s3/secrets/secret-key",
		"pki/ca.key",
		"kubeconfig",
		"state/openfga.token",
		"state/ports.json",
		"logs/app.log",
		"postgres/data/PG_VERSION",
	} {
		if _, err := os.Stat(filepath.Join(dst, mustExclude)); !os.IsNotExist(err) {
			t.Fatalf("expected excluded path %s NOT to be staged", mustExclude)
		}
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
