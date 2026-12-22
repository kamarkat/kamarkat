package emulator

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestKagentActorFilesystemContainment(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Create sensitive host files under fake HOME and a simulated developer checkout under HOME/Projects.
	realCacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	fakeHostHome := t.TempDir()
	fakeCacheParent := filepath.Join(fakeHostHome, "Library", "Caches")
	if err := os.MkdirAll(fakeCacheParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realCacheDir, "kakt-emu"), filepath.Join(fakeCacheParent, "kakt-emu")); err != nil {
		t.Fatal(err)
	}

	sshDir := filepath.Join(fakeHostHome, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	knownHostsFile := filepath.Join(sshDir, "known_hosts")
	if err := os.WriteFile(knownHostsFile, []byte("github.com ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAASECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	devCheckoutDir := filepath.Join(fakeHostHome, "Projects", "waypoint", "packages", "authoring-sdk", "src")
	if err := os.MkdirAll(devCheckoutDir, 0o755); err != nil {
		t.Fatal(err)
	}
	devSourceFile := filepath.Join(devCheckoutDir, "analytics.ts")
	if err := os.WriteFile(devSourceFile, []byte("export const secret = 42;\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", fakeHostHome)

	srcDir := t.TempDir()
	actorSrc := `package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
)

func mustFail(label string, cmd *exec.Cmd) {
	if out, err := cmd.CombinedOutput(); err == nil {
		fmt.Fprintf(os.Stderr, "%s unexpectedly succeeded: %s\n", label, string(out))
		os.Exit(2)
	}
}

func main() {
	hostHome := os.Getenv("TEST_HOST_HOME")
	knownHosts := os.Getenv("TEST_KNOWN_HOSTS")
	devCheckout := os.Getenv("TEST_DEV_CHECKOUT")
	devFile := os.Getenv("TEST_DEV_FILE")

	// 1. Direct non-SIP reads must fail.
	if _, err := os.ReadDir(hostHome); err == nil {
		fmt.Fprintf(os.Stderr, "os.ReadDir(hostHome) unexpectedly succeeded\n")
		os.Exit(3)
	}
	if _, err := os.ReadFile(knownHosts); err == nil {
		fmt.Fprintf(os.Stderr, "os.ReadFile(knownHosts) unexpectedly succeeded\n")
		os.Exit(4)
	}
	if _, err := os.ReadFile(devFile); err == nil {
		fmt.Fprintf(os.Stderr, "os.ReadFile(devFile) unexpectedly succeeded\n")
		os.Exit(5)
	}

	// 2. SIP-protected system binaries (/bin/sh, /bin/ls, /bin/cat, /usr/bin/wc) must also fail.
	mustFail("/bin/ls ~", exec.Command("/bin/ls", hostHome))
	mustFail("/bin/cat ~/.ssh/known_hosts", exec.Command("/bin/cat", knownHosts))
	mustFail("/bin/ls dev checkout", exec.Command("/bin/ls", devCheckout))
	mustFail("/usr/bin/wc -l dev file", exec.Command("/usr/bin/wc", "-l", devFile))
	mustFail("/bin/sh -c ls ~", exec.Command("/bin/sh", "-c", "ls "+hostHome))

	// 3. Actor's own workspace and /tmp must remain readable and writable.
	wsFile := filepath.Join(os.Getenv("KAKT_ACTOR_ROOT"), "workspace", "session.txt")
	if err := os.WriteFile(wsFile, []byte("ok\n"), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write workspace failed: %v\n", err)
		os.Exit(6)
	}
	if out, err := exec.Command("/bin/ls", filepath.Join(os.Getenv("KAKT_ACTOR_ROOT"), "workspace")).CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "/bin/ls actor workspace failed: %v (%s)\n", err, string(out))
		os.Exit(7)
	}

	readyLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_READYZ_PORT"))
	if err != nil {
		os.Exit(8)
	}
	grpcLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_GRPC_PORT"))
	if err != nil {
		os.Exit(9)
	}
	defer grpcLn.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	_ = http.Serve(readyLn, mux)
}
`
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(actorSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	actorBin := filepath.Join(srcDir, "fs-containment-actor")
	wd, _ := os.Getwd()
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	cmd := exec.Command("go", "build", "-o", actorBin, mainPath)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling fs-containment-actor: %v\n%s", err, string(out))
	}

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	img := "registry.local/test/fs-containment@sha256:" + strings.Repeat("c", 64)

	cfg := DefaultConfig()
	cfg.Name = "fs-containment-test"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"packs"}}
	cfg.ImageMap = map[string]ImageTarget{
		img: {
			Command: []string{actorBin},
			Env: map[string]string{
				"TEST_HOST_HOME":    fakeHostHome,
				"TEST_KNOWN_HOSTS":  knownHostsFile,
				"TEST_DEV_CHECKOUT": devCheckoutDir,
				"TEST_DEV_FILE":     devSourceFile,
			},
		},
	}

	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	ns := emu.Descriptor.Namespace
	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("create %s: %v", gvk.Kind, err)
		}
	}
	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "fs-containment-harness", "namespace": ns},
		"spec": map[string]any{
			"byo":       map[string]any{},
			"workload":  map[string]any{"image": img, "command": []any{"fs-containment-actor"}},
			"substrate": map[string]any{"workerPoolRef": map[string]any{"name": "default"}, "snapshotPolicy": map[string]any{"location": "s3://packs/snapshots"}},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "fs-containment-tpl", "namespace": ns},
		"spec":       map[string]any{"description": "Filesystem containment test"},
	})
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "fs-containment-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "fs-containment-harness"},
			"template":   map[string]any{"ref": map[string]any{"name": "fs-containment-tpl"}},
		},
	})

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		ag := &unstructured.Unstructured{}
		ag.SetGroupVersionKind(agentGVK)
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "fs-containment-agent"}, ag); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
		for _, item := range conds {
			m, _ := item.(map[string]any)
			if m["type"] == "Ready" {
				if m["status"] == "True" {
					return true, ""
				}
				return false, "Ready=" + toString(m["status"]) + " msg=" + toString(m["message"])
			}
		}
		return false, "waiting for Ready condition"
	})
}

