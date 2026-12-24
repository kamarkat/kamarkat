package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/kamarkat/kamarkat/internal/vm"
)

func newVMCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "vm",
		Short: "Manage the Linux VM hosting k3s and kakt emu (via pinned Lima)",
	}
	cmd.AddCommand(
		newVMDoctorCmd(),
		newVMEnsureCmd(),
		newVMURLsCmd(),
		newVMDownCmd(),
		newVMPurgeCmd(),
		newVMGuestGateCmd(),
		newVMBackupCmd(),
		newVMGuestBackupCmd(),
		newVMGuestRestoreCmd(),
	)
	return cmd
}

func emitRefusalOrError(asJSON bool, err error) error {
	if asJSON {
		if code := vm.RefusalCode(err); code != "" {
			if raw, mErr := json.Marshal(err); mErr == nil {
				fmt.Fprintln(os.Stderr, string(raw))
				return err
			}
		}
		raw, _ := json.Marshal(map[string]string{"error": err.Error()})
		fmt.Fprintln(os.Stderr, string(raw))
	}
	return err
}

func newVMDoctorCmd() *cobra.Command {
	var asJSON bool
	var limaHome, name, memory string
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Check host prerequisites for the pinned VM driver",
		RunE: func(cmd *cobra.Command, _ []string) error {
			report, err := vm.RunDoctor(cmd.Context(), vm.DoctorOptions{
				InstanceName: name,
				LimaHome:     limaHome,
				VMMemory:     memory,
			})
			if err != nil {
				return emitRefusalOrError(asJSON, err)
			}
			if asJSON {
				b, _ := report.MarshalJSONIndent()
				fmt.Println(string(b))
				return nil
			}
			fmt.Printf("Host %s/%s -> driver=%s RAM=%.2fGiB FreeDisk=%.2fGiB READY\n",
				report.HostOS, report.HostArch, report.VMType,
				float64(report.HostRAMBytes)/float64(1<<30),
				float64(report.FreeDiskBytes)/float64(1<<30),
			)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured JSON report")
	cmd.Flags().StringVar(&limaHome, "lima-home", "", "Override LIMA_HOME (default ~/.kakt/lima)")
	cmd.Flags().StringVar(&name, "name", "waypoint", "VM instance name")
	cmd.Flags().StringVar(&memory, "memory", "", "Required VM memory (default 3GiB)")
	return cmd
}

func newVMEnsureCmd() *cobra.Command {
	var opts vm.EnsureOptions
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ensure",
		Short: "Create or verify the Linux VM, install platform & bundle payloads, and validate forwards",
		RunE: func(cmd *cobra.Command, _ []string) error {
			urls, err := vm.Ensure(cmd.Context(), opts)
			if err != nil {
				return emitRefusalOrError(asJSON, err)
			}
			if asJSON {
				b, _ := json.MarshalIndent(urls, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			fmt.Printf("VM %s ready: gateway=%s previewHost=%s sshHost=%s\n",
				urls.LimaInstance, urls.GatewayURL, urls.PreviewHostURL, urls.SSHHost)
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.Name, "name", "waypoint", "VM instance name")
	cmd.Flags().StringVar(&opts.LimaHome, "lima-home", "", "Override LIMA_HOME (default ~/.kakt/lima)")
	cmd.Flags().StringVar(&opts.Memory, "memory", "", "VM memory (vz/qemu only; default 3GiB)")
	cmd.Flags().IntVar(&opts.CPUs, "cpus", 0, "VM vCPUs (vz/qemu only; default 2)")
	cmd.Flags().StringVar(&opts.PayloadPath, "payload", "", "Path to kamarkat-platform.tar.gz")
	cmd.Flags().StringVar(&opts.PayloadSHA256, "payload-sha256", "", "Expected SHA-256 of platform payload")
	cmd.Flags().StringVar(&opts.BundlePath, "bundle", "", "Path to Waypoint guest release bundle")
	cmd.Flags().StringVar(&opts.BundleSHA256, "bundle-sha256", "", "Expected SHA-256 of Waypoint bundle")
	cmd.Flags().StringVar(&opts.ConfigPath, "config", "", "Path to guest kamarkat-emu.yaml")
	cmd.Flags().DurationVar(&opts.AgentReadyTimeout, "timeout", 5*time.Minute, "Readiness gate timeout")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured JSON")
	return cmd
}

func newVMURLsCmd() *cobra.Command {
	var name, limaHome string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "urls",
		Short: "Print host-side forwarded URLs, CA bundle path, and SSH host alias",
		RunE: func(cmd *cobra.Command, _ []string) error {
			urls, err := vm.URLs(cmd.Context(), limaHome, name)
			if err != nil {
				return emitRefusalOrError(asJSON, err)
			}
			if asJSON {
				b, _ := json.MarshalIndent(urls, "", "  ")
				fmt.Println(string(b))
				return nil
			}
			fmt.Printf("gatewayUrl=%s\npreviewHostUrl=%s\ncaCertPath=%s\nsshHost=%s\n",
				urls.GatewayURL, urls.PreviewHostURL, urls.CACertPath, urls.SSHHost)
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "waypoint", "VM instance name")
	cmd.Flags().StringVar(&limaHome, "lima-home", "", "Override LIMA_HOME")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output structured JSON")
	return cmd
}

func newVMDownCmd() *cobra.Command {
	var name, limaHome string
	cmd := &cobra.Command{
		Use:   "down",
		Short: "Gracefully stop kakt-emu and k3s inside the VM, then stop the VM",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return vm.Down(cmd.Context(), limaHome, name)
		},
	}
	cmd.Flags().StringVar(&name, "name", "waypoint", "VM instance name")
	cmd.Flags().StringVar(&limaHome, "lima-home", "", "Override LIMA_HOME")
	return cmd
}

func newVMPurgeCmd() *cobra.Command {
	var name, limaHome string
	cmd := &cobra.Command{
		Use:   "purge",
		Short: "Delete the VM instance, persistent disk, and managed ~/.ssh/config block",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return vm.Purge(cmd.Context(), limaHome, name, "")
		},
	}
	cmd.Flags().StringVar(&name, "name", "waypoint", "VM instance name")
	cmd.Flags().StringVar(&limaHome, "lima-home", "", "Override LIMA_HOME")
	return cmd
}

func newVMGuestGateCmd() *cobra.Command {
	var opts vm.GuestGateOptions
	cmd := &cobra.Command{
		Use:    "guest-gate",
		Short:  "Internal guest-side A3.4 cluster & bundle readiness gate",
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := vm.RunGuestGate(cmd.Context(), opts); err != nil {
				return emitRefusalOrError(true, err)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.KubeconfigPath, "kubeconfig", "/etc/rancher/k3s/k3s.yaml", "Path to k3s kubeconfig")
	cmd.Flags().DurationVar(&opts.Timeout, "timeout", 5*time.Minute, "Gate deadline")
	cmd.Flags().BoolVar(&opts.CheckBundle, "check-bundle", false, "Verify bundle Agent CRs are Ready")
	cmd.Flags().StringVar(&opts.RouterURL, "router-url", "", "atenet-router URL for Actor probe")
	cmd.Flags().StringSliceVar(&opts.ExpectedImages, "expected-images", nil, "Required images in guest containerd store")
	return cmd
}

var _ = context.Background
