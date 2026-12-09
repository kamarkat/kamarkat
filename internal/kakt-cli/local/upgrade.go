package local

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/components"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/tenant"
)

// UpgradeOptions parameterizes `kakt local upgrade`.
type UpgradeOptions struct {
	Name          string
	PlatformDir   string
	BundleVersion string
	Force         bool
	DryRun        bool
}

// UpgradeResult describes an in-place local bundle upgrade.
type UpgradeResult struct {
	Instance     string
	FromVersion  string
	ToVersion    string
	ChartDigests map[string]string
	UpdatedFiles []string
	Committed    bool
	Pushed       bool
}

// Upgrade packages the current platform working tree into the existing local
// instance's OCI registry, updates its GitOps registry declarations (bundleVersion,
// environmentRevision, chartDigests), pushes to Gitea, and updates state.json
// without tearing down the cluster.
func Upgrade(ctx context.Context, opts UpgradeOptions) (*UpgradeResult, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "default"
	}
	if err := ValidateInstanceName(name); err != nil {
		return nil, err
	}
	instanceDir, err := InstanceDir(name)
	if err != nil {
		return nil, err
	}
	lock, err := AcquireLock(instanceDir)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	st, err := LoadState(instanceDir)
	if err != nil {
		return nil, err
	}
	if st == nil {
		return nil, fmt.Errorf("local instance %q does not exist; create it with:\n  kakt local up --name %s", name, name)
	}
	if strings.TrimSpace(st.GitopsDir) == "" {
		return nil, fmt.Errorf("local instance %q state has no gitopsDir", name)
	}

	platformDir, err := resolvePlatformDir(opts.PlatformDir)
	if err != nil {
		return nil, err
	}
	newVer := strings.TrimSpace(opts.BundleVersion)
	if newVer == "" {
		newVer, err = ComputeDevBundleVersion(ctx, platformDir)
		if err != nil {
			return nil, err
		}
	}

	box, err := tenant.DiscoverBox(st.GitopsDir)
	if err != nil {
		return nil, fmt.Errorf("read box declaration in %s: %w", st.GitopsDir, err)
	}
	oldVer := strings.TrimSpace(box.Decl.BundleVersion)
	if oldVer == "" {
		oldVer = strings.TrimSpace(st.BundleVersion)
	}
	if oldVer == "" {
		return nil, fmt.Errorf("cannot determine current bundle version from %s or %s", st.GitopsDir, StateFilePath(instanceDir))
	}
	oldDigests := box.Decl.ChartDigests
	if len(oldDigests) == 0 {
		oldDigests = st.ChartDigests
	}

	if oldVer == newVer && !opts.Force {
		return &UpgradeResult{
			Instance:     name,
			FromVersion:  oldVer,
			ToVersion:    newVer,
			ChartDigests: oldDigests,
		}, nil
	}
	if opts.DryRun {
		return &UpgradeResult{
			Instance:     name,
			FromVersion:  oldVer,
			ToVersion:    newVer,
			ChartDigests: oldDigests,
		}, nil
	}

	tools, err := EnsureTools(ctx)
	if err != nil {
		return nil, err
	}
	if st.Ports.Registry <= 0 {
		return nil, fmt.Errorf("local instance %q has no allocated registry port in %s", name, StateFilePath(instanceDir))
	}
	if _, err := os.Stat(st.KubeconfigPath); err != nil {
		return nil, fmt.Errorf("kubeconfig missing at %s (start cluster first with `kakt local up --name %s`): %w",
			st.KubeconfigPath, name, err)
	}

	fmt.Printf("[local] Ensuring local TLS registry on localhost:%d...\n", st.Ports.Registry)
	tlsFiles, err := EnsureRegistry(ctx, tools.Kind, st.ClusterName, instanceDir, st.Name, st.Ports.Registry, st.KubeconfigPath)
	if err != nil {
		return nil, err
	}

	var (
		newDigests map[string]string
		reused     bool
	)
	if strings.TrimSpace(opts.BundleVersion) != "" {
		baseURL := fmt.Sprintf("https://127.0.0.1:%d", st.Ports.Registry)
		newDigests, reused, err = resolveLocalRegistryBundleDigests(ctx, baseURL, newVer, tlsFiles.CACertPEM)
		if err != nil {
			return nil, err
		}
	}
	if reused {
		fmt.Printf("[local] Reusing already-pushed bundle %s from localhost:%d...\n", newVer, st.Ports.Registry)
	} else {
		fmt.Printf("[local] Packaging working tree as %s and pushing to localhost:%d...\n", newVer, st.Ports.Registry)
		newDigests, err = PackageAndPushLocalBundle(ctx, platformDir, newVer, st.Ports.Registry, tlsFiles.CACertPath)
		if err != nil {
			return nil, err
		}
	}
	if err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", st.KubeconfigPath,
		"-n", "platform-ops", "get", "deployment", "argocd-server").Run(); err == nil {
		if err := EnsureArgoCDRegistryTrust(ctx, st.KubeconfigPath, LocalRegistryServiceHost(), tlsFiles.CACertPEM); err != nil {
			return nil, err
		}
		if err := components.EnsureArgoCDRepoServerProbes(ctx, st.KubeconfigPath); err != nil {
			return nil, err
		}
	}

	registryDir := filepath.Join(st.GitopsDir, tenant.RegistryDir)
	updatedAbs, err := RewriteRegistryBundleRefs(registryDir, oldVer, newVer, oldDigests, newDigests)
	if err != nil {
		return nil, err
	}

	res := &UpgradeResult{
		Instance:     name,
		FromVersion:  oldVer,
		ToVersion:    newVer,
		ChartDigests: newDigests,
	}
	var relFiles []string
	for _, abs := range updatedAbs {
		rel, rerr := filepath.Rel(st.GitopsDir, abs)
		if rerr != nil {
			rel = abs
		}
		relFiles = append(relFiles, rel)
	}
	res.UpdatedFiles = relFiles

	if len(relFiles) > 0 {
		if err := gitCommitAndPushUpgrade(ctx, st.GitopsDir, relFiles, oldVer, newVer); err != nil {
			return res, err
		}
		res.Committed = true
		res.Pushed = true
	}

	gitopsInput := ""
	if st.ExternalGitops {
		gitopsInput = st.GitopsDir
	}
	st.BundleVersion = newVer
	st.BundleRegistry = LocalBundleRegistry(st.Name)
	st.ChartDigests = newDigests
	st.ConfigHash = ConfigInput{
		BundleVersion:  newVer,
		ExternalGitops: st.ExternalGitops,
		GitopsDir:      gitopsInput,
	}.CanonicalHash()
	if err := SaveState(instanceDir, st); err != nil {
		return res, err
	}
	return res, nil
}

