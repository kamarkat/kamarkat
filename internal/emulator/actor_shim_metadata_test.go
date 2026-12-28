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

	// Node resolves a script's path component by component (lstat("/run") first): every ancestor of a cluster path
	// resolves under the shim, as a pack's Node tool in /run/kagent/artifacts needs to run.
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not found")
	}
	tool := filepath.Join(artDir, "tool.cjs")
	if err := os.WriteFile(tool, []byte("console.log('node tool ok')\n"), 0o644); err != nil {
		t.Fatalf("write tool.cjs: %v", err)
	}
	nodeCmd := exec.CommandContext(ctx, nodeBin, "/run/kagent/artifacts/pack/agents/tool.cjs")
	nodeCmd.Env = env
	nodeOut, err := nodeCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(nodeOut), "node tool ok") {
		t.Fatalf("node script under /run/kagent under shim failed: %v\noutput:\n%s", err, string(nodeOut))
	}

	// pnpm finds its workspace root from fs.realpath.native(cwd), then looks for pnpm-workspace.yaml there: a cluster
	// path's real path must still hold the files under it, or pnpm misses the app's own settings.
	appDir := filepath.Join(rootfs, "data", "workspace", "app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatalf("mkdir app: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "pnpm-workspace.yaml"), []byte("packages: ['.']\n"), 0o644); err != nil {
		t.Fatalf("write pnpm-workspace.yaml: %v", err)
	}
	realCmd := exec.CommandContext(ctx, nodeBin, "-e", `const fs=require('fs'),path=require('path');
fs.realpath.native('/data/workspace/app',(err,real)=>{console.log('real='+(err?'ERR '+err.code:real));console.log('found='+fs.existsSync(path.join(err?'/data/workspace/app':real,'pnpm-workspace.yaml')));});`)
	realCmd.Env = env
	realOut, err := realCmd.CombinedOutput()
	if err != nil || !strings.Contains(string(realOut), "found=true") {
		t.Fatalf("pnpm's workspace lookup under the shim missed the app's pnpm-workspace.yaml: %v\noutput:\n%s", err, string(realOut))
	}
}
