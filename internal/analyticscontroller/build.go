package analyticscontroller

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// DBTExecutable is the pinned dbt in the analytics-dbt image.
const DBTExecutable = "/opt/dbt/bin/dbt"

// terminationLog is where a build names its failure for the controller.
const terminationLog = "/dev/termination-log"

// RunBuild is the build Job's entrypoint (`analytics-controller build`): fetch
// the prepared project from the controller, run dbt with the bounds it was
// given, and name any failure in the termination message.
func RunBuild(ctx context.Context) error {
	err := runBuild(ctx)
	if err != nil {
		msg := err.Error()
		if len(msg) > terminationLogBytes {
			msg = msg[:terminationLogBytes]
		}
		_ = os.WriteFile(terminationLog, []byte(msg), 0o644)
	}
	return err
}

func runBuild(ctx context.Context) error {
	var run analytics.DBTRun
	if err := json.Unmarshal([]byte(os.Getenv(BuildRunEnv)), &run); err != nil {
		return fmt.Errorf("failed model: %s is not a build: %w", BuildRunEnv, err)
	}
	base := strings.TrimRight(os.Getenv(BuildControllerEnv), "/")
	if base == "" {
		return fmt.Errorf("failed model: %s is required", BuildControllerEnv)
	}
	token, err := os.ReadFile(BuildTokenFile)
	if err != nil {
		return fmt.Errorf("failed model: reading the build token: %w", err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+analytics.BuildProjectPath, nil)
	req.Header.Set(artefacttrust.HeaderAuthorization, artefacttrust.BearerPrefix+strings.TrimSpace(string(token)))
	res, err := (&http.Client{Timeout: 5 * time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("failed model: fetching the project: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return fmt.Errorf("failed model: fetching the project: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(b)))
	}
	if err := extract(res.Body, run.ProjectDir); err != nil {
		return fmt.Errorf("failed model: unpacking the project: %w", err)
	}
	return analytics.ExecDBT{
		Executable: DBTExecutable, WorkDir: BuildWorkDir,
		Env: []string{"PATH=/opt/dbt/bin:/usr/bin:/bin", "HOME=" + BuildWorkDir, "DBT_SEND_ANONYMOUS_USAGE_STATS=false"},
	}.Run(ctx, run)
}

// extract unpacks regular files only, refusing any path that leaves dir.
func extract(r io.Reader, dir string) error {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s is not a regular file", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(h.Name))
		if !strings.HasPrefix(dst, filepath.Clean(dir)+string(os.PathSeparator)) {
			return fmt.Errorf("%s leaves the project", h.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, io.LimitReader(tr, h.Size)); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
}