// RewriteRegistryBundleRefs updates every .yaml file under registryDir from
// oldVer/oldDigests to newVer/newDigests, returning the paths of modified files.
func RewriteRegistryBundleRefs(registryDir, oldVer, newVer string, oldDigests, newDigests map[string]string) ([]string, error) {
	digestPairs := make([][2]string, 0, len(oldDigests))
	charts := make([]string, 0, len(oldDigests))
	for chart := range oldDigests {
		charts = append(charts, chart)
	}
	sort.Strings(charts)
	for _, chart := range charts {
		oldD := strings.TrimSpace(oldDigests[chart])
		newD := strings.TrimSpace(newDigests[chart])
		if oldD != "" && newD != "" && oldD != newD {
			digestPairs = append(digestPairs, [2]string{oldD, newD})
		}
	}

	var updated []string
	err := filepath.WalkDir(registryDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		orig := string(raw)
		out := orig
		if oldVer != "" && newVer != "" && oldVer != newVer {
			out = replaceExactVersionToken(out, oldVer, newVer)
		}
		for _, pair := range digestPairs {
			out = strings.ReplaceAll(out, pair[0], pair[1])
		}
		if out != orig {
			if err := os.WriteFile(path, []byte(out), 0o644); err != nil {
				return err
			}
			updated = append(updated, path)
		}
		return nil
	})
	sort.Strings(updated)
	return updated, err
}

