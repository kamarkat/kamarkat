package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/emulator"
)

func newEmuCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "emu",
		Short: "Run the local Kamarkat Emulator in Agent Sandbox Mode (zero Docker)",
		Long: "Run an isolated or shared local Kamarkat Emulator process backed by envtest\n" +
			"(kube-apiserver + etcd), Kamarkat's real Go operators, and sandboxed\n" +
			"capability contracts without Docker, Kind, or k3d.",
	}
	cmd.AddCommand(
		newEmuRunCmd(),
		newEmuUpCmd(),
		newEmuRestartCmd(),
		newEmuEnsureCmd(),
		newEmuDownCmd(),
		newEmuStatusCmd(),
		newEmuEnvCmd(),
		newEmuServeCmd(),
		newEmuFetchCmd(),
		newEmuWebhookCmd(),
		newEmuCheckProjectCmd(),
		newEmuInstallSkillCmd(),
		newEmuFindPortCmd(),
		newEmuAnalyticsCmd(),
		newEmuTokenCmd(),
		newEmuAppCmd(),
		newEmuModeCmd(),
		newEmuURLsCmd(),
		newEmuLogsCmd(),
		newEmuDBCmd(),
		newEmuGitHubCmd(),
		newEmuSandboxCmd(),
		newEmuApplyCmd(),
		newEmuSnapshotCmd(),
		newEmuBackupCmd(),
		newEmuPurgeCmd(),
	)
	return cmd
}

func newEmuRunCmd() *cobra.Command {
	var cfgPath, mode string
	var portSpecs []string
	var strictCensus bool
	c := &cobra.Command{
		Use:   "run [-- cmd args...]",
		Short: "Start an isolated ephemeral emulator, run a command against it, and tear down",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("usage: kakt emu run [--config file] [--mode release|source] -- <command> [args...]")
			}
			cfg, err := emulator.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			if err := applyRunOverrides(&cfg, mode, portSpecs); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			emu, err := emulator.Start(ctx, cfg, "")
			if err != nil {
				return err
			}
			stateDir := emu.Descriptor.StateDir
			defer func() {
				_ = emu.Stop()
				_ = os.RemoveAll(stateDir)
			}()

			runErr := runCommandWithEmuEnv(ctx, emu.Descriptor, args)
			census, cErr := emu.Census(context.Background())
			if cErr == nil && !census.Clean {
				fmt.Fprintf(os.Stderr, "kakt emu census: leaked resources detected: jobs=%v previews=%v activeProcs=%d\n",
					census.EphemeralJobs, census.PreviewAccess, census.ActiveProcs)
				if strictCensus && runErr == nil {
					return fmt.Errorf("resource leak census failed")
				}
			}
			return runErr
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml")
	c.Flags().StringVar(&mode, "mode", "", "App artifact mode (release | source)")
	c.Flags().StringArrayVar(&portSpecs, "port", nil, "Reserve an available port exported as NAME (format NAME=PORT, repeatable)")
	c.Flags().BoolVar(&strictCensus, "strict-census", false, "Fail if resources remain uncleaned after command exit")
	return c
}

