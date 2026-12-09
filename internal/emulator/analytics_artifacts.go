package emulator

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	analyticscube "github.com/kamarkat/kamarkat/packages/analytics-cube"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// AnalyticsArtifact is one pinned upstream archive for capabilities.analytics
// (ADR-123 §8, §9). Checksums are embedded; nothing configurable replaces them.
type AnalyticsArtifact struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	AssetName string `json:"assetName"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
}

// Artifact IDs: pin-table keys and AnalyticsArtifact.ID.
const (
	artNode       = "node"
	artCPython    = "cpython"
	artCubestored = "cubestored"
	artDBTParser  = "dbt-parser"
	artCubeNative = "cube-native"
)

const (
	analyticsNodeVersion   = "22.23.5"
	analyticsPythonVersion = "3.12.16"
	analyticsPythonBuild   = "20261201"
	analyticsDBTParser     = "2.0.15"
)

// analyticsPins: Node from its SHASUMS256.txt, CPython (python-build-standalone,
// install_only) and Cube's release assets from their published digests.
var analyticsPins = map[string]map[string]string{
	artNode: {
		"darwin/arm64": "e7131995759b61a0170b646010d2ad35a5d37b4cb0d471f3e8317eac6f742f3d",
		"darwin/amd64": "c53383238206b9ae4db23c5d8a63645e2e753bec8ab51a49cc81939aa64e9422",
		"linux/arm64":  "8bd3dc69eee8f3f226315a80d7d1d4faccf217a4c8fae500168ac2e38f3bdba3",
		"linux/amd64":  "c54118104acc524633b5abe106bbf44a53126ec8b4e5fa105cb92b5d7de8a1a1",
	},
	artCPython: {
		"darwin/arm64": "0e261d16dc690890b864c7e4895dd353b2b90d53177822ad3c16c5949e1417c2",
		"darwin/amd64": "5f511089f588c511ed3c26bbbc1de5047dcbead229d2a715160f4dd159c0180e",
		"linux/arm64":  "e1ce94941e27f99e4cdbabdfe5e82d05a35b76afbae977b8531d4afcd35b2566",
		"linux/amd64":  "ed82eead6b80ced86c75b6c7ecaa204e2dc4cb5b780eea0475f68414595afe55",
	},
	artCubestored: {
		"darwin/arm64": "483f468a7aad65244cd5037fa254d0e2588a35ec6c8e697c18b53b6edadef529",
		"darwin/amd64": "1adc852a52f04159441ad871ca8c65a4e046e66c9295ec0c85c057fcf633c871",
		"linux/arm64":  "5a157c6c6f8bc71b1ee4f271e06edb14128ff60aa5b29e0866ba5f2544024ab8",
		"linux/amd64":  "4d299021d9019212ad91b0818fe6df225965dd039dcfc0ae9b5aab4f098f3806",
	},
	// dbt-core 1.12 requires dbt-core-experimental-parser (Apache-2.0), which
	// PyPI publishes only as an sdist whose build step downloads this binary
	// wheel. The wheel is pinned here instead, from the sdist's assets.json, so
	// nothing unverified runs at install time.
	artDBTParser: {
		"darwin/arm64": "ce7999ecf73d669c052cf65f757cdfc4bb2904d14f3171f471b5411d5a7e7ffd",
		"darwin/amd64": "353ec7cafad8d9ce3ad385560977123d66be85762d7b88afbeaf5dc9d1a38831",
		"linux/arm64":  "465c2d50b949bcad826b344f3111338c2b3df63e8d510098104a5542ce9afa6f",
		"linux/amd64":  "7a97a11b2c927e69daa7e563f3d60bf2336555c76e7f8fa95c9306ab8a1dae19",
	},
	artCubeNative: {
		"darwin/arm64": "4b1bc321838a9b434df682ceaab63fc84611063fb9fa2d629cb54357b26c920b",
		"darwin/amd64": "f82f7dcdd0a6a864f64caad725cbfd6644ada8b6101c9b8d6b4bf105e1b12b28",
		"linux/arm64":  "e7c3d1a8dd7b5d3bb5c79ac4de6bec8639cef01becca3bb40f44ade7aa01b711",
		"linux/amd64":  "36d838c040a0db6ad98871f940665c54c9dfa313e3a9cedb51392aa428038e13",
	},
}

// PinnedAnalyticsArtifacts returns Node, CPython, Cube Store and Cube's native
// module (the no-Python "fallback" build) for goos/goarch.
func PinnedAnalyticsArtifacts(goos, goarch string) ([]AnalyticsArtifact, error) {
	platform := goos + "/" + goarch
	var nodeArch, triple, nativeArch, wheelTag string
	switch platform {
	case "darwin/arm64":
		nodeArch, triple, nativeArch, wheelTag = "darwin-arm64", "aarch64-apple-darwin", "darwin-arm64-unknown", "macosx_11_0_arm64"
	case "darwin/amd64":
		nodeArch, triple, nativeArch, wheelTag = "darwin-x64", "x86_64-apple-darwin", "darwin-x64-unknown", "macosx_10_12_x86_64"
	case "linux/arm64":
		nodeArch, triple, nativeArch, wheelTag = "linux-arm64", "aarch64-unknown-linux-gnu", "linux-arm64-glibc", "manylinux_2_28_aarch64"
	case "linux/amd64":
		nodeArch, triple, nativeArch, wheelTag = "linux-x64", "x86_64-unknown-linux-gnu", "linux-x64-glibc", "manylinux_2_28_x86_64"
	default:
		return nil, fmt.Errorf("capabilities.analytics has no pinned runtime for %s; run on darwin or linux, arm64 or amd64", platform)
	}
	cube := "https://github.com/cube-js/cube/releases/download/v" + analytics.CubeVersion + "/"
	py := fmt.Sprintf("cpython-%s+%s-%s-install_only.tar.gz", analyticsPythonVersion, analyticsPythonBuild, triple)
	arts := []AnalyticsArtifact{
		{ID: artNode, Version: analyticsNodeVersion, AssetName: fmt.Sprintf("node-v%s-%s.tar.gz", analyticsNodeVersion, nodeArch),
			URL: fmt.Sprintf("https://nodejs.org/dist/v%s/node-v%s-%s.tar.gz", analyticsNodeVersion, analyticsNodeVersion, nodeArch)},
		{ID: artCPython, Version: analyticsPythonVersion + "+" + analyticsPythonBuild, AssetName: py,
			URL: "https://github.com/astral-sh/python-build-standalone/releases/download/" + analyticsPythonBuild + "/" + strings.ReplaceAll(py, "+", "%2B")},
		{ID: artCubestored, Version: analytics.CubeVersion, AssetName: "cubestored-" + triple + ".tar.gz", URL: cube + "cubestored-" + triple + ".tar.gz"},
		{ID: artDBTParser, Version: analyticsDBTParser, AssetName: fmt.Sprintf("dbt_core_experimental_parser-%s-py3-none-%s.whl", analyticsDBTParser, wheelTag),
			URL: fmt.Sprintf("https://github.com/dbt-labs/dbt/releases/download/v%s/dbt_core_experimental_parser-%s-py3-none-%s.whl", analyticsDBTParser, analyticsDBTParser, wheelTag)},
		{ID: artCubeNative, Version: analytics.CubeVersion, AssetName: "native-" + nativeArch + "-fallback.tar.gz", URL: cube + "native-" + nativeArch + "-fallback.tar.gz"},
	}
	for i := range arts {
		sha := analyticsPins[arts[i].ID][platform]
		if sha == "" {
			return nil, fmt.Errorf("no SHA-256 pin for %s on %s: the pin table in analytics_artifacts.go is incomplete", arts[i].ID, platform)
		}
		arts[i].SHA256 = sha
	}
	return arts, nil
}

// AnalyticsCacheDir is the shared download and install cache, outside every
// instance's state, so `kakt emu down` and `/__emu/reset` keep it.
func AnalyticsCacheDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_ANALYTICS_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "analytics"), nil
}

// AnalyticsRuntime is the verified, installed runtime the supervisor runs.
type AnalyticsRuntime struct {
	Node       string // node executable
	CubeDir    string // the Cube package with its node_modules
	DBT        string // dbt executable in the pinned virtualenv
	Cubestored string
}

func analyticsUnpackedDir(cacheDir string, a AnalyticsArtifact) string {
	return filepath.Join(cacheDir, "unpacked", fmt.Sprintf("%s-%s-%s-%s", a.ID, a.Version, runtime.GOOS, runtime.GOARCH))
}

// analyticsRuntimeKey names the install by everything it is made from: the
// archive pins and the two lock files. A changed lock is a new install.
func analyticsRuntimeKey(arts []AnalyticsArtifact) (string, error) {
	h := sha256.New()
	for _, a := range arts {
		fmt.Fprintf(h, "%s=%s\n", a.ID, a.SHA256)
	}
	for _, f := range []struct {
		fs   fs.FS
		name string
	}{
		{analyticscube.Files, "package-lock.json"},
		{analytics.Runtime, "dbt/requirements.lock"},
	} {
		b, err := fs.ReadFile(f.fs, f.name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s=%x\n", f.name, sha256.Sum256(b))
	}
	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

// FetchAnalyticsArtifacts downloads (cache first) and verifies the pinned
// archives, then installs the Cube packages (`npm ci --ignore-scripts`, every
// package checked against the lock's integrity hash) and dbt (`pip install
// --require-hashes`). It is the only step that touches the network.
func FetchAnalyticsArtifacts(ctx context.Context) (AnalyticsRuntime, error) {
	arts, err := PinnedAnalyticsArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	cacheDir, err := AnalyticsCacheDir()
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	archives := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archives, 0o755); err != nil {
		return AnalyticsRuntime{}, err
	}
	client := &http.Client{Timeout: 15 * time.Minute}
	for _, a := range arts {
		dst := filepath.Join(archives, a.AssetName)
		if _, statErr := os.Stat(dst); os.IsNotExist(statErr) {
			if err := downloadAndVerify(ctx, client, a.URL, dst, a.SHA256); err != nil {
				return AnalyticsRuntime{}, fmt.Errorf("downloading %s: %w", a.ID, err)
			}
		} else if err := verifyFileSHA256(dst, a.SHA256); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("cached %s (%s): %w", a.ID, dst, err)
		}
		if strings.HasSuffix(a.AssetName, ".whl") {
			continue
		}
		if err := ensureUnpacked(dst, analyticsUnpackedDir(cacheDir, a), a.SHA256); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("unpacking %s: %w", a.ID, err)
		}
	}
	key, err := analyticsRuntimeKey(arts)
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	final := filepath.Join(cacheDir, "runtime", key)
	if _, err := os.Stat(filepath.Join(final, ".complete")); err == nil {
		return ResolveCachedAnalyticsRuntime()
	}
	tmp := final + ".installing"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(filepath.Join(tmp, "cube"), 0o755); err != nil {
		return AnalyticsRuntime{}, err
	}
	node, python, native, err := analyticsUnpackedTools(cacheDir, arts)
	if err != nil {
		return AnalyticsRuntime{}, err
	}

	// Cube: the embedded package and lock, then npm ci without install scripts.
	for _, n := range []string{"package.json", "package-lock.json"} {
		b, err := fs.ReadFile(analyticscube.Files, n)
		if err != nil {
			return AnalyticsRuntime{}, err
		}
		if err := os.WriteFile(filepath.Join(tmp, "cube", n), b, 0o644); err != nil {
			return AnalyticsRuntime{}, err
		}
	}
	nodeBin := filepath.Dir(node)
	npm := exec.CommandContext(ctx, filepath.Join(nodeBin, "npm"), "ci", "--ignore-scripts", "--no-audit", "--no-fund", "--omit=dev")
	npm.Dir = filepath.Join(tmp, "cube")
	npm.Env = []string{"PATH=" + nodeBin + ":/usr/bin:/bin", "HOME=" + tmp, "npm_config_cache=" + filepath.Join(cacheDir, "npm-cache"), "npm_config_update_notifier=false"}
	if out, err := npm.CombinedOutput(); err != nil {
		return AnalyticsRuntime{}, fmt.Errorf("npm ci for the Cube runtime: %w\n%s", err, lastChars(string(out), 2000))
	}
	nativeDst := filepath.Join(tmp, "cube", "node_modules", "@cubejs-backend", "native", "native")
	if err := os.MkdirAll(nativeDst, 0o755); err != nil {
		return AnalyticsRuntime{}, err
	}
	if err := copyFile(native, filepath.Join(nativeDst, "index.node"), 0o755); err != nil {
		return AnalyticsRuntime{}, err
	}

	// dbt: a virtualenv on the pinned CPython, every wheel checked by hash.
	lock, err := fs.ReadFile(analytics.Runtime, "dbt/requirements.lock")
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	lockPath := filepath.Join(tmp, "requirements.lock")
	if err := os.WriteFile(lockPath, lock, 0o644); err != nil {
		return AnalyticsRuntime{}, err
	}
	venv := filepath.Join(tmp, "dbt")
	pyEnv := []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "PIP_DISABLE_PIP_VERSION_CHECK=1", "PIP_CACHE_DIR=" + filepath.Join(cacheDir, "pip-cache")}
	mk := exec.CommandContext(ctx, python, "-I", "-m", "venv", venv)
	mk.Env = pyEnv
	if out, err := mk.CombinedOutput(); err != nil {
		return AnalyticsRuntime{}, fmt.Errorf("creating the dbt virtualenv: %w\n%s", err, lastChars(string(out), 2000))
	}
	pip := exec.CommandContext(ctx, filepath.Join(venv, "bin", "python"), "-I", "-m", "pip", "install", "--no-deps", "--require-hashes", "--only-binary", ":all:", "-r", lockPath)
	pip.Env = pyEnv
	if out, err := pip.CombinedOutput(); err != nil {
		return AnalyticsRuntime{}, fmt.Errorf("installing dbt %s (dbt-postgres %s): %w\n%s", analytics.DBTCoreVersion, analytics.DBTPostgresVersion, err, lastChars(string(out), 2000))
	}
	for _, a := range arts {
		if a.ID != artDBTParser {
			continue
		}
		// Verified against its pin above; installed by path, so pip fetches nothing.
		whl := exec.CommandContext(ctx, filepath.Join(venv, "bin", "python"), "-I", "-m", "pip", "install", "--no-deps", "--no-index", filepath.Join(archives, a.AssetName))
		whl.Env = pyEnv
		if out, err := whl.CombinedOutput(); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("installing %s: %w\n%s", a.AssetName, err, lastChars(string(out), 2000))
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, ".complete"), []byte(key+"\n"), 0o644); err != nil {
		return AnalyticsRuntime{}, err
	}
	// A virtualenv records its own path, so it is installed where it will run:
	// rename the whole tree only after the venv is rewritten to the final path.
	if err := relocateVenv(venv, filepath.Join(final, "dbt")); err != nil {
		return AnalyticsRuntime{}, err
	}
	_ = os.RemoveAll(final)
	if err := os.Rename(tmp, final); err != nil {
		return AnalyticsRuntime{}, err
	}
	return ResolveCachedAnalyticsRuntime()
}

