package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/bootstrap"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/local"
)

func newLocalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "local",
		Short: "Run a full Kamarkat platform instance locally on kind with Cilium (development only)",
		Long: `Manage local Cluster Parity Mode instances under ~/.kamarkat/local/<name>/.

Every instance runs its own kind cluster with Cilium CNI (kube-proxy disabled),
local container registry, rootless Gitea repository host, Apache-2.0 SeaweedFS S3
gateway, mkcert local TLS CA, and file-backed escrow. Intended strictly for local
development and parity testing.`,
	}
	cmd.AddCommand(
		newLocalUpCmd(),
		newLocalUpgradeCmd(),
		newLocalDownCmd(),
		newLocalStatusCmd(),
		newLocalResetCmd(),
		newLocalRunCmd(),
		newLocalTrustCmd(),
	)
	return cmd
}

func newLocalUpCmd() *cobra.Command {
	var (
		name          string
		gitopsDir     string
		platformDir   string
		bundleVersion string
		infraOnly     bool
	)

	cmd := &cobra.Command{
		Use:          "up",
		Short:        "Start or resume a local parity instance and bootstrap the platform",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			self, _ := os.Executable()
			opts := local.UpOptions{
				Name:          name,
				GitopsDir:     gitopsDir,
				PlatformDir:   platformDir,
				BundleVersion: bundleVersion,
				SelfBinary:    self,
				PrepareDay0: func(ctx context.Context, clusterName, kubeconfigPath string) error {
					return bootstrap.NewLocalProvider(clusterName, false).ProvisionDayZero(ctx, kubeconfigPath)
				},
			}
			if !infraOnly {
				opts.RunBootstrap = func(ctx context.Context, st *local.InstanceState, env []string) error {
					fmt.Printf("[local] Bootstrapping cluster %s (%s)...\n", st.MgmtClusterName, st.GitopsDir)
					c := localBootstrapCmd(ctx, self, st, env)
					return c.Run()
				}
			}
			st, err := local.Up(cmd.Context(), opts)
			if err != nil {
				return err
			}
			fmt.Printf("\n[local] ✓ Instance %q ready\n", st.Name)
			fmt.Printf("  Cluster:    %s (context kind-%s)\n", st.ClusterName, st.ClusterName)
			fmt.Printf("  Kubeconfig: %s\n", st.KubeconfigPath)
			fmt.Printf("  GitOps dir: %s (%s)\n", st.GitopsDir, st.GiteaHostURL)
			fmt.Printf("  Escrow:     %s (host dir: %s)\n", local.LogicalEscrowURL(st.Name), st.EscrowDir)
			fmt.Printf("  Registry:   localhost:%d\n", st.Ports.Registry)
			if st.Ports.HTTPS != 443 {
				fmt.Printf("  Browser:    run `kakt local trust --name %s` (installs mkcert CA and maps :443->:%d)\n", st.Name, st.Ports.HTTPS)
			}
			fmt.Printf("  Run cmds:   kakt local run --name %s -- <command>\n", st.Name)
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&name, "name", "default", "local instance name (isolates cluster, ports, state, escrow)")
	f.StringVar(&gitopsDir, "gitops-dir", "", "reuse an existing local provider box GitOps checkout")
	f.StringVar(&platformDir, "platform-dir", "", "platform checkout to package (defaults to working directory ancestor)")
	f.StringVar(&bundleVersion, "bundle-version", "", "platform bundle version (default packages the working tree as 0.0.0-dev.<sha>[.dirty])")
	f.BoolVar(&infraOnly, "infra-only", false, "provision kind, Cilium, Gitea, registry, SeaweedFS and box repo without running bootstrap")
	return cmd
}