// replaceExactVersionToken replaces exact version tokens in content without
// corrupting longer pre-release tokens (such as foo.dirty.1234 matching foo).
func replaceExactVersionToken(content, oldVer, newVer string) string {
	if oldVer == "" || oldVer == newVer {
		return content
	}
	var b strings.Builder
	start := 0
	for {
		idx := strings.Index(content[start:], oldVer)
		if idx == -1 {
			b.WriteString(content[start:])
			break
		}
		pos := start + idx
		end := pos + len(oldVer)
		prevOK := pos == 0 || !isVersionTokenChar(content[pos-1])
		nextOK := end == len(content) || !isVersionTokenChar(content[end])
		if prevOK && nextOK {
			b.WriteString(content[start:pos])
			b.WriteString(newVer)
		} else {
			b.WriteString(content[start:end])
		}
		start = end
	}
	return b.String()
}

func isVersionTokenChar(b byte) bool {
	return (b >= '0' && b <= '9') ||
		(b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		b == '.' || b == '-'
}

func gitCommitAndPushUpgrade(ctx context.Context, gitopsDir string, files []string, oldVer, newVer string) error {
	addArgs := append([]string{"-C", gitopsDir, "add", "--"}, files...)
	if out, err := exec.CommandContext(ctx, "git", addArgs...).CombinedOutput(); err != nil {
		return fmt.Errorf("git add upgraded registry files: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	stagedOut, err := exec.CommandContext(ctx, "git", "-C", gitopsDir, "diff", "--cached", "--name-only").Output()
	if err != nil {
		return fmt.Errorf("check staged files: %w", err)
	}
	for _, f := range strings.Fields(string(stagedOut)) {
		if strings.HasPrefix(f, ".state/") || f == ".state" {
			return fmt.Errorf("refusing to commit %s: bootstrap state belongs outside git", f)
		}
	}
	msg := fmt.Sprintf("chore(local): upgrade bundle %s -> %s", oldVer, newVer)
	if out, err := exec.CommandContext(ctx, "git", "-C", gitopsDir, "commit", "-q", "-m", msg).CombinedOutput(); err != nil {
		return fmt.Errorf("git commit upgraded bundle: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", gitopsDir, "-c", "rebase.autoStash=true", "pull", "--rebase", "-q").CombinedOutput(); err != nil {
		return fmt.Errorf("git pull --rebase in %s (committed locally, push aborted): %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.CommandContext(ctx, "git", "-C", gitopsDir, "push", "-q").CombinedOutput(); err != nil {
		return fmt.Errorf("git push in %s (committed locally): %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// resolveLocalRegistryBundleDigests checks whether every RequiredBundleCharts
// manifest for bundleVersion is already present in baseURL and returns their
// sha256 digests without re-running publish.sh.
func resolveLocalRegistryBundleDigests(ctx context.Context, baseURL, bundleVersion string, caCertPEM []byte) (map[string]string, bool, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caCertPEM) {
		return nil, false, fmt.Errorf("resolve local bundle digests: invalid registry CA PEM")
	}
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				RootCAs:    pool,
				MinVersion: tls.VersionTLS12,
			},
		},
	}

	digests := make(map[string]string, len(RequiredBundleCharts))
	base := strings.TrimRight(baseURL, "/")
	for _, chart := range RequiredBundleCharts {
		url := fmt.Sprintf("%s/v2/charts/%s/manifests/%s", base, chart, bundleVersion)
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
		if err != nil {
			return nil, false, fmt.Errorf("build manifest HEAD request for %s: %w", chart, err)
		}
		req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.oci.image.index.v1+json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, false, nil
		}
		digest := strings.TrimSpace(resp.Header.Get("Docker-Content-Digest"))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(digest, "sha256:") {
			return nil, false, nil
		}
		digests[chart] = digest
	}
	return digests, true, nil
}
