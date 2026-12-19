package emulator

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

const (
	kagentGitCommit    = "92ea3e684c29129d670a7ea8cddccf2ae06c569d"
	kagentSourceSHA256 = "823b2ab1c347edd497dce5a9daac86548119412f5b0967a93c79d34d7b90d66d"

	substrateGitCommit    = "dabcddfcebbdbef0ab9f11e5f8f725f5050b7732"
	substrateSourceSHA256 = "e66b08fce1132ecc5965ef3929db5999da5b0e2b646c0d711acddd323710ae46"

	kagentGoVersion = "go1.27.5"
)

// KagentConfig configures capabilities.kagent.
type KagentConfig struct {
	OfflineCacheDir     string            `yaml:"offlineCacheDir,omitempty" json:"offlineCacheDir,omitempty"`
	ArtifactMirrors     map[string]string `yaml:"artifactMirrors,omitempty" json:"artifactMirrors,omitempty"`
	WorkerPoolName      string            `yaml:"workerPoolName,omitempty" json:"workerPoolName,omitempty"`
	WorkerMemoryRequest string            `yaml:"workerMemoryRequest,omitempty" json:"workerMemoryRequest,omitempty"`
	WorkerMemoryLimit   string            `yaml:"workerMemoryLimit,omitempty" json:"workerMemoryLimit,omitempty"`
	WorkerCPURequest    string            `yaml:"workerCpuRequest,omitempty" json:"workerCpuRequest,omitempty"`
	WorkerCPULimit          string            `yaml:"workerCpuLimit,omitempty" json:"workerCpuLimit,omitempty"`
	IngressAllowedSPIFFEIDs []string          `yaml:"ingressAllowedSPIFFEIDs,omitempty" json:"ingressAllowedSPIFFEIDs,omitempty"`
}

// KagentArtifact describes a pinned upstream source or toolchain archive for
// capabilities.kagent. Checksums are embedded and never overridable.
type KagentArtifact struct {
	ID          string `json:"id"`
	Version     string `json:"version"`
	AssetName   string `json:"assetName"`
	URL         string `json:"url"`
	MirrorPath  string `json:"mirrorPath,omitempty"`
	SHA256      string `json:"sha256"`
	Supported   bool   `json:"supported"`
	Unsupported string `json:"unsupported,omitempty"`
}

// ResolvedKagentPaths holds the offline-verified paths built by `kakt emu fetch kagent`.
type ResolvedKagentPaths struct {
	CacheDir            string `json:"cacheDir"`
	BuiltDir            string `json:"builtDir"`
	ControllerBin       string `json:"controllerBin"`
	IdPServerBin        string `json:"idpServerBin"`
	ActorShimLib        string `json:"actorShimLib"`
	UnsipRoot           string `json:"unsipRoot,omitempty"`
	VersityGWBin        string `json:"versitygwBin"`
	KagentCRDsDir       string `json:"kagentCrdsDir"`
	AteCRDsDir          string `json:"ateCrdsDir"`
	KagentCommit        string `json:"kagentCommit"`
	SubstrateCommit     string `json:"substrateCommit"`
	VersityGWBinaryNote string `json:"-"`
}

// KagentCacheDir returns the shared download/build cache outside instance stateDir.
func KagentCacheDir(cfg KagentConfig) (string, error) {
	if p := strings.TrimSpace(cfg.OfflineCacheDir); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_KAGENT_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "kagent"), nil
}

func kagentGoToolchainArtifact(goos, goarch string) KagentArtifact {
	a := KagentArtifact{ID: "go-toolchain", Version: kagentGoVersion}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = kagentGoVersion + ".darwin-arm64.tar.gz"
		a.SHA256 = "fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0"
		a.Supported = true
	case "darwin/amd64":
		a.AssetName = kagentGoVersion + ".darwin-amd64.tar.gz"
		a.SHA256 = "830cfc7aa9cac957f03908131bee2a0e0e5d5b22f1596e2b5dcdd8740e1ee597"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = kagentGoVersion + ".linux-arm64.tar.gz"
		a.SHA256 = "6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = kagentGoVersion + ".linux-amd64.tar.gz"
		a.SHA256 = "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("Go %s has no archive for %s/%s", kagentGoVersion, goos, goarch)
		return a
	}
	a.URL = "https://go.dev/dl/" + a.AssetName
	return a
}