func newEmuUpCmd() *cobra.Command {
	var cfgPath, name, mode string
	var portSpecs []string
	var useWorktree, fresh, strictFresh bool
	c := &cobra.Command{
		Use:   "up",
		Short: "Start or reuse a persistent warm kakt emu background process",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, reused, err := ensureDaemon(cmd.Context(), resolvedName, cfgPath, mode, portSpecs, fresh)
			if err != nil {
				return err
			}
			if sErr := warnOrFailStaleApps(os.Stderr, desc, strictFresh); sErr != nil {
				return sErr
			}
			out, _ := json.MarshalIndent(map[string]any{
				"reused":   reused,
				"instance": desc,
			}, "", "  ")
			fmt.Println(string(out))
			return nil
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml")
	c.Flags().StringVar(&mode, "mode", "", "App artifact mode (release | source)")
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().StringArrayVar(&portSpecs, "port", nil, "Reserve an available port exported as NAME (format NAME=PORT, repeatable)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&fresh, "fresh", false, "Discard retained instance state on cold start instead of resuming")
	c.Flags().BoolVar(&strictFresh, "strict-fresh", false, "Fail if any release-mode app has source files newer than its built artifact")
	return c
}

func newEmuRestartCmd() *cobra.Command {
	var cfgPath, name, mode string
	var portSpecs []string
	var useWorktree, strictFresh bool
	c := &cobra.Command{
		Use:   "restart",
		Short: "Stop a running kakt emu process (retaining state) and start it again",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptorOrOrphan(resolvedName)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					if !cmd.Flags().Changed("name") && !useWorktree && resolvedName == "default" {
						if others, lErr := emulator.ListDescriptors(); lErr == nil {
							if dErr := formatAmbiguousDownError(cmd.Context(), resolvedName, others); dErr != nil {
								return dErr
							}
						}
					}
				} else {
					return err
				}
			} else {
				if cfgPath == "" {
					cfgPath = desc.ConfigFile
				}
				if mode == "" {
					mode = desc.Mode
				}
				if sErr := emulator.StopProcess(desc); sErr != nil {
					return sErr
				}
			}
			newDesc, _, err := ensureDaemon(cmd.Context(), resolvedName, cfgPath, mode, portSpecs, false)
			if err != nil {
				return err
			}
			if sErr := warnOrFailStaleApps(os.Stderr, newDesc, strictFresh); sErr != nil {
				return sErr
			}
			out, _ := json.MarshalIndent(map[string]any{
				"restarted": true,
				"instance":  newDesc,
			}, "", "  ")
			fmt.Println(string(out))
			return nil
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml (defaults to running instance's config)")
	c.Flags().StringVar(&mode, "mode", "", "App artifact mode (release | source; defaults to running instance's mode)")
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().StringArrayVar(&portSpecs, "port", nil, "Reserve an available port exported as NAME (format NAME=PORT, repeatable)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&strictFresh, "strict-fresh", false, "Fail if any release-mode app has source files newer than its built artifact")
	return c
}

func newEmuEnsureCmd() *cobra.Command {
	var cfgPath, name, mode string
	var portSpecs []string
	var restore, useWorktree, fresh, strictFresh bool
	c := &cobra.Command{
		Use:   "ensure [-- cmd args...]",
		Short: "Attach to an existing warm kakt emu process (or start one) and run a command",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("usage: kakt emu ensure [--name dev | --worktree] [--config file] [--mode release|source] -- <command> [args...]")
			}
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, _, err := ensureDaemon(cmd.Context(), resolvedName, cfgPath, mode, portSpecs, fresh)
			if err != nil {
				return err
			}
			if sErr := warnOrFailStaleApps(os.Stderr, desc, strictFresh); sErr != nil {
				return sErr
			}
			if restore {
				req, _ := http.NewRequestWithContext(cmd.Context(), http.MethodPost, desc.Endpoints.Control+"/__emu/restore", nil)
				resp, rErr := http.DefaultClient.Do(req)
				if rErr != nil {
					return fmt.Errorf("restoring emulator snapshot: %w", rErr)
				}
				_ = resp.Body.Close()
			}
			return runCommandWithEmuEnv(cmd.Context(), desc, args)
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml")
	c.Flags().StringVar(&mode, "mode", "", "App artifact mode (release | source)")
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().StringArrayVar(&portSpecs, "port", nil, "Reserve an available port exported as NAME (format NAME=PORT, repeatable)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&restore, "restore", false, "Restore snapshot / reset state before running command")
	c.Flags().BoolVar(&fresh, "fresh", false, "Discard retained instance state on cold start instead of resuming")
	c.Flags().BoolVar(&strictFresh, "strict-fresh", false, "Fail if any release-mode app has source files newer than its built artifact")
	return c
}

func newEmuDownCmd() *cobra.Command {
	var name string
	var all, useWorktree, purge bool
	c := &cobra.Command{
		Use:   "down",
		Short: "Stop a running background kakt emu process (retaining databases, GitHub, analytics, and workspaces by default)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			base, _ := emulator.BaseStateDir()
			if all {
				list, err := emulator.ListDescriptorsIncludingOrphans()
				if err != nil {
					return err
				}
				for _, d := range list {
					_ = emulator.StopProcess(d)
					if purge && d.StateDir != "" {
						_ = os.RemoveAll(d.StateDir)
					}
					fmt.Printf("stopped %s (pid=%d, purged=%v)\n", d.Name, d.PID, purge)
				}
				if purge && base != "" {
					_ = os.RemoveAll(filepath.Join(base, "data"))
				}
				return nil
			}
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptorOrOrphan(resolvedName)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					if !cmd.Flags().Changed("name") && !useWorktree && resolvedName == "default" {
						if others, lErr := emulator.ListDescriptors(); lErr == nil {
							if dErr := formatAmbiguousDownError(cmd.Context(), resolvedName, others); dErr != nil {
								return dErr
							}
						}
					}
					if purge && base != "" {
						_ = os.RemoveAll(filepath.Join(base, "data", resolvedName))
						fmt.Printf("purged stopped instance %q state\n", resolvedName)
						return nil
					}
					fmt.Printf("instance %q is not running\n", resolvedName)
					return nil
				}
				return err
			}
			if err := emulator.StopProcess(desc); err != nil {
				return err
			}
			if purge && desc.StateDir != "" {
				_ = os.RemoveAll(desc.StateDir)
			}
			fmt.Printf("stopped %s (pid=%d, purged=%v)\n", desc.Name, desc.PID, purge)
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&all, "all", false, "Stop all running instances")
	c.Flags().BoolVar(&purge, "purge", false, "Explicitly delete retained instance state directories after stopping")
	return c
}

func newEmuPurgeCmd() *cobra.Command {
	var name string
	var all, force, useWorktree bool
	c := &cobra.Command{
		Use:   "purge",
		Short: "Explicitly remove retained on-disk state for stopped (or --force stopped) instances",
		RunE: func(cmd *cobra.Command, _ []string) error {
			base, err := emulator.BaseStateDir()
			if err != nil {
				return err
			}
			dataRoot := filepath.Join(base, "data")
			if all {
				list, lErr := emulator.ListDescriptors()
				if lErr == nil {
					for _, d := range list {
						if emulator.IsAlive(cmd.Context(), d) {
							if !force {
								return fmt.Errorf("instance %q (pid=%d) is still running; stop it with `kakt emu down --all --purge` or pass --force", d.Name, d.PID)
							}
							_ = emulator.StopProcess(d)
						}
						_ = emulator.RemoveDescriptor(d.Name)
					}
				}
				if err := os.RemoveAll(dataRoot); err != nil {
					return err
				}
				fmt.Println("purged all emulator instance state")
				return nil
			}
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			if desc, lErr := emulator.LoadDescriptor(resolvedName); lErr == nil {
				if emulator.IsAlive(cmd.Context(), desc) {
					if !force {
						return fmt.Errorf("instance %q (pid=%d) is still running; stop it with `kakt emu down --name %s --purge` or pass --force", resolvedName, desc.PID, resolvedName)
					}
					_ = emulator.StopProcess(desc)
				}
				_ = emulator.RemoveDescriptor(resolvedName)
			}
			stateDir := filepath.Join(dataRoot, resolvedName)
			if err := os.RemoveAll(stateDir); err != nil {
				return err
			}
			fmt.Printf("purged state for instance %q (%s)\n", resolvedName, stateDir)
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().BoolVar(&all, "all", false, "Purge state for all instances")
	c.Flags().BoolVar(&force, "force", false, "Stop running instances before purging state")
	return c
}

func newEmuStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "List running kakt emu instances and their endpoints",
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := emulator.ListDescriptorsIncludingOrphans()
			if err != nil {
				return err
			}
			type item struct {
				Alive    bool                        `json:"alive"`
				Instance emulator.InstanceDescriptor `json:"instance"`
			}
			var out []item
			for _, d := range list {
				alive := emulator.IsAlive(cmd.Context(), d)
				if alive {
					if live, lErr := fetchLiveDescriptor(cmd.Context(), d); lErr == nil {
						d = live
					}
					_ = warnOrFailStaleApps(os.Stderr, d, false)
				}
				out = append(out, item{Alive: alive, Instance: d})
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
}

func newEmuEnvCmd() *cobra.Command {
	var name string
	var useWorktree bool
	c := &cobra.Command{
		Use:   "env",
		Short: "Print shell export statements for attaching to an existing kakt emu instance",
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptorOrOrphan(resolvedName)
			if err != nil {
				return fmt.Errorf("loading instance %q: %w", resolvedName, err)
			}
			if !emulator.IsAlive(cmd.Context(), desc) {
				return fmt.Errorf("instance %q (pid=%d) is not healthy", resolvedName, desc.PID)
			}
			envMap := emulator.EnvMap(desc)
			keys := make([]string, 0, len(envMap))
			for k := range envMap {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				fmt.Printf("export %s=%q\n", k, envMap[k])
			}
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	return c
}

func newEmuServeCmd() *cobra.Command {
	var cfgPath, name, stateDir, mode string
	var portSpecs []string
	c := &cobra.Command{
		Use:    "serve",
		Short:  "Run kakt emu in the foreground (used internally by up or foreground runs)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := emulator.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			if name != "" {
				cfg.Name = name
			}
			if err := applyRunOverrides(&cfg, mode, portSpecs); err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			pgid, _ := syscall.Getpgid(0)
			initDesc := emulator.InstanceDescriptor{
				Name:       cfg.Name,
				PID:        os.Getpid(),
				PGID:       pgid,
				StateDir:   stateDir,
				Mode:       cfg.EffectiveMode(),
				ConfigHash: cfg.CanonicalHash(),
				StartedAt:  time.Now().UTC(),
			}
			if cfgPath != "" {
				if abs, aErr := filepath.Abs(cfgPath); aErr == nil {
					initDesc.ConfigFile = abs
				}
			}
			_ = emulator.SaveDescriptor(initDesc)
			defer func() {
				_ = emulator.RemoveDescriptor(cfg.Name)
			}()

			emu, err := emulator.Start(ctx, cfg, stateDir)
			if err != nil {
				return err
			}
			defer func() {
				_ = emu.Stop()
				_ = emulator.RemoveDescriptor(emu.Descriptor.Name)
			}()

			if cfgPath != "" {
				if abs, aErr := filepath.Abs(cfgPath); aErr == nil {
					emu.Descriptor.ConfigFile = abs
				}
			}
			emu.SetPersistDescriptor(true)
			if err := emulator.SaveDescriptor(emu.Descriptor); err != nil {
				return err
			}
			b, _ := json.Marshal(emu.Descriptor)
			fmt.Println(string(b))

			<-ctx.Done()
			return nil
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml")
	c.Flags().StringVar(&name, "name", "default", "Instance name")
	c.Flags().StringVar(&stateDir, "state-dir", "", "State directory")
	c.Flags().StringVar(&mode, "mode", "", "App artifact mode (release | source)")
	c.Flags().StringArrayVar(&portSpecs, "port", nil, "Reserve an available port exported as NAME (format NAME=PORT, repeatable)")
	return c
}

func newEmuFetchCmd() *cobra.Command {
	var cfgPath, offlineDir string
	var skipSystemJDK bool
	c := &cobra.Command{
		Use:   "fetch <capability>",
		Short: "Download and SHA-256 verify runtime artifacts for an optional emulator capability (lakehouse | postgres | observability | analytics | s3 | gitea | kagent | backup)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			capName := strings.ToLower(strings.TrimSpace(args[0]))
			cfg, err := emulator.LoadConfig(cfgPath)
			if err != nil {
				return err
			}
			switch capName {
			case "lakehouse":
				if offlineDir != "" {
					cfg.Lakehouse.OfflineCacheDir = offlineDir
				}
				res, err := emulator.FetchLakehouseArtifacts(cmd.Context(), cfg.Lakehouse, skipSystemJDK)
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(res, "", "  ")
				fmt.Println(string(b))
				return nil
			case "postgres":
				unpackedDir, err := emulator.FetchPostgresArtifacts(cmd.Context(), cfg)
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{
					"capability":  "postgres",
					"unpackedDir": unpackedDir,
				}, "", "  ")
				fmt.Println(string(b))
				return nil
			case "observability":
				bins, err := emulator.FetchObservabilityArtifacts(cmd.Context())
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{
					"capability":      "observability",
					"victoriaMetrics": bins.VictoriaMetrics,
					"vmauth":          bins.VMAuth,
				}, "", "  ")
				fmt.Println(string(b))
				return nil
			case "analytics":
				rt, err := emulator.FetchAnalyticsArtifacts(cmd.Context())
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{
					"capability": "analytics",
					"node":       rt.Node,
					"cube":       rt.CubeDir,
					"dbt":        rt.DBT,
					"cubestored": rt.Cubestored,
				}, "", "  ")
				fmt.Println(string(b))
				return nil
			case "s3":
				bin, err := emulator.FetchS3Artifacts(cmd.Context(), cfg.S3)
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{
					"capability": "s3",
					"versitygw":  bin,
				}, "", "  ")
				fmt.Println(string(b))
				return nil
			case "gitea":
				if offlineDir != "" {
					cfg.Gitea.OfflineCacheDir = offlineDir
				}
				bin, err := emulator.FetchGitea(cmd.Context(), cfg.Gitea)
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{"capability": "gitea", "gitea": bin}, "", "  ")
				fmt.Println(string(b))
				return nil
			case "kagent":
				if offlineDir != "" {
					cfg.Kagent.OfflineCacheDir = offlineDir
				}
				res, err := emulator.FetchKagentArtifacts(cmd.Context(), cfg.Kagent, cfg.S3)
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(res, "", "  ")
				fmt.Println(string(b))
				return nil
			case "backup":
				bins, err := emulator.FetchBackupArtifacts(cmd.Context())
				if err != nil {
					return err
				}
				b, _ := json.MarshalIndent(map[string]any{
					"capability": "backup",
					"restic":     bins.Restic,
					"rclone":     bins.Rclone,
					"pgClient":   bins.PGClientBin,
				}, "", "  ")
				fmt.Println(string(b))
				return nil
			default:
				return fmt.Errorf("unknown fetch capability %q (supported: lakehouse, postgres, observability, analytics, s3, gitea, kagent, backup)", args[0])
			}
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Path to kamarkat-emu.yaml")
	c.Flags().StringVar(&offlineDir, "offline-dir", "", "Override shared artifact cache directory")
	c.Flags().BoolVar(&skipSystemJDK, "skip-system-jdk", true, "Skip downloading Temurin JDK 25/17 when already satisfied on host")
	return c
}

func newEmuWebhookCmd() *cobra.Command {
	var name, event, deliveryID, payload, payloadFile string
	var useWorktree bool
	sendCmd := &cobra.Command{
		Use:   "send <webhook-name>",
		Short: "Deliver a signed webhook event through AgentGateway to a declared route",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptorOrOrphan(resolvedName)
			if err != nil {
				return fmt.Errorf("loading instance %q: %w", resolvedName, err)
			}
			if !emulator.IsAlive(cmd.Context(), desc) {
				return fmt.Errorf("instance %q (pid=%d) is not healthy", resolvedName, desc.PID)
			}
			body := []byte(payload)
			if payloadFile != "" {
				body, err = os.ReadFile(payloadFile)
				if err != nil {
					return err
				}
			} else if len(body) == 0 {
				body = []byte(`{}`)
			}
			envelope, _ := json.Marshal(map[string]any{
				"event":      event,
				"deliveryId": deliveryID,
				"payload":    json.RawMessage(body),
			})
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost,
				fmt.Sprintf("%s/__emu/webhooks/%s", desc.Endpoints.Control, args[0]),
				strings.NewReader(string(envelope)))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			var out map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				return err
			}
			if resp.StatusCode >= 400 {
				return fmt.Errorf("webhook delivery failed (%d): %v", resp.StatusCode, out)
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	sendCmd.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	sendCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	sendCmd.Flags().StringVar(&event, "event", "ping", "Webhook event header value")
	sendCmd.Flags().StringVar(&deliveryID, "delivery-id", "", "Optional explicit delivery UUID")
	sendCmd.Flags().StringVar(&payload, "payload", "{}", "JSON payload string")
	sendCmd.Flags().StringVar(&payloadFile, "file", "", "Path to JSON payload file")

	parent := &cobra.Command{
		Use:   "webhook",
		Short: "Trigger deterministic signed webhook deliveries into a running emulator",
	}
	parent.AddCommand(sendCmd)
	return parent
}

func newEmuCheckProjectCmd() *cobra.Command {
	var cfgPath string
	c := &cobra.Command{
		Use:   "check-project [dir]",
		Short: "Check a consumer repository's compatibility with kakt emu",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			findings, err := emulator.CheckProjectWithConfig(cmd.Context(), dir, cfgPath)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(findings, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	c.Flags().StringVar(&cfgPath, "config", "", "Optional kamarkat-emu.yaml to run runtime prerequisite checks against")
	return c
}

func newEmuInstallSkillCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install-skill [dir]",
		Short: "Install the kakt-emulator skill bundle for AI coding agents",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			dest, err := emulator.InstallSkill(dir)
			if err != nil {
				return err
			}
			fmt.Printf("installed %s\n", dest)
			return nil
		},
	}
}

func newInstallSkillCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install-skill <skill-name> [dir]",
		Short: "Install a built-in agent skill bundle into .agents/skills/<skill-name>/",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(_ *cobra.Command, args []string) error {
			skillName := args[0]
			dir := "."
			if len(args) == 2 {
				dir = args[1]
			}
			dest, err := emulator.InstallSkillNamed(skillName, dir)
			if err != nil {
				return err
			}
			fmt.Printf("installed %s\n", dest)
			return nil
		},
	}
}

func newEmuFindPortCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "find-port [preferred]",
		Short: "Find an open TCP port starting at preferred (stepping upward if busy)",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			preferred := 0
			if len(args) == 1 {
				p, err := strconv.Atoi(args[0])
				if err != nil || p < 0 || p > 65535 {
					return fmt.Errorf("invalid port %q", args[0])
				}
				preferred = p
			}
			port, err := emulator.FindAvailablePort(preferred, nil, os.Stderr)
			if err != nil {
				return err
			}
			fmt.Println(port)
			return nil
		},
	}
}

func resolveInstanceName(cmd *cobra.Command, explicit string, useWorktree bool) string {
	if useWorktree {
		wt := emulator.WorktreeInstanceName(".")
		fmt.Fprintf(os.Stderr, "info scoping emulator instance to worktree %q\n", wt)
		return wt
	}
	if cmd == nil || !cmd.Flags().Changed("name") {
		if wt := emulator.DetectWorktreeName("."); wt != "" {
			fmt.Fprintf(os.Stderr, "info linked git worktree detected; scoping emulator instance to %q\n", wt)
			return wt
		}
	}
	return explicit
}

