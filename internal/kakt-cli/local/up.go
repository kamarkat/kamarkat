package local

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/binaries"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/capi"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/constants"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/tenant"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/versions"
	"github.com/kamarkat/kamarkat/internal/platform/escrow"
)

// UpOptions parameterizes `kakt local up`.
type UpOptions struct {
	Name          string
	GitopsDir     string
	PlatformDir   string
	BundleVersion string
	PrepareDay0   func(ctx context.Context, clusterName, kubeconfigPath string) error
	RunBootstrap  func(ctx context.Context, st *InstanceState, env []string) error
	SelfBinary    string
}

// LocalBundleRegistry returns the cluster-local Service OCI registry address
// (no scheme) where the local instance's packaged bundle charts are stored.
func LocalBundleRegistry(instanceName string) string {
	return fmt.Sprintf("%s:%d/charts", LocalRegistryServiceHost(), LocalRegistryServicePort)
}

// LogicalEscrowURL returns the host-independent logical escrow URL for instance name.
func LogicalEscrowURL(instanceName string) string {
	return escrow.LogicalFileURLPrefix + instanceName
}

// Tools holds resolved pinned binary paths for local parity mode.
type Tools struct {
	Kind   string
	Cilium string
	Mkcert string
}

// EnsureTools resolves or downloads pinned `kind`, `cilium`, and `mkcert` binaries.
func EnsureTools(ctx context.Context) (*Tools, error) {
	km, err := binaries.NewKindManager()
	if err != nil {
		return nil, err
	}
	if err := km.EnsureInstalled(ctx); err != nil {
		return nil, err
	}
	cm, err := binaries.NewCiliumManager()
	if err != nil {
		return nil, err
	}
	if err := cm.EnsureInstalled(ctx); err != nil {
		return nil, err
	}
	mm, err := binaries.NewMkcertManager()
	if err != nil {
		return nil, err
	}
	if err := mm.EnsureInstalled(ctx); err != nil {
		return nil, err
	}
	return &Tools{
		Kind:   km.GetPath(),
		Cilium: cm.GetPath(),
		Mkcert: mm.GetPath(),
	}, nil
}

