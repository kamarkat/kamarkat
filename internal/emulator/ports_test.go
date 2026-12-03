package emulator

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindAvailablePortStepsPastBusyPort(t *testing.T) {
	// Occupy an ephemeral port so preferred collides deterministically.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	busyPort := ln.Addr().(*net.TCPAddr).Port

	var logs bytes.Buffer
	got, err := FindAvailablePort(busyPort, nil, &logs)
	if err != nil {
		t.Fatalf("FindAvailablePort: %v", err)
	}
	if got == busyPort || got <= 0 {
		t.Fatalf("expected non-colliding open port, got %d (busy=%d)", got, busyPort)
	}
	wantPrefix := fmt.Sprintf("info port %d is already in use. trying %d instead", busyPort, busyPort+1)
	if !strings.Contains(logs.String(), wantPrefix) {
		t.Fatalf("expected log %q, got %q", wantPrefix, logs.String())
	}
}

func TestResolveNamedPortsDisjointAcrossConcurrentRequests(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	base := ln.Addr().(*net.TCPAddr).Port

	var logs bytes.Buffer
	resolved, err := ResolveNamedPorts(map[string]int{
		"APP_PORT": base,
		"BFF_PORT": base,
	}, &logs)
	if err != nil {
		t.Fatalf("ResolveNamedPorts: %v", err)
	}
	if resolved["APP_PORT"] == base || resolved["BFF_PORT"] == base {
		t.Fatalf("expected ports not to collide with busy port %d: %+v", base, resolved)
	}
	if resolved["APP_PORT"] == resolved["BFF_PORT"] {
		t.Fatalf("expected distinct allocated ports for APP_PORT and BFF_PORT, got %+v", resolved)
	}
}

func TestDetectWorktreeName(t *testing.T) {
	root := t.TempDir()

	// Main repo has a .git directory -> not a linked worktree.
	mainRepo := filepath.Join(root, "main-repo")
	if err := os.MkdirAll(filepath.Join(mainRepo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := DetectWorktreeName(mainRepo); got != "" {
		t.Fatalf("expected empty DetectWorktreeName for main repo, got %q", got)
	}

	// Linked git worktree has a .git regular file.
	wtDir := filepath.Join(root, "wt-feature-abc")
	subDir := filepath.Join(wtDir, "packages", "sdk")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: /tmp/main/.git/worktrees/wt-feature-abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wtName := DetectWorktreeName(subDir)
	if !strings.HasPrefix(wtName, "wt-wt-feature-abc-") {
		t.Fatalf("expected wt-prefixed deterministic name, got %q", wtName)
	}
	if again := DetectWorktreeName(wtDir); again != wtName {
		t.Fatalf("expected same worktree name from root and subdir: %q vs %q", wtName, again)
	}
}
