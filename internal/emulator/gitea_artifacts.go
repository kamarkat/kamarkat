package emulator

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ulikunitz/xz"
)

// PinnedGiteaVersion is the released upstream Gitea run by capabilities.gitea.
const PinnedGiteaVersion = "28.5.0"

// giteaPins holds the SHA-256 of upstream's xz-compressed binary per GOOS/GOARCH.
var giteaPins = map[string]string{
	"darwin/amd64": "4d6e65c8ee411b2684a6b68eaf0dd6609bae83e59adeeb7ff6a4ed8fb4b1b80f",
	"darwin/arm64": "f105d1c7dd4088f9aedfa59c96cf335dc88e4a4a0cd06ad9be66217d35504ba8",
	"linux/amd64":  "8acbab92d1a01ddb256898d361377423d5a2da6b937845f5d5b192a28eead023",
	"linux/arm64":  "c2806f479d41556798d35ed75da2207b6d764a8421b12e940a5314bb6e9465b3",
}

type giteaArtifact struct {
	asset, sha256, archive, binary string
}

func pinnedGitea(cfg GiteaConfig) (giteaArtifact, error) {
	sha, ok := giteaPins[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return giteaArtifact{}, fmt.Errorf("gitea has no pinned binary for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	dir := strings.TrimSpace(cfg.OfflineCacheDir)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv("KAKT_EMU_GITEA_CACHE"))
	}
	if dir == "" {
		base, err := BaseStateDir()
		if err != nil {
			return giteaArtifact{}, err
		}
		dir = filepath.Join(base, "cache", "gitea")
	}
	name := fmt.Sprintf("gitea-%s-%s-%s", PinnedGiteaVersion, runtime.GOOS, runtime.GOARCH)
	return giteaArtifact{
		asset:   name + ".xz",
		sha256:  sha,
		archive: filepath.Join(dir, "archives", name+".xz"),
		binary:  filepath.Join(dir, "unpacked", name, "gitea"),
	}, nil
}

func (a giteaArtifact) unpacked() bool {
	stamp, err := os.ReadFile(filepath.Dir(a.binary) + ".sha256")
	return err == nil && strings.TrimSpace(string(stamp)) == a.sha256 && isExecutableFile(a.binary)
}

// unpack decompresses the archive once its pinned checksum matches.
func (a giteaArtifact) unpack() error {
	if err := verifyFileSHA256(a.archive, a.sha256); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(a.binary), 0o755); err != nil {
		return err
	}
	in, err := os.Open(a.archive)
	if err != nil {
		return err
	}
	defer in.Close()
	r, err := xz.NewReader(in)
	if err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(a.binary), "gitea-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	_, err = io.Copy(out, r)
	if cErr := out.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return fmt.Errorf("decompressing %s: %w", a.asset, err)
	}
	if err := os.Chmod(out.Name(), 0o755); err != nil {
		return err
	}
	if err := os.Rename(out.Name(), a.binary); err != nil {
		return err
	}
	return os.WriteFile(filepath.Dir(a.binary)+".sha256", []byte(a.sha256+"\n"), 0o644)
}

// FetchGitea downloads the pinned Gitea release (cache-first), verifies and unpacks it.
func FetchGitea(ctx context.Context, cfg GiteaConfig) (string, error) {
	a, err := pinnedGitea(cfg)
	if err != nil {
		return "", err
	}
	if a.unpacked() {
		return a.binary, nil
	}
	if verifyFileSHA256(a.archive, a.sha256) != nil {
		if err := os.MkdirAll(filepath.Dir(a.archive), 0o755); err != nil {
			return "", err
		}
		src := fmt.Sprintf("https://github.com/go-gitea/gitea/releases/download/v%s/%s", PinnedGiteaVersion, a.asset)
		mirror := strings.TrimSpace(cfg.ArtifactMirrors["gitea"])
		if mirror != "" {
			src = mirror
		}
		if mirror != "" && !strings.HasPrefix(mirror, "http://") && !strings.HasPrefix(mirror, "https://") {
			err = copyFile(strings.TrimPrefix(mirror, "file://"), a.archive, 0o644)
		} else {
			err = downloadAndVerify(ctx, &http.Client{Timeout: 10 * time.Minute}, src, a.archive, a.sha256)
		}
		if err != nil {
			return "", fmt.Errorf("fetching gitea %s: %w", PinnedGiteaVersion, err)
		}
	}
	if err := a.unpack(); err != nil {
		return "", err
	}
	return a.binary, nil
}

// ResolveCachedGitea returns the verified cached binary without network access.
func ResolveCachedGitea(cfg GiteaConfig) (string, error) {
	a, err := pinnedGitea(cfg)
	if err != nil {
		return "", err
	}
	if a.unpacked() {
		return a.binary, nil
	}
	if err := a.unpack(); err != nil {
		return "", fmt.Errorf("capabilities.gitea requires gitea %s in cache (run `kakt emu fetch gitea`): %w", PinnedGiteaVersion, err)
	}
	return a.binary, nil
}
