package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

var (
	ociDigestRe    = regexp.MustCompile(`(?m)^Digest:\s*(sha256:[0-9a-f]{64})\s*$`)
	helmMajorVerRe = regexp.MustCompile(`v?(\d+)\.`)
)

// PublishOptions configures packaging and pushing a workload Helm chart to an OCI registry.
type PublishOptions struct {
	ChartDir         string
	Version          string
	AppVersion       string
	Registry         string
	CAFile           string
	DependencyUpdate bool
	HelmBin          string
}

// PublishResult describes the published OCI chart artifact.
type PublishResult struct {
	ChartName      string
	Version        string
	AppVersion     string
	Registry       string
	PushedRegistry string
	Digest         string
}

// DeployOptions configures pinning (and optionally publishing) a workload chart in GitOps.
type DeployOptions struct {
	GitopsDir        string
	Environment      string
	AppID            string
	Workload         string
	Version          string
	Registry         string
	ChartDir         string
	AppVersion       string
	CAFile           string
	DependencyUpdate bool
	HelmBin          string
	DryRun           bool
	NoPush           bool
}

// DeployResult reports what was updated (and optionally published).
type DeployResult struct {
	ChartFile   string
	Workload    string
	Version     string
	Registry    string
	Published   *PublishResult
	Changed     bool
	Committed   bool
	Pushed      bool
}

type chartMeta struct {
	Name       string `yaml:"name"`
	Version    string `yaml:"version"`
	AppVersion string `yaml:"appVersion"`
}

func readChartMeta(chartDir string) (chartMeta, error) {
	path := filepath.Join(chartDir, "Chart.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		return chartMeta{}, fmt.Errorf("read %s: %w", path, err)
	}
	var m chartMeta
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return chartMeta{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if strings.TrimSpace(m.Name) == "" {
		return chartMeta{}, fmt.Errorf("%s declares no chart name", path)
	}
	return m, nil
}

// DeriveChartVersion produces <base>-rc.<shortSha> from <chartDir>/Chart.yaml
// and the git repository containing chartDir when --version is omitted.
func DeriveChartVersion(ctx context.Context, chartDir string) (string, error) {
	meta, err := readChartMeta(chartDir)
	if err != nil {
		return "", err
	}
	base := strings.TrimSpace(meta.Version)
	if base == "" {
		return "", fmt.Errorf("%s/Chart.yaml declares no version", chartDir)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", chartDir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("derive chart version from git in %s (pass --version explicitly): %w", chartDir, err)
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "", fmt.Errorf("empty git SHA in %s; pass --version explicitly", chartDir)
	}
	return fmt.Sprintf("%s-rc.%s", base, sha), nil
}

// PublishChart packages a workload chart and pushes it to an OCI registry.
func PublishChart(ctx context.Context, opts PublishOptions) (*PublishResult, error) {
	return publishChartWithGitops(ctx, opts, "")
}

func publishChartWithGitops(ctx context.Context, opts PublishOptions, gitopsDir string) (*PublishResult, error) {
	chartDir := strings.TrimSpace(opts.ChartDir)
	if chartDir == "" {
		return nil, fmt.Errorf("--chart is required to package and push a workload chart")
	}
	absChart, err := filepath.Abs(chartDir)
	if err != nil {
		return nil, err
	}
	meta, err := readChartMeta(absChart)
	if err != nil {
		return nil, err
	}
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version, err = DeriveChartVersion(ctx, absChart)
		if err != nil {
			return nil, err
		}
	}
	appVersion := strings.TrimSpace(opts.AppVersion)
	if appVersion == "" && strings.EqualFold(strings.TrimSpace(meta.AppVersion), "placeholder") {
		return nil, fmt.Errorf("%s sets appVersion: placeholder; pass --app-version with the image digest (sha256:...)", filepath.Join(absChart, "Chart.yaml"))
	}
	registry := strings.TrimSpace(opts.Registry)
	if registry == "" {
		return nil, fmt.Errorf("--registry is required (for example oci://ghcr.io/<org>/charts)")
	}
	if !strings.HasPrefix(registry, "oci://") {
		registry = "oci://" + strings.TrimPrefix(registry, "https://")
	}
	helmBin := strings.TrimSpace(opts.HelmBin)
	if helmBin == "" {
		helmBin = "helm"
	}

	target := resolveOCIPushTarget(registry, opts.CAFile, gitopsDir)
	if err := requireHelmForRegistry(ctx, helmBin, target.PushURL); err != nil {
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "kakt-chart-pkg-*")
	if err != nil {
		return nil, fmt.Errorf("create chart package staging dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	pkgArgs := []string{"package", absChart, "--destination", tmpDir, "--version", version}
	if opts.DependencyUpdate {
		pkgArgs = append(pkgArgs, "--dependency-update")
	}
	if appVersion != "" {
		pkgArgs = append(pkgArgs, "--app-version", appVersion)
	}
	if out, err := exec.CommandContext(ctx, helmBin, pkgArgs...).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("helm package %s: %w\n%s", absChart, err, strings.TrimSpace(string(out)))
	}

	tgzPath := filepath.Join(tmpDir, fmt.Sprintf("%s-%s.tgz", meta.Name, version))
	if _, err := os.Stat(tgzPath); err != nil {
		return nil, fmt.Errorf("expected packaged chart %s not found: %w", tgzPath, err)
	}

	pushArgs := []string{"push", tgzPath, target.PushURL}
	if target.CAFile != "" {
		pushArgs = append(pushArgs, "--ca-file", target.CAFile)
	}
	pushOut, err := exec.CommandContext(ctx, helmBin, pushArgs...).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("helm push %s to %s: %w\n%s", filepath.Base(tgzPath), target.PushURL, err, strings.TrimSpace(string(pushOut)))
	}
	m := ociDigestRe.FindStringSubmatch(string(pushOut))
	digest := ""
	if m != nil {
		digest = m[1]
	}

	effectiveAppVer := appVersion
	if effectiveAppVer == "" {
		effectiveAppVer = meta.AppVersion
	}
	return &PublishResult{
		ChartName:      meta.Name,
		Version:        version,
		AppVersion:     effectiveAppVer,
		Registry:       registry,
		PushedRegistry: target.PushURL,
		Digest:         digest,
	}, nil
}