// Up brings up or resumes a local parity instance under `~/.kamarkat/local/<name>/` (C8).
func Up(ctx context.Context, opts UpOptions) (*InstanceState, error) {
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = "default"
	}
	if err := ValidateInstanceName(name); err != nil {
		return nil, err
	}

	tools, err := EnsureTools(ctx)
	if err != nil {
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

	externalGitops := strings.TrimSpace(opts.GitopsDir) != ""
	var absGitops string
	if externalGitops {
		absGitops, err = filepath.Abs(opts.GitopsDir)
		if err != nil {
			return nil, fmt.Errorf("resolve --gitops-dir: %w", err)
		}
		box, err := tenant.DiscoverBox(absGitops)
		if err != nil {
			return nil, fmt.Errorf("read box at %s: %w", absGitops, err)
		}
		if box.Decl.Provider != constants.ProviderLocal {
			return nil, fmt.Errorf("--gitops-dir %s declares provider %q, expected %q",
				absGitops, box.Decl.Provider, constants.ProviderLocal)
		}
	}

	existing, err := LoadState(instanceDir)
	if err != nil {
		return nil, err
	}
	bundleVer := strings.TrimSpace(opts.BundleVersion)
	if bundleVer == versions.DevelopmentBundle {
		return nil, fmt.Errorf("raw-Git %q mode is retired; omit --bundle-version to package the working tree into the local OCI registry", versions.DevelopmentBundle)
	}
	platformDir := ""
	needsLocalPackage := false
	if bundleVer == "" {
		var rerr error
		platformDir, rerr = resolvePlatformDir(opts.PlatformDir)
		if rerr != nil {
			return nil, rerr
		}
		bundleVer, rerr = ComputeDevBundleVersion(ctx, platformDir)
		if rerr != nil {
			return nil, rerr
		}
		needsLocalPackage = true
	}
	desired := ConfigInput{
		BundleVersion:  bundleVer,
		ExternalGitops: externalGitops,
		GitopsDir:      absGitops,
	}
	if err := ValidateWarmReuse(existing, desired); err != nil {
		return nil, err
	}

	st := existing
	if st == nil {
		allStates, err := ListStates()
		if err != nil {
			return nil, err
		}
		ports, err := AllocatePorts(allStates, name == "default")
		if err != nil {
			return nil, err
		}
		gitopsDir := absGitops
		if gitopsDir == "" {
			gitopsDir = filepath.Join(instanceDir, "gitops")
		}
		st = &InstanceState{
			Name:           name,
			ClusterName:    ClusterName(name),
			BundleVersion:  bundleVer,
			ConfigHash:     desired.CanonicalHash(),
			GitopsDir:      gitopsDir,
			ExternalGitops: externalGitops,
			EscrowDir:      filepath.Join(instanceDir, "escrow"),
			KubeconfigPath: filepath.Join(instanceDir, "kubeconfig"),
			StorageDir:     filepath.Join(instanceDir, "storage"),
			Ports:          ports,
			GiteaUser:      "kamarkat",
			GiteaPassword:  "kamarkat-local-password",
			S3AccessKey:    "kamarkat-local-s3",
			S3SecretKey:    "kamarkat-local-s3-secret",
		}
		if err := SaveState(instanceDir, st); err != nil {
			return nil, err
		}
	}

	if err := os.MkdirAll(st.EscrowDir, 0o700); err != nil {
		return nil, fmt.Errorf("create escrow dir: %w", err)
	}

	fmt.Printf("[local] Ensuring kind cluster %s...\n", st.ClusterName)
	err = EnsureCluster(ctx, tools.Kind, st.ClusterName, st.KubeconfigPath, ClusterConfigParams{
		InstanceName:   st.Name,
		NodeImage:      PinnedNodeImage,
		StorageHostDir: st.StorageDir,
		EscrowHostDir:  st.EscrowDir,
		HTTPPort:       st.Ports.HTTP,
		HTTPSPort:      st.Ports.HTTPS,
		NodePortStart:  st.Ports.NodePortStart,
	})
	if err != nil {
		if existing == nil {
			_ = os.Remove(StateFilePath(instanceDir))
		}
		return nil, err
	}

	fmt.Printf("[local] Ensuring local TLS registry on localhost:%d...\n", st.Ports.Registry)
	tlsFiles, err := EnsureRegistry(ctx, tools.Kind, st.ClusterName, instanceDir, st.Name, st.Ports.Registry, st.KubeconfigPath)
	if err != nil {
		return nil, err
	}
	if needsLocalPackage {
		fmt.Printf("[local] Packaging working tree as %s and pushing to localhost:%d...\n", bundleVer, st.Ports.Registry)
		digests, perr := PackageAndPushLocalBundle(ctx, platformDir, bundleVer, st.Ports.Registry, tlsFiles.CACertPath)
		if perr != nil {
			return nil, perr
		}
		st.BundleRegistry = LocalBundleRegistry(st.Name)
		st.ChartDigests = digests
		if err := SaveState(instanceDir, st); err != nil {
			return nil, err
		}
	} else if st.BundleRegistry == "" {
		st.BundleRegistry = "ghcr.io/kamarkat/charts"
	}
	if err := exec.CommandContext(ctx, "kubectl", "--kubeconfig", st.KubeconfigPath,
		"-n", "platform-ops", "get", "deployment", "argocd-server").Run(); err == nil {
		if err := EnsureArgoCDRegistryTrust(ctx, st.KubeconfigPath, LocalRegistryServiceHost(), tlsFiles.CACertPEM); err != nil {
			return nil, err
		}
	}

	fmt.Printf("[local] Ensuring Gitea repository host on 127.0.0.1:%d...\n", st.Ports.Gitea)
	giteaEp, err := EnsureGitea(ctx, st.Name, instanceDir, st.Ports.Gitea, st.GiteaUser, st.GiteaPassword, st.GiteaToken)
	if err != nil {
		return nil, err
	}
	st.GiteaHostURL = giteaEp.HostURL
	st.GiteaClusterURL = giteaEp.ClusterURL
	st.GiteaUser = giteaEp.AdminUser
	st.GiteaPassword = giteaEp.AdminPassword
	st.GiteaToken = giteaEp.APIToken
	st.S3Endpoint = fmt.Sprintf("http://127.0.0.1:%d", st.Ports.SeaweedS3NodePort)
	if err := SaveState(instanceDir, st); err != nil {
		return nil, err
	}

	fmt.Println("[local] Reconciling selectorless Services & EndpointSlices for registry and Gitea...")
	if err := ReconcileLocalExternalServices(ctx, st.KubeconfigPath, st.Name); err != nil {
		return nil, err
	}

	if opts.PrepareDay0 != nil {
		fmt.Printf("[local] Ensuring Cilium CNI & local-path storage on %s...\n", st.ClusterName)
		if err := opts.PrepareDay0(ctx, st.ClusterName, st.KubeconfigPath); err != nil {
			return nil, err
		}
	}

	fmt.Println("[local] Ensuring cert-manager & mkcert CA ClusterIssuer...")
	cmInstaller := &capi.OperatorInstaller{
		Kubeconfig: st.KubeconfigPath,
		Context:    "kind-" + st.ClusterName,
	}
	if err := cmInstaller.EnsureCertManager(ctx); err != nil {
		return nil, fmt.Errorf("ensure cert-manager: %w", err)
	}
	if err := EnsureMkcertCA(ctx, tools.Mkcert, instanceDir, st.ClusterName, st.KubeconfigPath); err != nil {
		return nil, err
	}

	fmt.Println("[local] Ensuring Apache-2.0 SeaweedFS S3 in platform-local-infra...")
	if err := EnsureSeaweedFS(ctx, st.KubeconfigPath, st.S3AccessKey, st.S3SecretKey, st.Ports.SeaweedS3NodePort); err != nil {
		return nil, err
	}
	if err := ReconcileLocalSpokeBridgeCRS(ctx, st.KubeconfigPath, st.Name, st.ClusterName, st.Ports.SeaweedS3NodePort); err != nil {
		return nil, err
	}

	env := BuildInstanceEnv(st)

	if !st.ExternalGitops {
		if err := ensureInstanceBoxInitialized(ctx, st, opts.SelfBinary, env); err != nil {
			return nil, err
		}
	}
	if err := syncBoxMetadataToState(instanceDir, st); err != nil {
		return nil, err
	}
	if err := EnsureLocalCustody(ctx, st.EscrowDir, st.Name, st.KubeconfigPath); err != nil {
		return nil, err
	}
	env = BuildInstanceEnv(st)

	if opts.RunBootstrap != nil {
		if err := opts.RunBootstrap(ctx, st, env); err != nil {
			return nil, err
		}
	}
	return st, nil
}

