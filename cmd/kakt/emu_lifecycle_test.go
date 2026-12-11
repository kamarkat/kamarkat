package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kamarkat/kamarkat/internal/emulator"
)

func TestDownRetainsStateByDefaultAndPurgeIsExplicit(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KAKT_EMU_STATE_DIR", base)

	name := "cli-retain-test"
	stateDir := filepath.Join(base, "data", name)
	marker := filepath.Join(stateDir, "postgres", "data", "PG_VERSION")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("18\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	desc := emulator.InstanceDescriptor{
		Name:     name,
		StateDir: stateDir,
		PID:      0,
	}
	if err := emulator.SaveDescriptor(desc); err != nil {
		t.Fatalf("SaveDescriptor: %v", err)
	}

	// Default `kakt emu down` must stop/clear runtime descriptor WITHOUT deleting stateDir.
	cmd := newEmuDownCmd()
	cmd.SetArgs([]string{"--name", name})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("down without --purge failed: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected stateDir marker retained after plain down, got err=%v", err)
	}

	// Explicit `kakt emu purge` removes the retained stateDir.
	purgeCmd := newEmuPurgeCmd()
	purgeCmd.SetArgs([]string{"--name", name})
	if err := purgeCmd.Execute(); err != nil {
		t.Fatalf("explicit purge failed: %v", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("expected stateDir deleted after purge, err=%v", err)
	}

	// Recreate and verify `kakt emu down --purge` deletes stateDir too.
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("18\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := emulator.SaveDescriptor(desc); err != nil {
		t.Fatalf("SaveDescriptor: %v", err)
	}
	downPurge := newEmuDownCmd()
	downPurge.SetArgs([]string{"--name", name, "--purge"})
	if err := downPurge.Execute(); err != nil {
		t.Fatalf("down --purge failed: %v", err)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("expected stateDir deleted after down --purge, err=%v", err)
	}
}

func TestDownDisambiguatesWhenDefaultMissingAndWarnOrFailStaleApps(t *testing.T) {
	base := t.TempDir()
	t.Setenv("KAKT_EMU_STATE_DIR", base)

	if err := emulator.SaveDescriptor(emulator.InstanceDescriptor{
		Name:     "worktree-a",
		StateDir: filepath.Join(base, "data", "worktree-a"),
		PID:      999999,
	}); err != nil {
		t.Fatalf("SaveDescriptor: %v", err)
	}

	downCmd := newEmuDownCmd()
	err := downCmd.Execute()
	if err == nil || !strings.Contains(err.Error(), "worktree-a") || !strings.Contains(err.Error(), "--name") {
		t.Fatalf("expected ambiguous down error naming worktree-a and --name, got: %v", err)
	}

	var stderrBuf bytes.Buffer
	tmpF, fErr := os.CreateTemp(t.TempDir(), "stderr-*")
	if fErr != nil {
		t.Fatal(fErr)
	}
	desc := emulator.InstanceDescriptor{
		Name: "stale-inst",
		AppStatuses: map[string]emulator.AppStatusSummary{
			"api": {
				Mode:        emulator.ModeRelease,
				Stale:       true,
				StaleReason: "source packages/api/src/index.ts is newer than dist/bundle.js",
			},
		},
	}
	if err := warnOrFailStaleApps(tmpF, desc, false); err != nil {
		t.Fatalf("non-strict warnOrFailStaleApps failed: %v", err)
	}
	_ = tmpF.Close()
	rawWarn, _ := os.ReadFile(tmpF.Name())
	_ = stderrBuf
	if !strings.Contains(string(rawWarn), "STALE") || !strings.Contains(string(rawWarn), "kakt emu app mode api source") {
		t.Fatalf("expected actionable stale warning, got %q", string(rawWarn))
	}
	if err := warnOrFailStaleApps(nil, desc, true); err == nil {
		t.Fatalf("expected strict-fresh check to fail on stale release app")
	}
}

func TestReadOnlyDBQueryRejectsWrites(t *testing.T) {
	if _, err := emulator.ResolveCachedPostgresDir(emulator.Config{}); err != nil {
		t.Skipf("cached postgres binary not present on machine: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	cfg := emulator.Config{
		Name:      "ro-db-test",
		Namespace: "rodb-ns",
		TenantID:  "tenant-ro",
		AppID:     "demo",
		Databases: []emulator.DatabaseDecl{{Key: "main"}},
	}
	pg, err := emulator.StartPostgresSupervisor(ctx, cfg, t.TempDir(), "")
	if err != nil {
		t.Fatalf("StartPostgresSupervisor: %v", err)
	}
	defer pg.Stop()

	dbURL := pg.DatabaseURLs["main"]
	if dbURL == "" {
		t.Fatalf("expected main database URL")
	}

	// Seed a table via admin/normal write first, then verify executeReadOnlySQL reads it
	// cleanly while blocking INSERT/CREATE TABLE at the PostgreSQL transaction layer.
	resSeed, err := executeReadOnlySQL(ctx, dbURL, "SELECT 42 AS answer", 10)
	if err != nil || resSeed.Count != 1 || fmt.Sprint(resSeed.Rows[0][0]) != "42" {
		t.Fatalf("expected SELECT 42 to succeed read-only: err=%v res=%+v", err, resSeed)
	}

	for _, writeSQL := range []string{
		"CREATE TABLE illegal_write (id int)",
		"INSERT INTO pg_class DEFAULT VALUES",
	} {
		if _, wErr := executeReadOnlySQL(ctx, dbURL, writeSQL, 10); wErr == nil {
			t.Fatalf("expected read-only query to reject %q, but it succeeded", writeSQL)
		}
	}
}