type ociPushTarget struct {
	PushURL string
	CAFile  string
}

// resolveOCIPushTarget translates an in-cluster local OCI registry URL
// (`oci://kakt-local-registry.platform-local-infra.svc.cluster.local:5000/...`)
// to the host loopback endpoint (`oci://127.0.0.1:<port>/...`) with the
// instance's registry CA file so `helm push` works identically from the host.
func resolveOCIPushTarget(registry, explicitCA, gitopsDir string) ociPushTarget {
	ca := strings.TrimSpace(explicitCA)
	localHost := strings.TrimSpace(os.Getenv("KAKT_LOCAL_REGISTRY_HOST"))
	localPort := strings.TrimSpace(os.Getenv("KAKT_LOCAL_REGISTRY_PORT"))
	localCA := strings.TrimSpace(os.Getenv("KAKT_LOCAL_REGISTRY_CA"))

	if (localPort == "" || localCA == "" || localHost == "") && strings.TrimSpace(gitopsDir) != "" {
		if h, p, c := localRegistryFromGitops(gitopsDir); h != "" {
			if localHost == "" {
				localHost = h
			}
			if localPort == "" && p > 0 {
				localPort = strconv.Itoa(p)
			}
			if localCA == "" {
				localCA = c
			}
		}
	}

	if ca == "" && localCA != "" && localHost != "" && strings.Contains(registry, localHost) {
		ca = localCA
	}
	trimmed := strings.TrimPrefix(registry, "oci://")
	hostPort, pathRest, hasPath := strings.Cut(trimmed, "/")
	if localHost != "" && localPort != "" && (hostPort == localHost || strings.HasPrefix(hostPort, localHost+":")) {
		rewritten := "oci://127.0.0.1:" + localPort
		if hasPath {
			rewritten += "/" + pathRest
		}
		if ca == "" {
			ca = localCA
		}
		return ociPushTarget{PushURL: rewritten, CAFile: ca}
	}
	return ociPushTarget{PushURL: registry, CAFile: ca}
}

func localRegistryFromGitops(gitopsDir string) (host string, port int, caPath string) {
	raw, err := os.ReadFile(filepath.Join(gitopsDir, "registry", "box.yaml"))
	if err != nil {
		return "", 0, ""
	}
	var box struct {
		Provider       string `yaml:"provider"`
		BundleRegistry string `yaml:"bundleRegistry"`
		Escrow         struct {
			URL string `yaml:"url"`
		} `yaml:"escrow"`
	}
	if err := yaml.Unmarshal(raw, &box); err != nil {
		return "", 0, ""
	}
	if box.Provider != "local" || !escrow.IsFileURL(box.Escrow.URL) {
		return "", 0, ""
	}
	instName := strings.TrimPrefix(strings.TrimSpace(box.Escrow.URL), escrow.LogicalFileURLPrefix)
	if instName == "" || strings.Contains(instName, "/") {
		return "", 0, ""
	}
	regHost := strings.Split(box.BundleRegistry, "/")[0]
	regHost = strings.Split(regHost, ":")[0]
	if regHost == "" {
		regHost = "kakt-local-registry.platform-local-infra.svc.cluster.local"
	}
	root := strings.TrimSpace(os.Getenv("KAMARKAT_LOCAL_STATE_DIR"))
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return regHost, 0, ""
		}
		root = filepath.Join(home, ".kamarkat", "local")
	}
	instDir := filepath.Join(root, instName)
	stRaw, err := os.ReadFile(filepath.Join(instDir, "state.json"))
	if err != nil {
		return regHost, 0, ""
	}
	var st struct {
		Ports struct {
			Registry int `json:"registry"`
		} `json:"ports"`
	}
	if err := json.Unmarshal(stRaw, &st); err != nil {
		return regHost, 0, ""
	}
	ca := filepath.Join(instDir, "registry-ca", "ca.crt")
	if _, err := os.Stat(ca); err != nil {
		ca = ""
	}
	return regHost, st.Ports.Registry, ca
}

