package local

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	ociDigestRe    = regexp.MustCompile(`(?m)^Digest:\s*(sha256:[0-9a-f]{64})\s*$`)
	helmMajorVerRe = regexp.MustCompile(`v?(\d+)\.`)
)

// RequiredBundleCharts lists every platform chart that `kakt local up` pushes
// to the instance's local OCI registry and pins by digest.
var RequiredBundleCharts = []string{
	"environment-manager",
	"platform",
	"universal-tenant",
	"tenant-public-tls",
	"platform-spoke-gateway",
	"platform-spoke-datasources",
	"platform-analytics",
	"tenant-dashboards",
}

// ComputeDevBundleVersion derives a deterministic semver pre-release version
// (`0.0.0-dev.<sha>` or `0.0.0-dev.<sha>.dirty.<inputhash>`) from platformDir's
// HEAD commit and the full contents of uncommitted changes across packaged inputs.
func ComputeDevBundleVersion(ctx context.Context, platformDir string) (string, error) {
	shaCmd := exec.CommandContext(ctx, "git", "-C", platformDir, "rev-parse", "--short=8", "HEAD")
	shaOut, err := shaCmd.Output()
	if err != nil {
		return "", fmt.Errorf("resolve git HEAD in %s: %w", platformDir, err)
	}
	sha := strings.TrimSpace(string(shaOut))
	if sha == "" {
		return "", fmt.Errorf("empty git HEAD SHA in %s", platformDir)
	}

	packagedInputs := []string{"manifests", "scripts", "operators", "cmd", "internal", "go.mod", "go.sum"}
	stArgs := append([]string{"-C", platformDir, "status", "--porcelain=v1", "-z", "-uall", "--"}, packagedInputs...)
	stOut, err := exec.CommandContext(ctx, "git", stArgs...).Output()
	if err != nil {
		return "", fmt.Errorf("check git status in %s: %w", platformDir, err)
	}
	if len(stOut) == 0 {
		return fmt.Sprintf("0.0.0-dev.%s", sha), nil
	}

	dirtyHash, err := hashDirtyInputs(platformDir, stOut)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("0.0.0-dev.%s.dirty.%s", sha, dirtyHash), nil
}

func hashDirtyInputs(platformDir string, statusZ []byte) (string, error) {
	entries := bytes.Split(statusZ, []byte{0})
	type dirtyItem struct {
		status string
		path   string
	}
	var items []dirtyItem
	for i := 0; i < len(entries); i++ {
		raw := string(entries[i])
		if len(raw) < 4 {
			continue
		}
		xy := raw[:2]
		path := raw[3:]
		if strings.ContainsAny(xy, "RC") && i+1 < len(entries) {
			// Skip original rename/copy source path in -z output.
			i++
		}
		items = append(items, dirtyItem{status: xy, path: path})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].path != items[j].path {
			return items[i].path < items[j].path
		}
		return items[i].status < items[j].status
	})

	h := sha256.New()
	for _, it := range items {
		fmt.Fprintf(h, "%s:%s\x00", it.status, it.path)
		full := filepath.Join(platformDir, filepath.FromSlash(it.path))
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				h.Write([]byte("ABSENT\x00"))
				continue
			}
			return "", fmt.Errorf("stat dirty path %s: %w", it.path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(full)
			if rerr != nil {
				return "", fmt.Errorf("readlink dirty path %s: %w", it.path, rerr)
			}
			fmt.Fprintf(h, "SYMLINK:%s\x00", target)
			continue
		}
		if info.IsDir() {
			h.Write([]byte("DIR\x00"))
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			return "", fmt.Errorf("open dirty path %s: %w", it.path, err)
		}
		if _, err := io.Copy(h, f); err != nil {
			_ = f.Close()
			return "", fmt.Errorf("hash dirty path %s: %w", it.path, err)
		}
		_ = f.Close()
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:8], nil
}

// PackageAndPushLocalBundle runs `SKIP_PUSH=1 scripts/package/publish.sh` in
// platformDir for version, pushes every built chart over TLS to the instance's
// local registry on localhost:<hostPort> using caCertPath, and returns a map of
// `<chartName> -> sha256:...`.
func PackageAndPushLocalBundle(ctx context.Context, platformDir, version string, hostPort int, caCertPath string) (map[string]string, error) {
	charts, err := packageLocalBundle(ctx, platformDir, version)
	if err != nil {
		return nil, err
	}
	return pushLocalBundleCharts(ctx, "helm", hostPort, caCertPath, charts)
}