// PinnedKagentArtifacts returns the pinned upstream source and toolchain archives
// for capabilities.kagent.
func PinnedKagentArtifacts(goos, goarch string, cfg KagentConfig) []KagentArtifact {
	list := []KagentArtifact{
		{
			ID:        "kagent-source",
			Version:   kagentGitCommit[:8],
			AssetName: "kagent-" + kagentGitCommit + ".tar.gz",
			URL:       "https://github.com/kagent-dev/kagent/archive/" + kagentGitCommit + ".tar.gz",
			SHA256:    kagentSourceSHA256,
			Supported: true,
		},
		{
			ID:        "substrate-source",
			Version:   substrateGitCommit[:8],
			AssetName: "substrate-" + substrateGitCommit + ".tar.gz",
			URL:       "https://github.com/agent-substrate/substrate/archive/" + substrateGitCommit + ".tar.gz",
			SHA256:    substrateSourceSHA256,
			Supported: true,
		},
		kagentGoToolchainArtifact(goos, goarch),
	}
	for i := range list {
		if mirror := strings.TrimSpace(cfg.ArtifactMirrors[list[i].ID]); mirror != "" {
			if strings.HasPrefix(mirror, "http://") || strings.HasPrefix(mirror, "https://") {
				list[i].URL = mirror
			} else {
				list[i].MirrorPath = strings.TrimPrefix(mirror, "file://")
			}
		}
	}
	return list
}

func kagentBuiltDir(cacheDir string) string {
	return filepath.Join(cacheDir, "built", fmt.Sprintf("kagent-%s-substrate-%s-%s-%s",
		kagentGitCommit[:8], substrateGitCommit[:8], runtime.GOOS, runtime.GOARCH))
}

func kagentBuildStampValue() string {
	return fmt.Sprintf("kagent=%s|substrate=%s|go=%s|shim=%s|unsip=v1\n",
		kagentSourceSHA256, substrateSourceSHA256, kagentGoVersion, actorShimSourceSHA256())
}