func ensureInstanceBoxInitialized(ctx context.Context, st *InstanceState, kaktBin string, env []string) error {
	boxYAML := filepath.Join(st.GitopsDir, tenant.RegistryDir, "box.yaml")
	if !fileExists(boxYAML) {
		fmt.Printf("[local] Initializing GitOps repository in %s via Gitea (%s)...\n", st.GitopsDir, st.GiteaHostURL)
		args := []string{
			"box", "init",
			"--tenant", st.Name,
			"--git-org", st.GiteaUser + "-org",
			"--domain", "localtest.me",
			"--preview-domain", "preview.localtest.me",
			"--provider", constants.ProviderLocal,
			"--region", "local",
			"--workers", "0",
			"--bundle-version", st.BundleVersion,
			"--repo-host", st.GiteaHostURL,
			"--repo-cluster-url", st.GiteaClusterURL,
			"--repo-host-user", st.GiteaUser,
			"--alert-email", "platform@localtest.me",
			"--local-s3-endpoint", st.S3Endpoint,
			"--gitops-token", st.GiteaToken,
			"--escrow-url", LogicalEscrowURL(st.Name),
			"--escrow-project-id", st.Name,
			"--escrow-client-id", "local",
			"--escrow-client-secret", "local",
			"--out", st.GitopsDir,
			"--no-prompt",
			"--no-browser",
		}
		if st.BundleRegistry != "" {
			args = append(args, "--bundle-registry", st.BundleRegistry)
		}
		if len(st.ChartDigests) > 0 {
			keys := make([]string, 0, len(st.ChartDigests))
			for k := range st.ChartDigests {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				args = append(args, "--chart-digest", fmt.Sprintf("%s=%s", k, st.ChartDigests[k]))
			}
		}
		if err := runKaktSubcommand(ctx, kaktBin, "", env, args...); err != nil {
			return fmt.Errorf("box init: %w", err)
		}
	}

	box, err := tenant.DiscoverBox(st.GitopsDir)
	if err != nil {
		return fmt.Errorf("discover local box: %w", err)
	}
	if len(box.Management) == 0 {
		fmt.Printf("[local] Declaring management cluster for box %s...\n", box.ID)
		if err := runKaktSubcommand(ctx, kaktBin, st.GitopsDir, env,
			"tenant", "add-management",
			"--gitops-dir", st.GitopsDir,
			"--workers", "0",
		); err != nil {
			return fmt.Errorf("tenant add-management: %w", err)
		}
	}
	return ensureRegistryClustersPushed(ctx, st.GitopsDir)
}

