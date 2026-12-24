package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/emulator"
	"github.com/kamarkat/kamarkat/internal/vm"
)

var guestKakt = filepath.Join(vm.GuestPlatformDir, "bin", "kakt")

func newVMBackupCmd() *cobra.Command {
	root := &cobra.Command{Use: "backup", Short: "Back up the VM's data to a host Restic repository, and restore it (ADR-125)"}
	var name, limaHome, repo, passwordFile, remoteRepo, rcloneConfig, snapshot string
	var tags []string
	common := func(c *cobra.Command) {
		c.Flags().StringVar(&name, "name", "waypoint", "VM instance name")
		c.Flags().StringVar(&limaHome, "lima-home", "", "Override LIMA_HOME")
		c.Flags().StringVar(&passwordFile, "password-file", "", "Path to Restic repository password file (required)")
		c.Flags().StringVar(&remoteRepo, "remote-repo", "", "Remote Restic repository (e.g. rclone:drive:WaypointBackups)")
		c.Flags().StringVar(&rcloneConfig, "rclone-config", "", "Path to ephemeral 0600 rclone config file")
		_ = c.MarkFlagRequired("password-file")
	}

	export := &cobra.Command{
		Use:   "export",
		Short: "Capture the VM into the local Restic repo and optionally copy it remotely",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			running, err := vm.Running(ctx, limaHome, name)
			if err != nil {
				return err
			}
			stop := func() {}
			if !running {
				if _, err := vm.Ensure(ctx, vm.EnsureOptions{Name: name, LimaHome: limaHome}); err != nil {
					return fmt.Errorf("starting the VM to back it up: %w", err)
				}
				stopped := false
				stop = func() {
					if stopped {
						return
					}
					stopped = true
					if err := vm.Down(context.WithoutCancel(ctx), limaHome, name); err != nil {
						fmt.Fprintf(os.Stderr, "warning: the VM started for this backup did not stop: %v\n", err)
					}
				}
			}
			defer stop()
			guest, err := vm.GuestCommand(limaHome, name, guestKakt, "vm", "guest-backup")
			if err != nil {
				return err
			}
			res, err := emulator.BackupExportStream(ctx, emulator.BackupExportOptions{
				RepoPath: repo, PasswordFile: passwordFile, RemoteRepo: remoteRepo, RcloneConfigPath: rcloneConfig, Tags: tags,
			}, guest, stop)
			if err != nil {
				return err
			}
			b, err := json.MarshalIndent(res, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}
	common(export)
	export.Flags().StringVar(&repo, "repo", "", "Host-managed local Restic repository path (required)")
	export.Flags().StringSliceVar(&tags, "tag", nil, "Optional Restic snapshot tags")
	_ = export.MarkFlagRequired("repo")

	restore := &cobra.Command{
		Use:   "restore",
		Short: "Replace the VM's data with a snapshot and restart the VM",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			running, err := vm.Running(ctx, limaHome, name)
			if err != nil {
				return err
			}
			if !running {
				if _, err := vm.Ensure(ctx, vm.EnsureOptions{Name: name, LimaHome: limaHome}); err != nil {
					return fmt.Errorf("starting the VM to restore into: %w", err)
				}
			}
			step := func(flag string) error {
				argv, err := vm.GuestCommand(limaHome, name, guestKakt, "vm", "guest-restore", flag)
				if err != nil {
					return err
				}
				if out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).CombinedOutput(); err != nil {
					return fmt.Errorf("guest-restore %s: %w: %s", flag, err, strings.TrimSpace(string(out)))
				}
				return nil
			}
			stage, err := vm.GuestCommand(limaHome, name, guestKakt, "vm", "guest-restore", "--stage")
			if err != nil {
				return err
			}
			if err := emulator.BackupRestoreStream(ctx, emulator.BackupRestoreOptions{
				RepoPath: repo, PasswordFile: passwordFile, SnapshotID: snapshot, RemoteRepo: remoteRepo, RcloneConfigPath: rcloneConfig,
			}, stage); err != nil {
				return err
			}
			if err := step("--commit"); err != nil {
				return err
			}
			if err := vm.Down(ctx, limaHome, name); err != nil {
				return fmt.Errorf("the restore is staged and takes effect when the VM next starts; stopping it failed: %w", err)
			}
			urls, err := vm.Ensure(ctx, vm.EnsureOptions{Name: name, LimaHome: limaHome})
			if err != nil {
				return fmt.Errorf("the VM did not become ready on the restored data; the replaced data is kept in %s/restore/previous: %w", vm.GuestDataDir, err)
			}
			if err := step("--finish"); err != nil {
				return err
			}
			b, err := json.MarshalIndent(map[string]any{"snapshotId": snapshot, "restoredAt": time.Now().UTC(), "gatewayUrl": urls.GatewayURL}, "", "  ")
			if err != nil {
				return err
			}
			fmt.Println(string(b))
			return nil
		},
	}
	common(restore)
	restore.Flags().StringVar(&repo, "repo", "", "Local Restic repository path")
	restore.Flags().StringVar(&snapshot, "snapshot", "latest", "Snapshot ID to restore")
	root.AddCommand(export, restore)
	return root
}

func newVMGuestBackupCmd() *cobra.Command {
	var dataDir string
	c := &cobra.Command{
		Use:    "guest-backup",
		Short:  "Internal: write the guest's backup archive to stdout",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return emulator.GuestBackup(cmd.Context(), dataDir, os.Stdout)
		},
	}
	c.Flags().StringVar(&dataDir, "data-dir", vm.GuestDataDir, "Guest data directory")
	return c
}

func newVMGuestRestoreCmd() *cobra.Command {
	var stage, commit, apply, finish bool
	var dataDir, nodePassword string
	c := &cobra.Command{
		Use:    "guest-restore",
		Short:  "Internal: one step of restoring the guest's data",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch {
			case stage:
				return emulator.GuestRestoreStage(cmd.Context(), dataDir, os.Stdin)
			case commit:
				return emulator.GuestRestoreCommit(dataDir)
			case apply:
				return emulator.GuestRestoreApply(dataDir, nodePassword)
			}
			return emulator.GuestRestoreFinish(dataDir)
		},
	}
	c.Flags().BoolVar(&stage, "stage", false, "Unpack the archive on stdin beside the live data")
	c.Flags().BoolVar(&commit, "commit", false, "Make the staged data take effect at the next boot")
	c.Flags().BoolVar(&apply, "apply", false, "Swap in a committed restore (before k3s starts)")
	c.Flags().BoolVar(&finish, "finish", false, "Delete the data the restore replaced")
	c.Flags().StringVar(&dataDir, "data-dir", vm.GuestDataDir, "Guest data directory")
	c.Flags().StringVar(&nodePassword, "node-password", emulator.K3sNodePasswordPath, "k3s node password file")
	c.MarkFlagsOneRequired("stage", "commit", "apply", "finish")
	c.MarkFlagsMutuallyExclusive("stage", "commit", "apply", "finish")
	return c
}