// FetchKagentArtifacts downloads and SHA-256 verifies upstream kagent + substrate
// source archives and Go 1.27.5, compiles kagent-controller, ate-idp-server, and
// libkakt_actor_shim, extracts the real CRD schemas, and ensures versitygw v1.11.0.
func FetchKagentArtifacts(ctx context.Context, cfg KagentConfig, s3Cfg S3Config) (ResolvedKagentPaths, error) {
	cacheDir, err := KagentCacheDir(cfg)
	if err != nil {
		return ResolvedKagentPaths{}, err
	}
	archivesDir := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archivesDir, 0o755); err != nil {
		return ResolvedKagentPaths{}, err
	}

	artifacts := PinnedKagentArtifacts(runtime.GOOS, runtime.GOARCH, cfg)
	client := &http.Client{Timeout: 15 * time.Minute}
	unpackedByID := map[string]string{}

	for _, art := range artifacts {
		if !art.Supported {
			return ResolvedKagentPaths{}, fmt.Errorf("artifact %s unsupported: %s", art.ID, art.Unsupported)
		}
		dstArchive := filepath.Join(archivesDir, art.AssetName)
		if art.MirrorPath != "" {
			if err := verifyFileSHA256(art.MirrorPath, art.SHA256); err != nil {
				return ResolvedKagentPaths{}, fmt.Errorf("mirror artifact %s (%q) failed pinned checksum: %w", art.ID, art.MirrorPath, err)
			}
			if err := copyFile(art.MirrorPath, dstArchive, 0o644); err != nil {
				return ResolvedKagentPaths{}, err
			}
		} else if _, err := os.Stat(dstArchive); os.IsNotExist(err) {
			if err := downloadAndVerify(ctx, client, art.URL, dstArchive, art.SHA256); err != nil {
				return ResolvedKagentPaths{}, fmt.Errorf("downloading %s: %w", art.ID, err)
			}
		} else if err := verifyFileSHA256(dstArchive, art.SHA256); err != nil {
			return ResolvedKagentPaths{}, fmt.Errorf("cached artifact %s (%s): %w", art.ID, dstArchive, err)
		}

		unpackedDir := filepath.Join(cacheDir, "unpacked", art.ID+"-"+art.Version)
		if err := ensureUnpacked(dstArchive, unpackedDir, art.SHA256); err != nil {
			return ResolvedKagentPaths{}, fmt.Errorf("unpacking %s: %w", art.ID, err)
		}
		unpackedByID[art.ID] = unpackedDir
	}

	// Ensure versitygw v1.11.0 is also present (shared with s3/lakehouse).
	for k, v := range cfg.ArtifactMirrors {
		if k == "versitygw" && s3Cfg.ArtifactMirrors["versitygw"] == "" {
			if s3Cfg.ArtifactMirrors == nil {
				s3Cfg.ArtifactMirrors = map[string]string{}
			}
			s3Cfg.ArtifactMirrors["versitygw"] = v
		}
	}
	versityBin, err := FetchS3Artifacts(ctx, s3Cfg)
	if err != nil {
		return ResolvedKagentPaths{}, err
	}

	if resolved, ok := resolveKagentBuiltBundle(cacheDir, versityBin); ok {
		return resolved, nil
	}

	goBinDir, ok := findInUnpacked(unpackedByID["go-toolchain"], "bin", true)
	if !ok {
		return ResolvedKagentPaths{}, fmt.Errorf("go toolchain bin missing under %s", unpackedByID["go-toolchain"])
	}
	goHome := filepath.Dir(goBinDir)
	goBin := filepath.Join(goHome, "bin", "go")

	subRoot, err := locateTopLevelDir(unpackedByID["substrate-source"])
	if err != nil {
		return ResolvedKagentPaths{}, fmt.Errorf("locating substrate go.mod: %w", err)
	}
	kagentRepoRoot := filepath.Join(unpackedByID["kagent-source"], "kagent-"+kagentGitCommit)
	if _, err := os.Stat(filepath.Join(kagentRepoRoot, "go", "go.mod")); err != nil {
		kagentGoMod, err := locateTopLevelDir(unpackedByID["kagent-source"])
		if err != nil {
			return ResolvedKagentPaths{}, fmt.Errorf("locating kagent go/go.mod: %w", err)
		}
		kagentRepoRoot = filepath.Dir(kagentGoMod)
	}
	kagentGoDir := filepath.Join(kagentRepoRoot, "go")

	outDir := kagentBuiltDir(cacheDir)
	tmpOut := outDir + ".building"
	_ = os.RemoveAll(tmpOut)
	if err := os.MkdirAll(tmpOut, 0o755); err != nil {
		return ResolvedKagentPaths{}, err
	}
	defer os.RemoveAll(tmpOut)

	goModCache := filepath.Join(cacheDir, "gomodcache")
	goBuildCache := filepath.Join(cacheDir, "gocache")
	_ = os.MkdirAll(goModCache, 0o755)
	_ = os.MkdirAll(goBuildCache, 0o755)
	buildEnv := mergeEnv(map[string]string{
		"GOROOT":      goHome,
		"GOTOOLCHAIN": "local",
		"CGO_ENABLED": "0",
		"GOMODCACHE":  goModCache,
		"GOCACHE":     goBuildCache,
		"PATH":        filepath.Join(goHome, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	})

	// Build pinned ate-idp-server.
	idpBin := filepath.Join(tmpOut, "ate-idp-server")
	cmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-o", idpBin, "./cmd/ate-idp-server")
	cmd.Dir = subRoot
	cmd.Env = buildEnv
	if out, gErr := cmd.CombinedOutput(); gErr != nil {
		return ResolvedKagentPaths{}, fmt.Errorf("building ate-idp-server (%w):\n%s", gErr, string(out))
	}

	// Build pinned kagent-controller.
	ctrlBin := filepath.Join(tmpOut, "kagent-controller")
	cmd2 := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-o", ctrlBin, "./core/cmd/controller")
	cmd2.Dir = kagentGoDir
	cmd2.Env = buildEnv
	if out, gErr := cmd2.CombinedOutput(); gErr != nil {
		return ResolvedKagentPaths{}, fmt.Errorf("building kagent-controller (%w):\n%s", gErr, string(out))
	}

	// Compile Actor cluster-contract shim for this host OS/arch.
	shimDst := filepath.Join(tmpOut, actorShimFilename())
	if err := compileActorShim(ctx, shimDst); err != nil {
		return ResolvedKagentPaths{}, err
	}
	if runtime.GOOS == "darwin" {
		if err := prepareUnsipRoot(ctx, filepath.Join(tmpOut, "unsip-root")); err != nil {
			return ResolvedKagentPaths{}, fmt.Errorf("preparing unsip-root for SIP tool interposition: %w", err)
		}
	}

	// Copy real upstream CRD YAML files into builtDir so envtest loads them directly.
	kagentCRDOut := filepath.Join(tmpOut, "crds", "kagent")
	if err := copyCRDDir(filepath.Join(kagentRepoRoot, "helm", "kagent-crds", "templates"), kagentCRDOut); err != nil {
		return ResolvedKagentPaths{}, fmt.Errorf("copying kagent CRDs: %w", err)
	}
	ateCRDOut := filepath.Join(tmpOut, "crds", "ate")
	if err := copyCRDDir(filepath.Join(subRoot, "manifests", "ate-install", "generated"), ateCRDOut); err != nil {
		return ResolvedKagentPaths{}, fmt.Errorf("copying substrate CRDs: %w", err)
	}

	_ = os.RemoveAll(outDir)
	if err := os.Rename(tmpOut, outDir); err != nil {
		return ResolvedKagentPaths{}, err
	}
	if err := os.WriteFile(outDir+".stamp", []byte(kagentBuildStampValue()), 0o644); err != nil {
		return ResolvedKagentPaths{}, err
	}

	resolved, ok := resolveKagentBuiltBundle(cacheDir, versityBin)
	if !ok {
		return ResolvedKagentPaths{}, fmt.Errorf("built kagent bundle failed verification at %s", outDir)
	}
	return resolved, nil
}