// ensureRegistryClustersPushed commits and pushes registry/clusters declarations
// to origin so ArgoCD sees values.yaml and root.yaml when the seed renders.
func ensureRegistryClustersPushed(ctx context.Context, gitopsDir string) error {
	clustersDir := filepath.Join(gitopsDir, tenant.RegistryDir, "clusters")
	if _, err := os.Stat(clustersDir); os.IsNotExist(err) {
		return nil
	}
	git := func(args ...string) ([]byte, error) {
		c := exec.CommandContext(ctx, "git", args...)
		c.Dir = gitopsDir
		return c.CombinedOutput()
	}
	if out, err := git("add", filepath.Join(tenant.RegistryDir, "clusters")); err != nil {
		return fmt.Errorf("git add registry/clusters in %s: %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
	}
	if _, err := git("diff", "--cached", "--quiet"); err != nil {
		if out, err := git(
			"-c", "user.name=kakt local",
			"-c", "user.email=local@kamarkat.invalid",
			"commit", "-m", "chore(local): declare management cluster [skip ci]",
		); err != nil {
			return fmt.Errorf("git commit registry/clusters in %s: %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
		}
	}
	// Push if unpushed commits exist (covers both newly committed and interrupted runs).
	aheadOut, aheadErr := git("rev-list", "--count", "@{u}..HEAD")
	if aheadErr != nil || strings.TrimSpace(string(aheadOut)) != "0" {
		if out, err := git("push"); err != nil {
			return fmt.Errorf("git push registry/clusters from %s: %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
		}
		fmt.Printf("[local] ✓ Pushed cluster declaration from %s to origin\n", gitopsDir)
	}
	return nil
}

func syncBoxMetadataToState(instanceDir string, st *InstanceState) error {
	box, err := tenant.DiscoverBox(st.GitopsDir)
	if err != nil {
		return fmt.Errorf("discover box in %s: %w", st.GitopsDir, err)
	}
	st.BoxID = box.ID
	if len(box.Management) > 0 {
		st.MgmtClusterName = box.Management[0]
	}
	return SaveState(instanceDir, st)
}

func runKaktSubcommand(ctx context.Context, kaktBin, dir string, env []string, args ...string) error {
	if kaktBin == "" {
		var err error
		kaktBin, err = os.Executable()
		if err != nil {
			return err
		}
	}
	cmd := exec.CommandContext(ctx, kaktBin, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// BuildInstanceEnv returns the process environment pointing kubectl, GitOps,
// SeaweedFS S3, and file-backed escrow at this local instance.
func BuildInstanceEnv(st *InstanceState) []string {
	overrides := map[string]string{
		"KUBECONFIG":                    st.KubeconfigPath,
		"ESCROW_PROVIDER_URL":           LogicalEscrowURL(st.Name),
		escrow.LocalEscrowDirEnv:        st.EscrowDir,
		"ESCROW_PROVIDER_PROJECT_ID":    st.Name,
		"ESCROW_PROVIDER_CLIENT_ID":     "local",
		"ESCROW_PROVIDER_CLIENT_SECRET": "local",
		"GITOPS_REPO_WRITE_TOKEN":       st.GiteaToken,
		"S3_ACCESS_KEY_ID":              st.S3AccessKey,
		"S3_SECRET_ACCESS_KEY":          st.S3SecretKey,
		"GRAFANA_IRM_ALERTMANAGER_URL":  "http://127.0.0.1:0/alertmanager",
		"GRAFANA_IRM_HEARTBEAT_URL":     "http://127.0.0.1:0/heartbeat",
		"IDENTITY_PROVIDER_SMTP_URL":    "smtp://local:local@127.0.0.1:25",
	}
	if dir, err := InstanceDir(st.Name); err == nil {
		overrides["KAKT_LOCAL_REGISTRY_CA"] = filepath.Join(RegistryCADir(dir), "ca.crt")
		overrides["KAKT_LOCAL_REGISTRY_HOST"] = LocalRegistryServiceHost()
		if st.Ports.Registry > 0 {
			overrides["KAKT_LOCAL_REGISTRY_PORT"] = strconv.Itoa(st.Ports.Registry)
		}
	}
	var env []string
	for _, entry := range os.Environ() {
		k, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[k]; replaced {
			continue
		}
		env = append(env, entry)
	}
	for k, v := range overrides {
		if v != "" {
			env = append(env, k+"="+v)
		}
	}
	return env
}

// Down destroys a single local instance (kind cluster, Gitea, registry, and
// instance directory) leaving no residual containers or local files.
func Down(ctx context.Context, name string) error {
	if strings.TrimSpace(name) == "" {
		name = "default"
	}
	if err := ValidateInstanceName(name); err != nil {
		return err
	}
	instanceDir, err := InstanceDir(name)
	if err != nil {
		return err
	}
	lock, err := AcquireLock(instanceDir)
	if err != nil {
		return err
	}
	defer lock.Release()

	st, _ := LoadState(instanceDir)
	clusterName := ClusterName(name)
	kubeconfigPath := filepath.Join(instanceDir, "kubeconfig")
	if st != nil && st.ClusterName != "" {
		clusterName = st.ClusterName
	}

	kindBin := "kind"
	if km, kerr := binaries.NewKindManager(); kerr == nil {
		if kerr := km.EnsureInstalled(ctx); kerr == nil {
			kindBin = km.GetPath()
		}
	}

	var errs []string
	if exists, _ := ClusterExists(ctx, kindBin, clusterName); exists {
		if err := DeleteCluster(ctx, kindBin, clusterName, kubeconfigPath); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if err := TeardownSubstitutes(ctx, name); err != nil {
		errs = append(errs, err.Error())
	}

	// Remove finalized hub kubeconfig copy under ~/.kamarkat/run/kubeconfig/ if created.
	if home, herr := KamarkatHome(); herr == nil {
		if st != nil && st.MgmtClusterName != "" {
			_ = os.Remove(filepath.Join(home, "run", "kubeconfig", st.MgmtClusterName+".kubeconfig"))
		}
		_ = os.Remove(filepath.Join(home, "run", "kubeconfig", clusterName+".kubeconfig"))
	}

	// Unlock before removing instanceDir cleanly.
	lock.Release()
	if err := os.RemoveAll(instanceDir); err != nil {
		errs = append(errs, fmt.Sprintf("remove %s: %v", instanceDir, err))
	}

	if len(errs) > 0 {
		return fmt.Errorf("local down (%s): %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// DownAll tears down every persisted local instance.
func DownAll(ctx context.Context) error {
	states, err := ListStates()
	if err != nil {
		return err
	}
	var errs []string
	for _, st := range states {
		if err := Down(ctx, st.Name); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

// InstanceStatus summarizes live container/cluster status for an instance.
type InstanceStatus struct {
	State           *InstanceState
	ClusterRunning  bool
	RegistryRunning bool
	GiteaRunning    bool
}

// Status reports live state for one named instance (or all instances if name == "").
func Status(ctx context.Context, name string) ([]InstanceStatus, error) {
	var states []*InstanceState
	if name != "" {
		dir, err := InstanceDir(name)
		if err != nil {
			return nil, err
		}
		st, err := LoadState(dir)
		if err != nil {
			return nil, err
		}
		if st == nil {
			return nil, fmt.Errorf("local instance %q does not exist", name)
		}
		states = []*InstanceState{st}
	} else {
		var err error
		states, err = ListStates()
		if err != nil {
			return nil, err
		}
	}

	out := make([]InstanceStatus, 0, len(states))
	for _, st := range states {
		cpRunning, _, _ := inspectDockerContainer(ctx, ControlPlaneContainer(st.ClusterName))
		regRunning, _, _ := inspectDockerContainer(ctx, RegistryContainerName(st.Name))
		giteaRunning, _, _ := inspectDockerContainer(ctx, GiteaContainerName(st.Name))
		out = append(out, InstanceStatus{
			State:           st,
			ClusterRunning:  cpRunning,
			RegistryRunning: regRunning,
			GiteaRunning:    giteaRunning,
		})
	}
	return out, nil
}
