package emulator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestActorShimMetadataAndCopytree(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	shimPath := filepath.Join(tmpDir, actorShimFilename())
	if err := compileActorShim(ctx, shimPath); err != nil {
		t.Fatalf("compileActorShim: %v", err)
	}

	rootfs := filepath.Join(tmpDir, "rootfs")
	artDir := filepath.Join(rootfs, "run", "kagent", "artifacts", "pack", "agents")
	dataTmp := filepath.Join(rootfs, "data", "tmp")
	wsDir := filepath.Join(rootfs, "workspace")
	for _, d := range []string{artDir, dataTmp, wsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	skillFile := filepath.Join(artDir, "SKILL.md")
	if err := os.WriteFile(skillFile, []byte("# skill ok\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}

	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	if realOut, rErr := exec.CommandContext(ctx, pyBin, "-c", "import sys; print(sys.executable)").Output(); rErr == nil {
		if cand := strings.TrimSpace(string(realOut)); cand != "" {
			pyBin = cand
		}
	}
	if runtime.GOOS == "darwin" && (strings.HasPrefix(pyBin, "/usr/bin/") || strings.HasPrefix(pyBin, "/System/")) {
		unsipRoot := filepath.Join(tmpDir, "unsip")
		if err := prepareUnsipRoot(ctx, unsipRoot); err != nil {
			t.Fatalf("prepareUnsipRoot: %v", err)
		}
		if _, sErr := os.Stat(filepath.Join(unsipRoot, "usr", "bin", "python3")); sErr == nil {
			pyBin = filepath.Join(unsipRoot, "usr", "bin", "python3")
		}
	}

	script := `import os, shutil
shutil.copytree('/run/kagent/artifacts/pack/agents', '/data/tmp/x')
shutil.copytree('/data/tmp/x', '/workspace/y')
print(open('/data/tmp/x/SKILL.md').read().strip())
print(open('/workspace/y/SKILL.md').read().strip())
`
	cmd := exec.CommandContext(ctx, pyBin, "-c", script)
	env := append(os.Environ(), "KAKT_ACTOR_ROOT="+rootfs)
	if runtime.GOOS == "darwin" {
		env = append(env, "DYLD_INSERT_LIBRARIES="+shimPath)
	} else {
		env = append(env, "LD_PRELOAD="+shimPath)
	}
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("python copytree under shim failed: %v\noutput:\n%s", err, string(out))
	}
	if !strings.Contains(string(out), "# skill ok") {
		t.Fatalf("unexpected output: %q", string(out))
	}
	if _, err := os.Stat(filepath.Join(dataTmp, "x", "SKILL.md")); err != nil {
		t.Fatalf("expected /data/tmp/x/SKILL.md on host rootfs: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "y", "SKILL.md")); err != nil {
		t.Fatalf("expected /workspace/y/SKILL.md on host rootfs: %v", err)
	}
}