// ResolveCachedKagentPaths validates offline cache completeness for `kakt emu up`
// and `kakt emu check-project`. It performs no downloads.
func ResolveCachedKagentPaths(cfg KagentConfig, s3Cfg S3Config) (ResolvedKagentPaths, error) {
	cacheDir, err := KagentCacheDir(cfg)
	if err != nil {
		return ResolvedKagentPaths{}, err
	}
	versityBin, ok := ResolveCachedVersityGW(s3Cfg)
	if !ok {
		return ResolvedKagentPaths{}, fmt.Errorf("capabilities.kagent requires versitygw v1.11.0 in cache (run `kakt emu fetch kagent`)")
	}
	resolved, ok := resolveKagentBuiltBundle(cacheDir, versityBin)
	if !ok {
		return ResolvedKagentPaths{}, fmt.Errorf("capabilities.kagent runtime binaries/CRDs/shim not built in %s (run `kakt emu fetch kagent`)", cacheDir)
	}
	return resolved, nil
}

func resolveKagentBuiltBundle(cacheDir, versityBin string) (ResolvedKagentPaths, bool) {
	outDir := kagentBuiltDir(cacheDir)
	data, err := os.ReadFile(outDir + ".stamp")
	if err != nil || string(data) != kagentBuildStampValue() {
		return ResolvedKagentPaths{}, false
	}
	ctrlBin := filepath.Join(outDir, "kagent-controller")
	idpBin := filepath.Join(outDir, "ate-idp-server")
	shimLib := filepath.Join(outDir, actorShimFilename())
	kagentCRDs := filepath.Join(outDir, "crds", "kagent")
	ateCRDs := filepath.Join(outDir, "crds", "ate")
	for _, p := range []string{ctrlBin, idpBin, shimLib} {
		if st, err := os.Stat(p); err != nil || st.IsDir() {
			return ResolvedKagentPaths{}, false
		}
	}
	for _, d := range []string{kagentCRDs, ateCRDs} {
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			return ResolvedKagentPaths{}, false
		}
	}
	unsipRoot := ""
	if runtime.GOOS == "darwin" {
		cand := filepath.Join(outDir, "unsip-root")
		if st, err := os.Stat(filepath.Join(cand, "bin", "sh")); err != nil || st.IsDir() {
			return ResolvedKagentPaths{}, false
		}
		unsipRoot = cand
	}
	return ResolvedKagentPaths{
		CacheDir:        cacheDir,
		BuiltDir:        outDir,
		ControllerBin:   ctrlBin,
		IdPServerBin:    idpBin,
		ActorShimLib:    shimLib,
		UnsipRoot:       unsipRoot,
		VersityGWBin:    versityBin,
		KagentCRDsDir:   kagentCRDs,
		AteCRDsDir:      ateCRDs,
		KagentCommit:    kagentGitCommit,
		SubstrateCommit: substrateGitCommit,
	}, true
}