// relocateVenv rewrites the virtualenv's recorded location (pyvenv.cfg and the
// script shebangs) from its install path to the path it will run at.
func relocateVenv(from, to string) error {
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if filepath.Base(p) != "pyvenv.cfg" && filepath.Base(filepath.Dir(p)) != "bin" {
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || info.Size() > 1<<20 {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !strings.Contains(string(b), from) {
			return nil
		}
		return os.WriteFile(p, []byte(strings.ReplaceAll(string(b), from, to)), info.Mode().Perm())
	})
}

func analyticsUnpackedTools(cacheDir string, arts []AnalyticsArtifact) (node, python, native string, err error) {
	for _, a := range arts {
		dir := analyticsUnpackedDir(cacheDir, a)
		var rel string
		switch a.ID {
		case artNode:
			rel = "bin/node"
		case artCPython:
			rel = "bin/python3"
		case artCubeNative:
			rel = "native/index.node"
		default:
			continue
		}
		p, ok := findInUnpacked(dir, rel, false)
		if !ok {
			return "", "", "", fmt.Errorf("%s has no %s under %s", a.AssetName, rel, dir)
		}
		switch a.ID {
		case artNode:
			node = p
		case artCPython:
			python = p
		case artCubeNative:
			native = p
		}
	}
	return node, python, native, nil
}