func newLocalUpgradeCmd() *cobra.Command {
	var (
		name          string
		platformDir   string
		bundleVersion string
		force         bool
		dryRun        bool
	)

	cmd := &cobra.Command{
		Use:   "upgrade",
		Short: "Push the current working tree bundle and promote an existing local instance in place",
		Long: `Package your current platform working tree into the existing local instance's
OCI registry, update its GitOps registry declarations (bundleVersion,
environmentRevision, chartDigests), push to Gitea, and update state.json
without resetting or recreating the cluster.`,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := local.Upgrade(cmd.Context(), local.UpgradeOptions{
				Name:          name,
				PlatformDir:   platformDir,
				BundleVersion: bundleVersion,
				Force:         force,
				DryRun:        dryRun,
			})
			if err != nil {
				return err
			}
			if dryRun {
				fmt.Printf("dry run: would upgrade instance %q %s -> %s (repackaging working tree into local registry)\n",
					res.Instance, res.FromVersion, res.ToVersion)
				return nil
			}
			if res.FromVersion == res.ToVersion && len(res.UpdatedFiles) == 0 && !force {
				fmt.Printf("[local] Instance %q is already running %s (use --force to repackage and re-push)\n",
					res.Instance, res.ToVersion)
				return nil
			}
			fmt.Printf("[local] ✓ Upgraded %q %s -> %s (%d registry file(s) updated, committed=%v, pushed=%v)\n",
				res.Instance, res.FromVersion, res.ToVersion, len(res.UpdatedFiles), res.Committed, res.Pushed)
			fmt.Println("  Argo CD reconciles the updated charts from Gitea in place.")
			return nil
		},
	}

	f := cmd.Flags()
	f.StringVar(&name, "name", "default", "local instance name")
	f.StringVar(&platformDir, "platform-dir", "", "platform checkout to package (defaults to working directory ancestor)")
	f.StringVar(&bundleVersion, "bundle-version", "", "explicit bundle version (default packages the working tree as 0.0.0-dev.<sha>[.dirty])")
	f.BoolVar(&force, "force", false, "repackage and push even if bundleVersion matches state.json")
	f.BoolVar(&dryRun, "dry-run", false, "show version transition without packaging or pushing")
	return cmd
}

func newLocalDownCmd() *cobra.Command {
	var (
		name string
		all  bool
	)
	cmd := &cobra.Command{
		Use:          "down",
		Short:        "Tear down a local parity instance and remove all its state",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if all {
				if err := local.DownAll(cmd.Context()); err != nil {
					return err
				}
				fmt.Println("[local] ✓ All local instances removed")
				return nil
			}
			if err := local.Down(cmd.Context(), name); err != nil {
				return err
			}
			fmt.Printf("[local] ✓ Instance %q removed\n", name)
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&name, "name", "default", "local instance name to tear down")
	f.BoolVar(&all, "all", false, "tear down every local instance")
	return cmd
}

func newLocalStatusCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:          "status",
		Short:        "Show local parity instances, ports, and running containers",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			items, err := local.Status(cmd.Context(), name)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				fmt.Println("No local instances found.")
				return nil
			}
			for _, it := range items {
				st := it.State
				fmt.Printf("Instance: %s\n", st.Name)
				fmt.Printf("  Cluster:    %s (running=%v)\n", st.ClusterName, it.ClusterRunning)
				fmt.Printf("  Bundle:     %s\n", st.BundleVersion)
				fmt.Printf("  Registry:   localhost:%d (running=%v)\n", st.Ports.Registry, it.RegistryRunning)
				fmt.Printf("  Gitea:      %s (running=%v)\n", st.GiteaHostURL, it.GiteaRunning)
				fmt.Printf("  Ingress:    http=:%d https=:%d nodePorts=%d-%d\n",
					st.Ports.HTTP, st.Ports.HTTPS, st.Ports.NodePortStart, st.Ports.NodePortStart+local.NodePortCount-1)
				fmt.Printf("  Kubeconfig: %s\n", st.KubeconfigPath)
				fmt.Printf("  GitOps dir: %s\n", st.GitopsDir)
				fmt.Printf("  Escrow URL: %s\n", local.LogicalEscrowURL(st.Name))
				fmt.Printf("  Escrow dir: %s\n", st.EscrowDir)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "filter status to one instance name")
	return cmd
}

func newLocalResetCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:          "reset",
		Short:        "Tear down a local instance and clean all persisted state so the next `up` starts fresh",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := local.Down(cmd.Context(), name); err != nil {
				return err
			}
			fmt.Printf("[local] ✓ Instance %q reset cleanly. Re-create it with:\n  kakt local up --name %s\n", name, name)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "default", "local instance name to reset")
	return cmd
}

func newLocalRunCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:          "run -- <command> [args...]",
		Short:        "Execute a command with an instance's KUBECONFIG, escrow, and repo environment",
		Args:         cobra.MinimumNArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := local.ValidateInstanceName(name); err != nil {
				return err
			}
			dir, err := local.InstanceDir(name)
			if err != nil {
				return err
			}
			st, err := local.LoadState(dir)
			if err != nil {
				return err
			}
			if st == nil {
				return fmt.Errorf("local instance %q does not exist; start it with:\n  kakt local up --name %s", name, name)
			}
			c := exec.CommandContext(cmd.Context(), args[0], args[1:]...)
			c.Env = local.BuildInstanceEnv(st)
			c.Stdin = os.Stdin
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
			return c.Run()
		},
	}
	cmd.Flags().StringVar(&name, "name", "default", "local instance name")
	return cmd
}

func newLocalTrustCmd() *cobra.Command {
	var name string

	cmd := &cobra.Command{
		Use:          "trust",
		Short:        "Install host trust (mkcert CA, local ingress port redirects) for a local instance",
		Long:         "Configure host-side trust that requires elevated/interactive privileges (installing the mkcert CA into the system trust store and forwarding 127.0.0.1:80/443 to unprivileged local ingress ports).",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := local.TrustCA(cmd.Context(), name); err != nil {
				return err
			}
			if err := local.TrustPorts(cmd.Context(), name); err != nil {
				return err
			}
			fmt.Printf("\n[local] ✓ Host trust ready for %q — open:\n", name)
			fmt.Println("  https://grafana.localtest.me")
			fmt.Println("  https://argocd.localtest.me")
			fmt.Println("  https://id.localtest.me")
			return nil
		},
	}
	cmd.PersistentFlags().StringVar(&name, "name", "default", "local instance name")
	cmd.AddCommand(
		newLocalTrustCACmd(&name),
		newLocalTrustPortsCmd(&name),
	)
	return cmd
}

func newLocalTrustCACmd(name *string) *cobra.Command {
	return &cobra.Command{
		Use:          "ca",
		Short:        "Install an instance's mkcert root CA into the host trust store",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return local.TrustCA(cmd.Context(), *name)
		},
	}
}

func newLocalTrustPortsCmd(name *string) *cobra.Command {
	var remove bool
	cmd := &cobra.Command{
		Use:          "ports",
		Short:        "Forward 127.0.0.1:80/443 to an instance's unprivileged ingress ports (macOS pf)",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if remove {
				return local.UntrustPorts(cmd.Context())
			}
			return local.TrustPorts(cmd.Context(), *name)
		},
	}
	cmd.Flags().BoolVar(&remove, "remove", false, "remove kamarkat's loopback port-forwarding anchor")
	return cmd
}

// localBootstrapCmd constructs the `kakt bootstrap` child process without
// overriding Dir: development builds resolve Day-0 scripts from the caller's
// kamarkat checkout working directory, while --gitops-dir selects the box repo.
func localBootstrapCmd(ctx context.Context, self string, st *local.InstanceState, env []string) *exec.Cmd {
	c := exec.CommandContext(ctx, self, "bootstrap",
		"--gitops-dir", st.GitopsDir,
		"--cluster", st.MgmtClusterName,
	)
	c.Env = append(append([]string(nil), env...), "BOOTSTRAP_CONTEXT=kind-"+st.ClusterName)
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	return c
}
