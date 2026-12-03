package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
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
		newEmuEnsureCmd(),
		newEmuDownCmd(),
		newEmuStatusCmd(),
		newEmuEnvCmd(),
		newEmuServeCmd(),
		newEmuCheckProjectCmd(),
		newEmuInstallSkillCmd(),
	)
	return cmd
}

func newEmuRunCmd() *cobra.Command {
	var cfgPath string
	var strictCensus bool
	c := &cobra.Command{
		Use:   "run [-- cmd args...]",
		Short: "Start an isolated ephemeral emulator, run a command against it, and tear down",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("usage: kakt emu run [--config file] -- <command> [args...]")
			}
			cfg, err := emulator.LoadConfig(cfgPath)
			if err != nil {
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
	c.Flags().BoolVar(&strictCensus, "strict-census", false, "Fail if resources remain uncleaned after command exit")
	return c
}

func newEmuUpCmd() *cobra.Command {
	var cfgPath, name string
	c := &cobra.Command{
		Use:   "up",
		Short: "Start or reuse a persistent warm kakt emu background process",
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, reused, err := ensureDaemon(cmd.Context(), name, cfgPath)
			if err != nil {
				return err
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
	c.Flags().StringVar(&name, "name", "default", "Instance name")
	return c
}

func newEmuEnsureCmd() *cobra.Command {
	var cfgPath, name string
	var restore bool
	c := &cobra.Command{
		Use:   "ensure [-- cmd args...]",
		Short: "Attach to an existing warm kakt emu process (or start one) and run a command",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("usage: kakt emu ensure [--name dev] [--config file] -- <command> [args...]")
			}
			desc, _, err := ensureDaemon(cmd.Context(), name, cfgPath)
			if err != nil {
				return err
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
	c.Flags().StringVar(&name, "name", "default", "Instance name")
	c.Flags().BoolVar(&restore, "restore", false, "Restore snapshot / reset state before running command")
	return c
}

func newEmuDownCmd() *cobra.Command {
	var name string
	var all bool
	c := &cobra.Command{
		Use:   "down",
		Short: "Stop a running background kakt emu process",
		RunE: func(_ *cobra.Command, _ []string) error {
			if all {
				list, err := emulator.ListDescriptors()
				if err != nil {
					return err
				}
				for _, d := range list {
					_ = emulator.StopProcess(d)
					if d.StateDir != "" {
						_ = os.RemoveAll(d.StateDir)
					}
					fmt.Printf("stopped %s (pid=%d)\n", d.Name, d.PID)
				}
				return nil
			}
			desc, err := emulator.LoadDescriptor(name)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					fmt.Printf("instance %q is not running\n", name)
					return nil
				}
				return err
			}
			if err := emulator.StopProcess(desc); err != nil {
				return err
			}
			if desc.StateDir != "" {
				_ = os.RemoveAll(desc.StateDir)
			}
			fmt.Printf("stopped %s (pid=%d)\n", desc.Name, desc.PID)
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name")
	c.Flags().BoolVar(&all, "all", false, "Stop all running instances")
	return c
}

func newEmuStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "List running kakt emu instances and their endpoints",
		RunE: func(cmd *cobra.Command, _ []string) error {
			list, err := emulator.ListDescriptors()
			if err != nil {
				return err
			}
			type item struct {
				Alive    bool                        `json:"alive"`
				Instance emulator.InstanceDescriptor `json:"instance"`
			}
			var out []item
			for _, d := range list {
				out = append(out, item{Alive: emulator.IsAlive(cmd.Context(), d), Instance: d})
			}
			b, _ := json.MarshalIndent(out, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
}

func newEmuEnvCmd() *cobra.Command {
	var name string
	c := &cobra.Command{
		Use:   "env",
		Short: "Print shell export statements for attaching to an existing kakt emu instance",
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := emulator.LoadDescriptor(name)
			if err != nil {
				return fmt.Errorf("loading instance %q: %w", name, err)
			}
			if !emulator.IsAlive(cmd.Context(), desc) {
				return fmt.Errorf("instance %q (pid=%d) is not healthy", name, desc.PID)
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
	c.Flags().StringVar(&name, "name", "default", "Instance name")
	return c
}

func newEmuServeCmd() *cobra.Command {
	var cfgPath, name, stateDir string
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
			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()

			emu, err := emulator.Start(ctx, cfg, stateDir)
			if err != nil {
				return err
			}
			defer func() {
				_ = emulator.RemoveDescriptor(emu.Descriptor.Name)
				_ = emu.Stop()
			}()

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
	return c
}

func newEmuCheckProjectCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "check-project [dir]",
		Short: "Check a consumer repository's compatibility with kakt emu",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			findings, err := emulator.CheckProject(dir)
			if err != nil {
				return err
			}
			b, _ := json.MarshalIndent(findings, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
}

func newEmuInstallSkillCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install-skill [dir]",
		Short: "Install the kamarkat-emulator SKILL.md for AI coding agents",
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

func ensureDaemon(ctx context.Context, name, cfgPath string) (emulator.InstanceDescriptor, bool, error) {
	cfg, err := emulator.LoadConfig(cfgPath)
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	if name == "" {
		name = cfg.Name
	}
	cfg.Name = name
	wantHash := cfg.CanonicalHash()

	if existing, err := emulator.LoadDescriptor(name); err == nil {
		if emulator.IsAlive(ctx, existing) {
			if existing.ConfigHash == wantHash {
				return existing, true, nil
			}
			_ = emulator.StopProcess(existing)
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
	_ = os.RemoveAll(stateDir)

	exe, err := os.Executable()
	if err != nil {
		return emulator.InstanceDescriptor{}, false, err
	}
	serveArgs := []string{"emu", "serve", "--name", name, "--state-dir", stateDir}
	if cfgPath != "" {
		abs, _ := filepath.Abs(cfgPath)
		serveArgs = append(serveArgs, "--config", abs)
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
	_ = child.Process.Release()

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		if d, err := emulator.LoadDescriptor(name); err == nil && emulator.IsAlive(ctx, d) {
			return d, false, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	logTail, _ := os.ReadFile(filepath.Join(logDir, name+".log"))
	return emulator.InstanceDescriptor{}, false, fmt.Errorf("timed out waiting for kakt emu %q; logs:\n%s", name, strings.TrimSpace(string(logTail)))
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