// ResolveCachedAnalyticsRuntime finds the verified runtime without touching the
// network. `kakt emu up` never downloads: a missing or tampered archive, or a
// missing install, fails with the command that fetches it.
func ResolveCachedAnalyticsRuntime() (AnalyticsRuntime, error) {
	arts, err := PinnedAnalyticsArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	cacheDir, err := AnalyticsCacheDir()
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	for _, a := range arts {
		archive := filepath.Join(cacheDir, "archives", a.AssetName)
		if err := verifyFileSHA256(archive, a.SHA256); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("analytics artifact %s %s is missing or fails its pin (%v); run `kakt emu fetch analytics`", a.ID, a.Version, err)
		}
		if strings.HasSuffix(a.AssetName, ".whl") {
			continue
		}
		if err := ensureUnpacked(archive, analyticsUnpackedDir(cacheDir, a), a.SHA256); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("unpacking cached %s: %w", a.ID, err)
		}
	}
	node, _, _, err := analyticsUnpackedTools(cacheDir, arts)
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	var cubestored string
	for _, a := range arts {
		if a.ID == artCubestored {
			p, ok := findInUnpacked(analyticsUnpackedDir(cacheDir, a), "bin/cubestored", false)
			if !ok {
				return AnalyticsRuntime{}, fmt.Errorf("%s has no bin/cubestored", a.AssetName)
			}
			cubestored = p
		}
	}
	key, err := analyticsRuntimeKey(arts)
	if err != nil {
		return AnalyticsRuntime{}, err
	}
	final := filepath.Join(cacheDir, "runtime", key)
	if _, err := os.Stat(filepath.Join(final, ".complete")); err != nil {
		return AnalyticsRuntime{}, fmt.Errorf("the Cube %s and dbt %s runtime is not installed for this lock (%s); run `kakt emu fetch analytics`", analytics.CubeVersion, analytics.DBTCoreVersion, key)
	}
	rt := AnalyticsRuntime{Node: node, CubeDir: filepath.Join(final, "cube"), DBT: filepath.Join(final, "dbt", "bin", "dbt"), Cubestored: cubestored}
	for _, p := range []string{rt.DBT, filepath.Join(rt.CubeDir, "node_modules", "@cubejs-backend", "server-core"), filepath.Join(rt.CubeDir, "node_modules", "@cubejs-backend", "native", "native", "index.node")} {
		if _, err := os.Stat(p); err != nil {
			return AnalyticsRuntime{}, fmt.Errorf("the analytics runtime at %s is incomplete (%s); remove it and run `kakt emu fetch analytics`", final, p)
		}
	}
	return rt, nil
}

func lastChars(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