func requireHelmForRegistry(ctx context.Context, helmBin, pushURL string) error {
	out, err := exec.CommandContext(ctx, helmBin, "version", "--short").CombinedOutput()
	if err != nil {
		return fmt.Errorf("check helm version (%s): %w\n%s", helmBin, err, strings.TrimSpace(string(out)))
	}
	if strings.Contains(pushURL, "127.0.0.1") || strings.Contains(pushURL, "localhost") {
		verStr := strings.TrimSpace(string(out))
		m := helmMajorVerRe.FindStringSubmatch(verStr)
		if m == nil {
			return fmt.Errorf("cannot parse helm version %q from %s", verStr, helmBin)
		}
		major, err := strconv.Atoi(m[1])
		if err != nil || major < 4 {
			return fmt.Errorf("local TLS registry push requires helm v4+, got %q (%s); Helm v3 forces plain HTTP on loopback", verStr, helmBin)
		}
	}
	return nil
}

// DeployWorkload updates environments/<env>/<app>/<workload>/Chart.yaml (and
// optionally packages & pushes --chart first), commits it, and pushes to git.
func DeployWorkload(ctx context.Context, opts DeployOptions) (*DeployResult, error) {
	if strings.TrimSpace(opts.GitopsDir) == "" {
		return nil, fmt.Errorf("--repo (GitOps repository root) is required")
	}
	if strings.TrimSpace(opts.Environment) == "" || strings.TrimSpace(opts.AppID) == "" {
		return nil, fmt.Errorf("--env and --app are required")
	}

	workload := strings.TrimSpace(opts.Workload)
	if workload == "" && strings.TrimSpace(opts.ChartDir) != "" {
		meta, err := readChartMeta(opts.ChartDir)
		if err != nil {
			return nil, err
		}
		workload = meta.Name
	}
	if workload == "" {
		return nil, fmt.Errorf("--workload is required (or pass --chart so it can be read from Chart.yaml)")
	}

	chartFile := filepath.Join(opts.GitopsDir, "environments", opts.Environment, opts.AppID, workload, "Chart.yaml")
	raw, err := os.ReadFile(chartFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%s does not exist; declare it first with `kakt tenant add-app` or `kakt tenant add-workload --env %s --app %s --workload %s`",
				chartFile, opts.Environment, opts.AppID, workload)
		}
		return nil, fmt.Errorf("read %s: %w", chartFile, err)
	}

	currentRepo, err := readDependencyRepository(raw, workload)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", chartFile, err)
	}

	effectiveRegistry := strings.TrimSpace(opts.Registry)
	if effectiveRegistry == "" {
		effectiveRegistry = currentRepo
	}

	version := strings.TrimSpace(opts.Version)
	var pub *PublishResult
	if strings.TrimSpace(opts.ChartDir) != "" {
		if opts.DryRun {
			if version == "" {
				version, err = DeriveChartVersion(ctx, opts.ChartDir)
				if err != nil {
					return nil, err
				}
			}
		} else {
			pub, err = publishChartWithGitops(ctx, PublishOptions{
				ChartDir:         opts.ChartDir,
				Version:          version,
				AppVersion:       opts.AppVersion,
				Registry:         effectiveRegistry,
				CAFile:           opts.CAFile,
				DependencyUpdate: opts.DependencyUpdate,
				HelmBin:          opts.HelmBin,
			}, opts.GitopsDir)
			if err != nil {
				return nil, err
			}
			version = pub.Version
		}
	}
	if version == "" {
		return nil, fmt.Errorf("--version is required when --chart is not provided")
	}

	repoToWrite := strings.TrimSpace(opts.Registry)
	updated, changed, err := SetChartDependency(raw, workload, version, repoToWrite)
	if err != nil {
		return nil, fmt.Errorf("update %s: %w", chartFile, err)
	}

	res := &DeployResult{
		ChartFile: chartFile,
		Workload:  workload,
		Version:   version,
		Registry:  effectiveRegistry,
		Published: pub,
		Changed:   changed,
	}
	if !changed || opts.DryRun {
		return res, nil
	}

	if err := os.WriteFile(chartFile, updated, 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", chartFile, err)
	}

	relChart, err := filepath.Rel(opts.GitopsDir, chartFile)
	if err != nil {
		relChart = chartFile
	}
	if err := gitRun(ctx, opts.GitopsDir, "add", "--", relChart); err != nil {
		return res, fmt.Errorf("git add %s: %w", relChart, err)
	}
	diffCmd := exec.CommandContext(ctx, "git", "-C", opts.GitopsDir, "diff", "--cached", "--quiet", "--", relChart)
	if err := diffCmd.Run(); err == nil {
		return res, nil
	}

	msg := fmt.Sprintf("chore(%s): deploy %s/%s to %s", workload, opts.Environment, opts.AppID, version)
	if err := gitRun(ctx, opts.GitopsDir, "commit", "-q", "-m", msg); err != nil {
		return res, fmt.Errorf("git commit %s: %w", relChart, err)
	}
	res.Committed = true

	if !opts.NoPush {
		if err := gitPullRebasePush(ctx, opts.GitopsDir); err != nil {
			return res, err
		}
		res.Pushed = true
	}
	return res, nil
}

