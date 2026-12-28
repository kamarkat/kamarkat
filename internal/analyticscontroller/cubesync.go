package analyticscontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// CubeSyncTokenFile is the sidecar's projected token (audience analytics-serving).
const CubeSyncTokenFile = "/var/run/kamarkat/analytics/token/token"

// syncInterval is how often the sidecar asks for a changed bundle.
const syncInterval = 2 * time.Second

// RunCubeSync is Cube's sidecar (`analytics-controller cube-sync`): it mirrors
// the controller's serving bundle into CubeServingDir, and the cluster's
// service-account keys into the registry's JWKS file, until ctx ends. Cube
// reads both on every request, so a change needs no restart.
func RunCubeSync(ctx context.Context, controllerURL string, client kubernetes.Interface) error {
	if strings.TrimSpace(controllerURL) == "" {
		return fmt.Errorf("cube-sync: --controller-url is required")
	}
	if err := os.MkdirAll(filepath.Join(CubeServingDir, "models"), 0o755); err != nil {
		return err
	}
	version, lastJWKS := "", time.Time{}
	for {
		if time.Since(lastJWKS) > 5*time.Minute {
			if err := syncJWKS(ctx, client); err != nil {
				log.Printf("cube-sync: service-account keys: %v", err)
			} else {
				lastJWKS = time.Now()
			}
		}
		if v, err := syncBundle(ctx, controllerURL, version); err != nil {
			log.Printf("cube-sync: %v", err)
		} else {
			version = v
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(syncInterval):
		}
	}
}

func syncJWKS(ctx context.Context, client kubernetes.Interface) error {
	b, err := client.CoreV1().RESTClient().Get().AbsPath("/openid/v1/jwks").DoRaw(ctx)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(CubeServingDir, "jwks.json"), b, 0o644)
}

func syncBundle(ctx context.Context, base, have string) (string, error) {
	token, err := os.ReadFile(CubeSyncTokenFile)
	if err != nil {
		return have, fmt.Errorf("reading the sync token: %w", err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(base, "/")+analytics.ServingBundlePath, nil)
	req.Header.Set(artefacttrust.HeaderAuthorization, artefacttrust.BearerPrefix+strings.TrimSpace(string(token)))
	if have != "" {
		req.Header.Set("If-None-Match", have)
	}
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return have, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotModified {
		return have, nil
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return have, fmt.Errorf("serving bundle: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	var b Bundle
	if err := json.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&b); err != nil {
		return have, err
	}
	// Models first, then the registry that names them: a reader never sees a
	// digest whose files aren't there yet.
	root := filepath.Join(CubeServingDir, "models")
	keepDirs := map[string]bool{}
	for rel, content := range b.Models {
		clean := path.Clean(rel)
		if strings.HasPrefix(clean, "..") || path.IsAbs(clean) || strings.Count(clean, "/") != 2 {
			return have, fmt.Errorf("serving bundle names %q, which is not <app>/<digest>/<file>", rel)
		}
		dst := filepath.Join(root, filepath.FromSlash(clean))
		keepDirs[filepath.Dir(dst)] = true
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return have, err
		}
		if err := writeAtomic(dst, []byte(content), 0o644); err != nil {
			return have, err
		}
	}
	rb, err := json.Marshal(b.Registry)
	if err != nil {
		return have, err
	}
	if err := writeAtomic(filepath.Join(CubeServingDir, "registry.json"), rb, 0o644); err != nil {
		return have, err
	}
	// Then remove what is no longer served.
	apps, _ := os.ReadDir(root)
	for _, a := range apps {
		digests, _ := os.ReadDir(filepath.Join(root, a.Name()))
		for _, d := range digests {
			if dir := filepath.Join(root, a.Name(), d.Name()); !keepDirs[dir] {
				_ = os.RemoveAll(dir)
			}
		}
	}
	return b.Version, nil
}

func writeAtomic(p string, b []byte, mode os.FileMode) error {
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}