func packageLocalBundle(ctx context.Context, platformDir, version string) (map[string]string, error) {
	script := filepath.Join(platformDir, "scripts", "package", "publish.sh")
	if _, err := os.Stat(script); err != nil {
		return nil, fmt.Errorf("locate packager %s: %w", script, err)
	}

	cmd := exec.CommandContext(ctx, "bash", script, version, "kamarkat")
	cmd.Dir = platformDir
	cmd.Env = append(os.Environ(), "SKIP_PUSH=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("package local bundle %s: %w\n%s", version, err, tailLines(string(out), 40))
	}

	suffix := "-" + version + ".tgz"
	pkgDir := filepath.Join(platformDir, "dist", "pkg")
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return nil, fmt.Errorf("read packaged charts in %s: %w", pkgDir, err)
	}
	charts := make(map[string]string)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), suffix) {
			continue
		}
		name := strings.TrimSuffix(e.Name(), suffix)
		charts[name] = filepath.Join(pkgDir, e.Name())
	}
	for _, req := range RequiredBundleCharts {
		if _, ok := charts[req]; !ok {
			return nil, fmt.Errorf("packaged bundle %s missing required chart %q in %s", version, req, pkgDir)
		}
	}
	return charts, nil
}

func pushLocalBundleCharts(ctx context.Context, helmBin string, hostPort int, caCertPath string, charts map[string]string) (map[string]string, error) {
	if strings.TrimSpace(caCertPath) == "" {
		return nil, fmt.Errorf("push local bundle: registry CA cert path is empty")
	}
	if err := requireHelmV4(ctx, helmBin); err != nil {
		return nil, err
	}

	names := make([]string, 0, len(charts))
	for name := range charts {
		names = append(names, name)
	}
	sort.Strings(names)

	repoRef := fmt.Sprintf("oci://127.0.0.1:%d/charts", hostPort)
	digests := make(map[string]string, len(names))
	for _, name := range names {
		tgz := charts[name]
		cmd := exec.CommandContext(ctx, helmBin, "push", tgz, repoRef, "--ca-file", caCertPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("helm push %s to %s: %w\n%s", filepath.Base(tgz), repoRef, err, strings.TrimSpace(string(out)))
		}
		m := ociDigestRe.FindStringSubmatch(string(out))
		if m == nil {
			return nil, fmt.Errorf("helm push %s did not print an OCI digest:\n%s", filepath.Base(tgz), strings.TrimSpace(string(out)))
		}
		digests[name] = m[1]
	}
	return digests, nil
}

func requireHelmV4(ctx context.Context, helmBin string) error {
	out, err := exec.CommandContext(ctx, helmBin, "version", "--short").CombinedOutput()
	if err != nil {
		return fmt.Errorf("check helm version (%s): %w\n%s", helmBin, err, strings.TrimSpace(string(out)))
	}
	verStr := strings.TrimSpace(string(out))
	m := helmMajorVerRe.FindStringSubmatch(verStr)
	if m == nil {
		return fmt.Errorf("cannot parse helm version %q from %s", verStr, helmBin)
	}
	major, err := strconv.Atoi(m[1])
	if err != nil || major < 4 {
		// Helm v3 hardcodes plain HTTP for 127.0.0.1/localhost regardless of --ca-file.
		return fmt.Errorf("local TLS registry push requires helm v4+, got %q (%s); Helm v3 forces plain HTTP on loopback", verStr, helmBin)
	}
	return nil
}

func tailLines(s string, max int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) <= max {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-max:], "\n")
}

func resolvePlatformDir(dir string) (string, error) {
	if strings.TrimSpace(dir) != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		if fileExists(filepath.Join(abs, "scripts", "package", "publish.sh")) {
			return abs, nil
		}
		return "", fmt.Errorf("--platform-dir %s is not a platform checkout (missing scripts/package/publish.sh)", abs)
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve working directory: %w", err)
	}
	cur := wd
	for {
		if fileExists(filepath.Join(cur, "scripts", "package", "publish.sh")) {
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("cannot locate platform checkout from %s (missing scripts/package/publish.sh); pass --platform-dir", wd)
		}
		cur = parent
	}
}