func applyRunOverrides(cfg *emulator.Config, mode string, portSpecs []string) error {
	if strings.TrimSpace(mode) != "" {
		cfg.Mode = strings.ToLower(strings.TrimSpace(mode))
	}
	for _, spec := range portSpecs {
		idx := strings.IndexByte(spec, '=')
		if idx <= 0 {
			return fmt.Errorf("invalid --port %q (expected NAME=PORT)", spec)
		}
		key := strings.TrimSpace(spec[:idx])
		valStr := strings.TrimSpace(spec[idx+1:])
		p, err := strconv.Atoi(valStr)
		if err != nil || p <= 0 || p > 65535 {
			return fmt.Errorf("invalid port in --port %q", spec)
		}
		if cfg.Ports == nil {
			cfg.Ports = map[string]int{}
		}
		cfg.Ports[key] = p
	}
	return emulator.ValidateConfig(*cfg)
}

func ensureDaemon(ctx context.Context, name, cfgPath, mode string, portSpecs []string, fresh bool) (emulator.InstanceDescriptor, bool, error) {
	cfg, err := emulator.LoadConfig(cfgPath)
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	if err := applyRunOverrides(&cfg, mode, portSpecs); err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	if name == "" {
		name = cfg.Name
	}
	cfg.Name = name
	if len(cfg.Databases) > 0 && strings.TrimSpace(cfg.PostgresURL) == "" {
		if _, pErr := emulator.ResolveCachedPostgresDir(cfg); pErr != nil {
			return emulator.InstanceDescriptor{}, false, pErr
		}
	}
	if cfg.Capabilities.Lakehouse {
		if rep := emulator.CheckLakehousePrerequisites(ctx, cfg); !rep.OK {
			return emulator.InstanceDescriptor{}, false, rep.Error()
		}
	}
	wantHash := cfg.CanonicalHash()

	if existing, err := emulator.LoadDescriptor(name); err == nil {
		if emulator.IsAlive(ctx, existing) {
			if fresh {
				_ = emulator.StopProcess(existing)
			} else if existing.ConfigHash == wantHash {
				if live, lErr := fetchLiveDescriptor(ctx, existing); lErr == nil {
					return live, true, nil
				}
				return existing, true, nil
			} else {
				applied, aErr := applyLiveConfig(ctx, existing, cfgPath)
				if aErr != nil {
					return emulator.InstanceDescriptor{}, false, aErr
				}
				return applied, true, nil
			}
		} else {
			_ = emulator.RemoveDescriptor(name)
		}
	}

	base, err := emulator.BaseStateDir()
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	logDir := filepath.Join(base, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	stateDir := filepath.Join(base, "data", name)
	if err := emulator.RecoverInterruptedRestore(stateDir); err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	if fresh {
		_ = os.RemoveAll(stateDir)
	}

	exe, err := os.Executable()
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	serveArgs := []string{"emu", "serve", "--name", name, "--state-dir", stateDir, "--mode", cfg.EffectiveMode()}
	if cfgPath != "" {
		abs, _ := filepath.Abs(cfgPath)
		serveArgs = append(serveArgs, "--config", abs)
	}
	for _, spec := range portSpecs {
		serveArgs = append(serveArgs, "--port", spec)
	}
	logFile, err := os.OpenFile(filepath.Join(logDir, name+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	defer logFile.Close()

	child := exec.Command(exe, serveArgs...)
	child.Stdout = logFile
	child.Stderr = logFile
	child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := child.Start(); err != nil {
		return emulator.InstanceDescriptor{}, false, fmt.Errorf("starting background kakt emu: %w", err)
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()

	timeout := 45 * time.Second
	if len(cfg.Apps) > 0 {
		timeout += time.Duration(len(cfg.Apps)) * 30 * time.Second
	}
	if len(cfg.Databases) > 0 {
		timeout += 20 * time.Second
	}
	if cfg.Capabilities.Lakehouse {
		timeout = 240 * time.Second
	}
	stopChild := func() {
		if child.Process != nil && child.Process.Pid > 0 {
			_ = emulator.StopProcess(emulator.InstanceDescriptor{
				Name: name,
				PID:  child.Process.Pid,
				PGID: child.Process.Pid,
			})
		}
		select {
		case <-waitCh:
		case <-time.After(2 * time.Second):
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if d, err := emulator.LoadDescriptor(name); err == nil && emulator.IsAlive(ctx, d) {
			return d, false, nil
		}
		select {
		case wErr := <-waitCh:
			logTail, _ := os.ReadFile(filepath.Join(logDir, name+".log"))
			return emulator.InstanceDescriptor{}, false, fmt.Errorf("kakt emu %q exited before becoming ready (%v); logs:\n%s", name, wErr, strings.TrimSpace(string(logTail)))
		case <-ctx.Done():
			stopChild()
			return emulator.InstanceDescriptor{}, false, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	stopChild()
	logTail, _ := os.ReadFile(filepath.Join(logDir, name+".log"))
	return emulator.InstanceDescriptor{}, false, fmt.Errorf("timed out waiting for kakt emu %q; logs:\n%s", name, strings.TrimSpace(string(logTail)))
}

func warnOrFailStaleApps(errOut *os.File, desc emulator.InstanceDescriptor, strict bool) error {
	if len(desc.AppStatuses) == 0 {
		return nil
	}
	names := make([]string, 0, len(desc.AppStatuses))
	for k := range desc.AppStatuses {
		names = append(names, k)
	}
	sort.Strings(names)
	var staleMsgs []string
	for _, appName := range names {
		st := desc.AppStatuses[appName]
		if !st.Stale {
			continue
		}
		msg := fmt.Sprintf("WARNING: app %q (instance=%s) is running a STALE release artifact: %s. Rebuild it or switch live with: kakt emu app mode %s source",
			appName, desc.Name, st.StaleReason, appName)
		staleMsgs = append(staleMsgs, msg)
		if errOut != nil {
			fmt.Fprintln(errOut, msg)
		}
	}
	if strict && len(staleMsgs) > 0 {
		return fmt.Errorf("strict-fresh check failed: %d stale release app(s) detected (%s)", len(staleMsgs), strings.Join(staleMsgs, "; "))
	}
	return nil
}

func formatAmbiguousDownError(ctx context.Context, resolvedName string, others []emulator.InstanceDescriptor) error {
	var labels []string
	for _, d := range others {
		if d.Name == "" || d.Name == resolvedName {
			continue
		}
		state := "dead/stopped"
		if emulator.IsAlive(ctx, d) {
			state = "alive"
		}
		labels = append(labels, fmt.Sprintf("%s (%s pid=%d)", d.Name, state, d.PID))
	}
	if len(labels) == 0 {
		return nil
	}
	sort.Strings(labels)
	return fmt.Errorf("instance %q is not registered, while other instance(s) exist: %s; specify --name <instance> to target one or --all to stop all",
		resolvedName, strings.Join(labels, ", "))
}

func runCommandWithEmuEnv(ctx context.Context, desc emulator.InstanceDescriptor, args []string) error {
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Stdin = os.Stdin
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	env := os.Environ()
	for k, v := range emulator.EnvMap(desc) {
		env = append(env, k+"="+v)
	}
	c.Env = env
	return c.Run()
}

func newEmuBackupCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "backup",
		Short: "Coordinated Restic backup and staged restore (ADR-125)",
	}

	var name, stateDir, repo, passwordFile, remoteRepo, rcloneConfig, snapshotID, oldPassFile, newPassFile string
	var tags []string
	var readData, useWorktree, restart bool

	exportCmd := &cobra.Command{
		Use:   "export",
		Short: "Capture a coordinated recovery point into the local Restic repo and optionally copy remotely",
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptor(resolvedName)
			if err != nil || !emulator.IsAlive(cmd.Context(), desc) {
				return fmt.Errorf("instance %q is not running; backup export captures a running instance", resolvedName)
			}
			opts := emulator.BackupExportOptions{
				RepoPath:         repo,
				PasswordFile:     passwordFile,
				RemoteRepo:       remoteRepo,
				RcloneConfigPath: rcloneConfig,
				Tags:             tags,
			}
			// The daemon has its own working directory.
			for _, p := range []*string{&opts.RepoPath, &opts.PasswordFile, &opts.RcloneConfigPath} {
				if *p == "" {
					continue
				}
				if *p, err = filepath.Abs(*p); err != nil {
					return err
				}
			}
			body, err := json.Marshal(opts)
			if err != nil {
				return err
			}
			req, err := http.NewRequestWithContext(cmd.Context(), http.MethodPost, desc.Endpoints.Control+"/__emu/backup/export", bytes.NewReader(body))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			// No client timeout: a first remote copy can take hours.
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}
			if resp.StatusCode >= 300 {
				return fmt.Errorf("backup export failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			}
			fmt.Println(strings.TrimSpace(string(raw)))
			return nil
		},
	}
	exportCmd.Flags().StringVar(&name, "name", "", "Instance name")
	exportCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Isolate instance name per git worktree")
	exportCmd.Flags().StringVar(&repo, "repo", "", "Host-managed local Restic repository path (required, outside stateDir)")
	exportCmd.Flags().StringVar(&passwordFile, "password-file", "", "Path to Restic repository password file (required)")
	exportCmd.Flags().StringVar(&remoteRepo, "remote-repo", "", "Optional remote Restic repository (e.g. rclone:drive:WaypointBackups)")
	exportCmd.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
	exportCmd.Flags().StringSliceVar(&tags, "tag", nil, "Optional Restic snapshot tags")
	_ = exportCmd.MarkFlagRequired("repo")
	_ = exportCmd.MarkFlagRequired("password-file")

	restoreCmd := &cobra.Command{
		Use:   "restore",
		Short: "Perform a staged, crash-safe restore from a local or remote Restic snapshot",
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedName := resolveInstanceName(cmd, name, useWorktree)
			desc, err := emulator.LoadDescriptor(resolvedName)
			running := err == nil && emulator.IsAlive(cmd.Context(), desc)
			if running && !restart {
				return fmt.Errorf("cannot restore while instance %q is running (run `kakt emu down --name %s` first, or pass --restart)", resolvedName, resolvedName)
			}
			if running {
				if err := emulator.StopProcess(desc); err != nil {
					return err
				}
			}
			res, err := emulator.BackupRestore(cmd.Context(), emulator.BackupRestoreOptions{
				InstanceName:     resolvedName,
				StateDir:         stateDir,
				RepoPath:         repo,
				PasswordFile:     passwordFile,
				SnapshotID:       snapshotID,
				RemoteRepo:       remoteRepo,
				RcloneConfigPath: rcloneConfig,
			})
			if running {
				// The restore either fully replaced the data or left it alone, so start either way.
				if _, _, upErr := ensureDaemon(cmd.Context(), resolvedName, desc.ConfigFile, desc.Mode, nil, false); upErr != nil {
					return errors.Join(err, fmt.Errorf("starting instance %q again: %w", resolvedName, upErr))
				}
			}
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(res, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	restoreCmd.Flags().StringVar(&name, "name", "", "Instance name")
	restoreCmd.Flags().BoolVar(&restart, "restart", false, "Stop the instance if it is running, and start it again on the restored data")
	restoreCmd.Flags().BoolVar(&useWorktree, "worktree", false, "Isolate instance name per git worktree")
	restoreCmd.Flags().StringVar(&stateDir, "state-dir", "", "Override emulator stateDir")
	restoreCmd.Flags().StringVar(&repo, "repo", "", "Local Restic repository path")
	restoreCmd.Flags().StringVar(&remoteRepo, "remote-repo", "", "Remote Restic repository (used when local repo is absent)")
	restoreCmd.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
	restoreCmd.Flags().StringVar(&passwordFile, "password-file", "", "Path to Restic repository password file (required)")
	restoreCmd.Flags().StringVar(&snapshotID, "snapshot", "latest", "Snapshot ID to restore")
	_ = restoreCmd.MarkFlagRequired("password-file")

	snapshotsCmd := &cobra.Command{
		Use:   "snapshots",
		Short: "List snapshots in a local or remote Restic repository",
		RunE: func(cmd *cobra.Command, args []string) error {
			snaps, err := emulator.BackupSnapshots(cmd.Context(), repo, passwordFile, rcloneConfig)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(snaps, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	snapshotsCmd.Flags().StringVar(&repo, "repo", "", "Restic repository path or remote URL (required)")
	snapshotsCmd.Flags().StringVar(&passwordFile, "password-file", "", "Path to Restic repository password file (required)")
	snapshotsCmd.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
	_ = snapshotsCmd.MarkFlagRequired("repo")
	_ = snapshotsCmd.MarkFlagRequired("password-file")

	checkCmd := &cobra.Command{
		Use:   "check",
		Short: "Verify Restic repository integrity (`restic check`)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := emulator.BackupCheck(cmd.Context(), repo, passwordFile, rcloneConfig, readData); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(map[string]any{"ok": true, "readData": readData, "repo": repo}, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	checkCmd.Flags().StringVar(&repo, "repo", "", "Restic repository path or remote URL (required)")
	checkCmd.Flags().StringVar(&passwordFile, "password-file", "", "Path to Restic repository password file (required)")
	checkCmd.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
	checkCmd.Flags().BoolVar(&readData, "read-data", false, "Read and verify all repository packfile data")
	_ = checkCmd.MarkFlagRequired("repo")
	_ = checkCmd.MarkFlagRequired("password-file")

	rotateCmd := &cobra.Command{
		Use:   "rotate-key",
		Short: "Rotate the Restic repository key across local and optional remote repositories",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := emulator.BackupRotateKey(cmd.Context(), emulator.BackupRotateKeyOptions{
				Repo:             repo,
				RemoteRepo:       remoteRepo,
				OldPasswordFile:  oldPassFile,
				NewPasswordFile:  newPassFile,
				RcloneConfigPath: rcloneConfig,
			}); err != nil {
				return err
			}
			b, _ := json.MarshalIndent(map[string]any{"rotated": true, "repo": repo, "remoteRepo": remoteRepo}, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	rotateCmd.Flags().StringVar(&repo, "repo", "", "Local Restic repository path (required)")
	rotateCmd.Flags().StringVar(&remoteRepo, "remote-repo", "", "Optional remote Restic repository")
	rotateCmd.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
	rotateCmd.Flags().StringVar(&oldPassFile, "old-password-file", "", "Current password file (required)")
	rotateCmd.Flags().StringVar(&newPassFile, "new-password-file", "", "New password file (required)")
	_ = rotateCmd.MarkFlagRequired("repo")
	_ = rotateCmd.MarkFlagRequired("old-password-file")
	_ = rotateCmd.MarkFlagRequired("new-password-file")

	root.AddCommand(exportCmd, restoreCmd, snapshotsCmd, checkCmd, rotateCmd)
	return root
}