func TestKagentActorExplicitMountsAndBroadMountRefusal(t *testing.T) {
	// 1. ValidateConfig rejects empty mount path.
	badCfg := DefaultConfig()
	badCfg.ImageMap = map[string]ImageTarget{
		"img:v1": {
			Command: []string{"/bin/true"},
			Mounts:  []HostMountSpec{{Path: ""}},
		},
	}
	if err := ValidateConfig(badCfg); err == nil {
		t.Fatal("expected ValidateConfig to reject empty mount path")
	}

	// 2. buildDarwinActorSandboxProfile enforces readOnly vs read-write mounts and refuses broad paths.
	fakeHome := t.TempDir()
	roDir := filepath.Join(fakeHome, "ro-bundle")
	rwDir := filepath.Join(fakeHome, "rw-data")
	_ = os.MkdirAll(roDir, 0o755)
	_ = os.MkdirAll(rwDir, 0o755)
	rootfs := filepath.Join(t.TempDir(), "rootfs")
	_ = os.MkdirAll(rootfs, 0o755)

	if _, err := buildDarwinActorSandboxProfile(rootfs, "", fakeHome, "", "", "", []string{"/bin/true"}, []HostMountSpec{
		{Path: fakeHome, ReadOnly: true},
	}); err == nil {
		t.Fatal("expected broad mount ($HOME) to be refused")
	}
	if _, err := buildDarwinActorSandboxProfile(rootfs, "", fakeHome, "", "", "", []string{"/bin/true"}, []HostMountSpec{
		{Path: "relative/path", ReadOnly: true},
	}); err == nil {
		t.Fatal("expected relative mount path to be refused")
	}

	prof, err := buildDarwinActorSandboxProfile(rootfs, "", fakeHome, "", "", "", []string{"/bin/true"}, []HostMountSpec{
		{Path: roDir, ReadOnly: true},
		{Path: rwDir, ReadOnly: false},
	})
	if err != nil {
		t.Fatalf("unexpected error building profile: %v", err)
	}
	roCanon := canonicalSandboxPath(roDir)
	rwCanon := canonicalSandboxPath(rwDir)
	if !strings.Contains(prof, `(allow file-read-data (subpath `+sbQuote(roCanon)+`))`) {
		t.Fatalf("expected roDir read rule in profile:\n%s", prof)
	}
	if strings.Contains(prof, `(allow file-write* (subpath `+sbQuote(roCanon)+`))`) {
		t.Fatalf("roDir must not have write rule in profile:\n%s", prof)
	}
	if !strings.Contains(prof, `(allow file-read-data (subpath `+sbQuote(rwCanon)+`))`) ||
		!strings.Contains(prof, `(allow file-write* (subpath `+sbQuote(rwCanon)+`))`) {
		t.Fatalf("expected rwDir read+write rules in profile:\n%s", prof)
	}
}