func readDependencyRepository(raw []byte, workload string) (string, error) {
	var doc struct {
		Dependencies []struct {
			Name       string `yaml:"name"`
			Repository string `yaml:"repository"`
		} `yaml:"dependencies"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	for _, d := range doc.Dependencies {
		if d.Name == workload {
			return d.Repository, nil
		}
	}
	if len(doc.Dependencies) == 1 {
		return doc.Dependencies[0].Repository, nil
	}
	return "", fmt.Errorf("dependency %q not found in Chart.yaml", workload)
}

// SetChartDependency updates dependencies[name].version (and repository when
// non-empty) in raw Chart.yaml bytes while keeping the YAML document intact.
func SetChartDependency(raw []byte, workload, version, repository string) ([]byte, bool, error) {
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, false, err
	}
	if len(root.Content) == 0 || root.Content[0].Kind != yaml.MappingNode {
		return nil, false, fmt.Errorf("Chart.yaml root is not a YAML mapping")
	}
	docMap := root.Content[0]
	var depsNode *yaml.Node
	for i := 0; i+1 < len(docMap.Content); i += 2 {
		if docMap.Content[i].Value == "dependencies" {
			depsNode = docMap.Content[i+1]
			break
		}
	}
	if depsNode == nil || depsNode.Kind != yaml.SequenceNode {
		return nil, false, fmt.Errorf("Chart.yaml has no dependencies list")
	}

	var target *yaml.Node
	for _, item := range depsNode.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		nameVal, _ := mapNodeValue(item, "name")
		if nameVal == workload {
			target = item
			break
		}
	}
	if target == nil && len(depsNode.Content) == 1 && depsNode.Content[0].Kind == yaml.MappingNode {
		target = depsNode.Content[0]
	}
	if target == nil {
		return nil, false, fmt.Errorf("dependency %q not found in Chart.yaml", workload)
	}

	changed := false
	if setMapNodeValue(target, "version", version) {
		changed = true
	}
	if strings.TrimSpace(repository) != "" && setMapNodeValue(target, "repository", repository) {
		changed = true
	}
	if !changed {
		return raw, false, nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&root); err != nil {
		return nil, false, err
	}
	if err := enc.Close(); err != nil {
		return nil, false, err
	}
	return buf.Bytes(), true, nil
}

func mapNodeValue(m *yaml.Node, key string) (string, bool) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1].Value, true
		}
	}
	return "", false
}

func setMapNodeValue(m *yaml.Node, key, val string) bool {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			if m.Content[i+1].Value == val {
				return false
			}
			m.Content[i+1].Value = val
			m.Content[i+1].Tag = "!!str"
			return true
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: val},
	)
	return true
}

func gitRun(ctx context.Context, dir string, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		trimmed := strings.TrimSpace(string(out))
		if trimmed != "" {
			return fmt.Errorf("%w: %s", err, trimmed)
		}
		return err
	}
	return nil
}

func gitPullRebasePush(ctx context.Context, dir string) error {
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if err := gitRun(ctx, dir, "-c", "rebase.autoStash=true", "pull", "--rebase", "-q"); err != nil {
			lastErr = fmt.Errorf("git pull --rebase in %s: %w", dir, err)
		} else if err := gitRun(ctx, dir, "push", "-q"); err == nil {
			return nil
		} else {
			lastErr = fmt.Errorf("git push in %s: %w", dir, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(1+rand.Intn(3)) * time.Second):
		}
	}
	return lastErr
}