func isMachOBinary(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var hdr [4]byte
	if _, err := f.Read(hdr[:]); err != nil {
		return false
	}
	magic := uint32(hdr[0])<<24 | uint32(hdr[1])<<16 | uint32(hdr[2])<<8 | uint32(hdr[3])
	switch magic {
	case 0xcafebabe, 0xbebafeca, // Universal / Fat
		0xfeedface, 0xcefaedfe, // Mach-O 32
		0xfeedfacf, 0xcffaedfe: // Mach-O 64
		return true
	default:
		return false
	}
}

func adhocCodesignIfMachO(ctx context.Context, codesignBin, path string) error {
	if codesignBin == "" || !isMachOBinary(path) {
		return nil
	}
	cmd := exec.CommandContext(ctx, codesignBin, "-f", "-s", "-", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("codesign %s (%w): %s", path, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func prepareUnsipRoot(ctx context.Context, unsipDir string) error {
	codesignBin, _ := exec.LookPath("codesign")
	if codesignBin == "" {
		codesignBin = "/usr/bin/codesign"
	}
	binDst := filepath.Join(unsipDir, "bin")
	usrBinDst := filepath.Join(unsipDir, "usr", "bin")
	gitCoreDst := filepath.Join(unsipDir, "usr", "libexec", "git-core")
	for _, d := range []string{binDst, usrBinDst, gitCoreDst} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	type seenInode struct {
		info os.FileInfo
		name string
	}

	// Copy & ad-hoc sign all /bin utilities (sh, bash, zsh, cp, mv, rm, ls, etc.).
	if entries, err := os.ReadDir("/bin"); err == nil {
		var seen []seenInode
		for _, e := range entries {
			src := filepath.Join("/bin", e.Name())
			dst := filepath.Join(binDst, e.Name())
			if e.Type()&os.ModeSymlink != 0 {
				if target, lerr := os.Readlink(src); lerr == nil {
					_ = os.Symlink(target, dst)
					continue
				}
			}
			fi, serr := os.Stat(src)
			if serr != nil || fi.IsDir() {
				continue
			}
			linked := false
			for _, prev := range seen {
				if os.SameFile(fi, prev.info) {
					_ = os.Symlink(prev.name, dst)
					linked = true
					break
				}
			}
			if linked {
				continue
			}
			if err := copyFile(src, dst, 0o755); err != nil {
				return err
			}
			if err := adhocCodesignIfMachO(ctx, codesignBin, dst); err != nil {
				return err
			}
			seen = append(seen, seenInode{info: fi, name: e.Name()})
		}
	}

	// Copy & ad-hoc sign curated /usr/bin CLI tools that Python/shell agents invoke.
	usrTools := []string{
		"env", "python3", "sqlite3", "find", "grep", "egrep", "fgrep",
		"sed", "awk", "xargs", "mktemp", "stat", "readlink", "basename",
		"dirname", "head", "tail", "wc", "sort", "uniq", "cut", "tr",
		"tee", "touch", "which", "diff", "patch", "tar", "gzip", "gunzip",
		"curl", "openssl", "id", "uname", "true", "false", "printf",
		"yes", "hexdump", "xxd", "unzip", "zip", "file", "strings",
	}
	for _, tool := range usrTools {
		src := filepath.Join("/usr/bin", tool)
		if fi, err := os.Stat(src); err != nil || fi.IsDir() {
			continue
		}
		dst := filepath.Join(usrBinDst, tool)
		if err := copyFile(src, dst, 0o755); err != nil {
			return err
		}
		if err := adhocCodesignIfMachO(ctx, codesignBin, dst); err != nil {
			return err
		}
	}

	// Locate real git binary (`xcrun -f git` resolves CommandLineTools/Xcode git)
	// and copy both git and its git-core helpers (git-remote-http, etc.).
	realGit := "/usr/bin/git"
	if out, err := exec.CommandContext(ctx, "/usr/bin/xcrun", "-f", "git").Output(); err == nil {
		if p := strings.TrimSpace(string(out)); p != "" {
			if _, stErr := os.Stat(p); stErr == nil {
				realGit = p
			}
		}
	}
	if gitInfo, err := os.Stat(realGit); err == nil && !gitInfo.IsDir() {
		gitDst := filepath.Join(usrBinDst, "git")
		if err := copyFile(realGit, gitDst, 0o755); err != nil {
			return err
		}
		if err := adhocCodesignIfMachO(ctx, codesignBin, gitDst); err != nil {
			return err
		}
		if execOut, eErr := exec.CommandContext(ctx, realGit, "--exec-path").Output(); eErr == nil {
			srcCore := strings.TrimSpace(string(execOut))
			if entries, rErr := os.ReadDir(srcCore); rErr == nil {
				var seen []seenInode
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					src := filepath.Join(srcCore, e.Name())
					dst := filepath.Join(gitCoreDst, e.Name())
					if e.Type()&os.ModeSymlink != 0 {
						if target, lerr := os.Readlink(src); lerr == nil {
							_ = os.Symlink(target, dst)
							continue
						}
					}
					fi, serr := os.Stat(src)
					if serr != nil || fi.IsDir() {
						continue
					}
					if os.SameFile(fi, gitInfo) {
						_ = os.Symlink("../../bin/git", dst)
						continue
					}
					linked := false
					for _, prev := range seen {
						if os.SameFile(fi, prev.info) {
							_ = os.Symlink(prev.name, dst)
							linked = true
							break
						}
					}
					if linked {
						continue
					}
					mode := fi.Mode().Perm()
					if mode == 0 {
						mode = 0o755
					}
					if err := copyFile(src, dst, mode); err != nil {
						return err
					}
					if err := adhocCodesignIfMachO(ctx, codesignBin, dst); err != nil {
						return err
					}
					seen = append(seen, seenInode{info: fi, name: e.Name()})
				}
			}
		}
		srcTemplates := filepath.Join(filepath.Dir(filepath.Dir(realGit)), "share", "git-core", "templates")
		if st, err := os.Stat(srcTemplates); err == nil && st.IsDir() {
			shareDst := filepath.Join(unsipDir, "usr", "share", "git-core")
			if err := os.MkdirAll(shareDst, 0o755); err == nil {
				_ = os.Symlink(srcTemplates, filepath.Join(shareDst, "templates"))
			}
		}
	}
	return nil
}

func copyCRDDir(srcDir, dstDir string) error {
	entries, err := os.ReadDir(srcDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	copied := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		if err := copyFile(filepath.Join(srcDir, e.Name()), filepath.Join(dstDir, e.Name()), 0o644); err != nil {
			return err
		}
		copied++
	}
	if copied == 0 {
		return fmt.Errorf("no .yaml CRD files found in %s", srcDir)
	}
	return nil
}

// LoadKagentCRDs parses the pinned kagent + substrate CustomResourceDefinitions from disk.
func LoadKagentCRDs(resolved ResolvedKagentPaths) ([]*apiextensionsv1.CustomResourceDefinition, error) {
	var out []*apiextensionsv1.CustomResourceDefinition
	for _, dir := range []string{resolved.KagentCRDsDir, resolved.AteCRDsDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("reading CRD dir %s: %w", dir, err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				return nil, err
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(raw, &crd); err != nil {
				return nil, fmt.Errorf("parsing CRD %s: %w", e.Name(), err)
			}
			if crd.Kind != "CustomResourceDefinition" {
				continue
			}
			out = append(out, &crd)
		}
	}
	return out, nil
}
