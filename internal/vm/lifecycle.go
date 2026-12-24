package vm

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"context"
)

const (
	StateMetadataFilename = "kakt-vm.json"
	GuestPayloadTarPath   = "/var/lib/kamarkat/tmp/kamarkat-platform.tar.gz"
	GuestBundleTarPath    = "/var/lib/kamarkat/tmp/waypoint-bundle.tar.gz"
	GuestBundleDir        = "/opt/waypoint"
	GuestPlatformDir      = "/opt/kamarkat"
	GuestConfigPath       = "/var/lib/kamarkat/waypoint/kamarkat-emu.yaml"
	GuestCACertPath       = "/var/lib/kamarkat/emu-data/pki/ca-bundle.crt"
	GuestInstanceFile     = "/var/lib/kamarkat/emu-data/instance.json"
)

// EnsureOptions controls `kakt vm ensure`.
type EnsureOptions struct {
	Name              string
	LimaHome          string
	Memory            string
	CPUs              int
	PayloadPath       string
	PayloadSHA256     string
	BundlePath        string
	BundleSHA256      string
	ConfigPath        string
	SSHConfigPath     string
	GatewayHostPort   int
	PreviewHostPort   int
	CustomImage       *ImageSpec
	AgentReadyTimeout time.Duration
	SkipStartForTest  bool
}

// VMURLs is the output of `kakt vm ensure` / `kakt vm urls --json`.
type VMURLs struct {
	Name            string `json:"name"`
	LimaInstance    string `json:"limaInstance"`
	InstanceID      string `json:"instanceId"`
	GatewayURL      string `json:"gatewayUrl"`
	PreviewHostURL  string `json:"previewHostUrl"`
	GatewayHostPort int    `json:"gatewayHostPort"`
	PreviewHostPort int    `json:"previewHostPort"`
	CACertPath      string `json:"caCertPath"`
	SSHHost         string `json:"sshHost"`
}

// Ensure creates/starts the Lima VM, verifies strict invariants, installs the guest payload + bundle,
// waits for the cluster & agent readiness gates, configures SSH, and verifies both static forwards.
func Ensure(ctx context.Context, opts EnsureOptions) (*VMURLs, error) {
	if opts.Name == "" {
		opts.Name = "waypoint"
	}
	if opts.AgentReadyTimeout <= 0 {
		opts.AgentReadyTimeout = 5 * time.Minute
	}

	vmType, err := DriverForHost(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return nil, err
	}

	if vmType == "wsl2" && (opts.CPUs > 0 || strings.TrimSpace(opts.Memory) != "") {
		return nil, NewRefusal(
			RefusalWSLSizingUnsupported,
			"setting --cpus or --memory is unsupported on wsl2 (configure .wslconfig on Windows)",
		)
	}

	docReport, err := RunDoctor(ctx, DoctorOptions{
		InstanceName: opts.Name,
		LimaHome:     opts.LimaHome,
		VMMemory:     opts.Memory,
	})
	if err != nil {
		return nil, err
	}
	limaHome := docReport.LimaHome
	limactlPath := docReport.LimactlPath

	instName := InstanceName(opts.Name)
	instDir := filepath.Join(limaHome, instName)
	existingYAMLPath := filepath.Join(instDir, "lima.yaml")

	// Resolve host ports: preserve persisted ports for existing instance, otherwise allocate free ones.
	gwHostPort := opts.GatewayHostPort
	previewHostPort := opts.PreviewHostPort
	if persistedGW, persistedPreview, ok := PersistedForwardPorts(existingYAMLPath); ok {
		if gwHostPort == 0 {
			gwHostPort = persistedGW
		}
		if previewHostPort == 0 {
			previewHostPort = persistedPreview
		}
	}
	if gwHostPort == 0 {
		gwHostPort, err = AllocateFreeLoopbackPort()
		if err != nil {
			return nil, WrapRefusal(RefusalPortForwardUnreachable, "failed to allocate free host port for AgentGateway", err)
		}
	}
	if previewHostPort == 0 {
		previewHostPort, err = AllocateFreeLoopbackPort()
		if err != nil {
			return nil, WrapRefusal(RefusalPortForwardUnreachable, "failed to allocate free host port for previewHost", err)
		}
	}

	cpus := opts.CPUs
	mem := opts.Memory
	if vmType == "wsl2" {
		cpus = 0
		mem = ""
	}

	cfg, err := BuildInstanceConfig(RenderOptions{
		Name:            opts.Name,
		VMType:          vmType,
		GOArch:          runtime.GOARCH,
		CPUs:            cpus,
		Memory:          mem,
		GatewayHostPort: gwHostPort,
		PreviewHostPort: previewHostPort,
		CustomImage:     opts.CustomImage,
	})
	if err != nil {
		return nil, err
	}
	renderedYAML, err := RenderInstanceYAML(cfg)
	if err != nil {
		return nil, err
	}

	// Detect config drift or unmanaged SSH conflicts before mutating VM state.
	if err := CheckExistingInstanceDrift(vmType, existingYAMLPath, renderedYAML); err != nil {
		return nil, err
	}
	if err := EnsureSSHConfigInclude(opts.SSHConfigPath, limaHome, opts.Name); err != nil {
		return nil, err
	}

	runner := &LimaRunner{
		LimactlPath: limactlPath,
		LimaHome:    limaHome,
	}
	if err := runner.ValidateYAML(ctx, renderedYAML); err != nil {
		return nil, err
	}

	if opts.SkipStartForTest {
		return &VMURLs{
			Name:            opts.Name,
			LimaInstance:    instName,
			GatewayURL:      fmt.Sprintf("https://127.0.0.1:%d", gwHostPort),
			PreviewHostURL:  fmt.Sprintf("https://127.0.0.1:%d", previewHostPort),
			GatewayHostPort: gwHostPort,
			PreviewHostPort: previewHostPort,
			CACertPath:      filepath.Join(instDir, "ca-bundle.crt"),
			SSHHost:         SSHHostName(opts.Name),
		}, nil
	}

	// Ensure persistent data disk on non-WSL2 drivers.
	if vmType != "wsl2" {
		if err := ensureDataDisk(ctx, runner, DiskName(opts.Name)); err != nil {
			return nil, err
		}
	}

	// Create or start the instance via limactl.
	if _, statErr := os.Stat(existingYAMLPath); os.IsNotExist(statErr) {
		tmpFile, tErr := os.CreateTemp("", "kakt-ensure-*.yaml")
		if tErr != nil {
			return nil, tErr
		}
		tmpPath := tmpFile.Name()
		if _, wErr := tmpFile.Write(renderedYAML); wErr != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return nil, wErr
		}
		_ = tmpFile.Close()
		defer os.Remove(tmpPath)

		if _, sErr := runner.Run(ctx, "start", "--tty=false", "--name", instName, tmpPath); sErr != nil {
			StopSilently(ctx, runner, instName)
			return nil, sErr
		}
	} else {
		running, rErr := isInstanceRunning(ctx, runner, instName)
		if rErr != nil {
			return nil, rErr
		}
		if !running {
			if _, sErr := runner.Run(ctx, "start", "--tty=false", instName); sErr != nil {
				StopSilently(ctx, runner, instName)
				return nil, sErr
			}
		}
	}

	// Verify PID 1 is systemd inside the guest.
	pid1Out, err := runner.RunShell(ctx, nil, instName, "ps", "-p", "1", "-o", "comm=")
	if err != nil {
		return nil, WrapRefusal(RefusalGuestInitUnsupported, "failed to inspect guest PID 1", err)
	}
	if strings.TrimSpace(string(pid1Out)) != "systemd" {
		return nil, NewRefusal(RefusalGuestInitUnsupported, fmt.Sprintf("guest PID 1 is %q, expected systemd", strings.TrimSpace(string(pid1Out))))
	}

	// Install platform payload + optional bundle + guest config if provided.
	needEmuRestart := false
	if strings.TrimSpace(opts.PayloadPath) != "" {
		payloadSum, sErr := resolveHostSHA256(opts.PayloadPath, opts.PayloadSHA256)
		if sErr != nil {
			return nil, sErr
		}
		payloadStamp := filepath.Join(GuestDataDir, ".payload.sha256")
		if !guestStampMatches(ctx, runner, instName, payloadStamp, payloadSum, "") {
			needEmuRestart = true
			if err := copyAndVerifyGuestFileWithSum(ctx, runner, instName, opts.PayloadPath, payloadSum, GuestPayloadTarPath); err != nil {
				return nil, err
			}
			installScript := strings.Join([]string{
				"set -euo pipefail",
				fmt.Sprintf("mkdir -p %s %s/waypoint", GuestPlatformDir, GuestDataDir),
				fmt.Sprintf("tar -xzf %s -C %s", GuestPayloadTarPath, GuestPlatformDir),
				fmt.Sprintf("if [ -x %s/install-guest.sh ]; then bash %s/install-guest.sh; fi", GuestPlatformDir, GuestPlatformDir),
				fmt.Sprintf("printf '%%s\\n' %q > %s", payloadSum, payloadStamp),
			}, "\n")
			if _, err := runner.RunShell(ctx, strings.NewReader(installScript), instName, "sudo", "bash", "-s"); err != nil {
				return nil, WrapRefusal(RefusalClusterSubstrateNotReady, "failed to install Kamarkat platform payload inside guest", err)
			}
		}
	}

	if strings.TrimSpace(opts.BundlePath) != "" {
		bundleSum, sErr := resolveHostSHA256(opts.BundlePath, opts.BundleSHA256)
		if sErr != nil {
			return nil, sErr
		}
		bundleStamp := filepath.Join(GuestDataDir, ".bundle.sha256")
		if !guestStampMatches(ctx, runner, instName, bundleStamp, bundleSum, "") {
			needEmuRestart = true
			if err := copyAndVerifyGuestFileWithSum(ctx, runner, instName, opts.BundlePath, bundleSum, GuestBundleTarPath); err != nil {
				return nil, err
			}
			bundleScript := strings.Join([]string{
				"set -euo pipefail",
				fmt.Sprintf("mkdir -p %s", GuestBundleDir),
				fmt.Sprintf("tar -xzf %s -C %s", GuestBundleTarPath, GuestBundleDir),
				fmt.Sprintf("if [ -x %s/install-bundle.sh ]; then bash %s/install-bundle.sh; fi", GuestBundleDir, GuestBundleDir),
				fmt.Sprintf("printf '%%s\\n' %q > %s", bundleSum, bundleStamp),
			}, "\n")
			if _, err := runner.RunShell(ctx, strings.NewReader(bundleScript), instName, "sudo", "bash", "-s"); err != nil {
				return nil, WrapRefusal(RefusalBundleAgentsNotReady, "failed to install Waypoint guest bundle inside guest", err)
			}
		}
	}

	if strings.TrimSpace(opts.ConfigPath) != "" {
		cfgSum, err := FileSHA256(opts.ConfigPath)
		if err != nil {
			return nil, err
		}
		cfgStamp := filepath.Join(GuestDataDir, ".config.sha256")
		if needEmuRestart || !guestStampMatches(ctx, runner, instName, cfgStamp, cfgSum, "systemctl is-active --quiet kakt-emu.service") {
			if err := copyAndVerifyGuestFileWithSum(ctx, runner, instName, opts.ConfigPath, cfgSum, GuestConfigPath); err != nil {
				return nil, err
			}
			startEmuScript := strings.Join([]string{
				"set -euo pipefail",
				"systemctl reenable kakt-emu.service",
				"systemctl restart kakt-emu.service",
				fmt.Sprintf("printf '%%s\\n' %q > %s", cfgSum, cfgStamp),
			}, "\n")
			if _, err := runner.RunShell(ctx, strings.NewReader(startEmuScript), instName, "sudo", "bash", "-s"); err != nil {
				return nil, WrapRefusal(RefusalClusterSubstrateNotReady, "failed to start kakt-emu.service inside guest", err)
			}
		}
	}

	// Discover in-guest atenet-router Service URL once k3s + Substrate services come up, then run A3.4 guest gate.
	var routerURL string
	waitRouterDeadline := time.Now().Add(opts.AgentReadyTimeout)
	for time.Now().Before(waitRouterDeadline) {
		rOut, rErr := runner.RunShell(ctx, nil, instName, "sudo", "k3s", "kubectl", "-n", "ate-system", "get", "svc", "atenet-router", "-o", "jsonpath={.spec.clusterIP}")
		ip := strings.TrimSpace(string(rOut))
		if rErr == nil && ip != "" && ip != "None" {
			routerURL = fmt.Sprintf("https://%s:443", ip)
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}

	// Run A3.4 cluster & bundle readiness gate inside the guest via kakt vm guest-gate if installed.
	hasBundle := strings.TrimSpace(opts.BundlePath) != ""
	gateArgs := []string{
		"sudo", filepath.Join(GuestPlatformDir, "bin", "kakt"), "vm", "guest-gate",
		fmt.Sprintf("--timeout=%s", opts.AgentReadyTimeout),
		fmt.Sprintf("--router-url=%s", routerURL),
	}
	if hasBundle {
		gateArgs = append(gateArgs, "--check-bundle")
	}
	gateOut, err := runner.RunShell(ctx, nil, instName, gateArgs...)
	if err != nil {
		var re struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(gateOut, &re) == nil && re.Code != "" {
			return nil, NewRefusal(re.Code, re.Message)
		}
		return nil, WrapRefusal(RefusalClusterSubstrateNotReady, strings.TrimSpace(string(gateOut)), err)
	}

	// Copy guest CA bundle to host instance directory.
	caHostPath := filepath.Join(instDir, "ca-bundle.crt")
	if _, err := runner.Run(ctx, "copy", fmt.Sprintf("%s:%s", instName, GuestCACertPath), caHostPath); err != nil {
		return nil, WrapRefusal(RefusalPortForwardUnreachable, "failed to copy guest ca-bundle.crt", err)
	}

	// Read guest instance ID via limactl shell and probe both forwarded endpoints (§A1.3).
	instOut, err := runner.RunShell(ctx, nil, instName, "sudo", "cat", GuestInstanceFile)
	if err != nil {
		return nil, WrapRefusal(RefusalPortForwardUnreachable, "failed to read guest emulator instance descriptor", err)
	}
	var guestMeta struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(instOut, &guestMeta); err != nil || strings.TrimSpace(guestMeta.ID) == "" {
		return nil, NewRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("invalid guest instance descriptor: %q", strings.TrimSpace(string(instOut))))
	}

	urls := &VMURLs{
		Name:            opts.Name,
		LimaInstance:    instName,
		InstanceID:      guestMeta.ID,
		GatewayURL:      fmt.Sprintf("https://127.0.0.1:%d", gwHostPort),
		PreviewHostURL:  fmt.Sprintf("https://127.0.0.1:%d", previewHostPort),
		GatewayHostPort: gwHostPort,
		PreviewHostPort: previewHostPort,
		CACertPath:      caHostPath,
		SSHHost:         SSHHostName(opts.Name),
	}

	if err := VerifyPortForwards(ctx, urls, guestMeta.ID); err != nil {
		return nil, err
	}

	metaBytes, err := json.MarshalIndent(urls, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(instDir, StateMetadataFilename), metaBytes, 0o600); err != nil {
		return nil, err
	}
	return urls, nil
}

func ensureDataDisk(ctx context.Context, runner *LimaRunner, diskName string) error {
	res, err := runner.Run(ctx, "disk", "list", "--json")
	if err == nil {
		for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			var diskRec struct {
				Name string `json:"name"`
			}
			if json.Unmarshal([]byte(line), &diskRec) == nil && diskRec.Name == diskName {
				return nil
			}
		}
	}
	_, err = runner.Run(ctx, "disk", "create", diskName, "--size", GuestDataDiskSize, "--format", "raw")
	return err
}

func isInstanceRunning(ctx context.Context, runner *LimaRunner, instName string) (bool, error) {
	res, err := runner.Run(ctx, "list", "--json", instName)
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(strings.TrimSpace(string(res.Stdout)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		}
		if json.Unmarshal([]byte(line), &rec) == nil && rec.Name == instName {
			return strings.EqualFold(rec.Status, "Running"), nil
		}
	}
	return false, nil
}

func resolveHostSHA256(hostPath, expectedSHA256 string) (string, error) {
	hostSum := strings.TrimSpace(expectedSHA256)
	if hostSum == "" {
		sidecarPath := hostPath + ".sha256"
		if raw, err := os.ReadFile(sidecarPath); err == nil {
			fields := strings.Fields(string(raw))
			if len(fields) > 0 {
				hostSum = strings.TrimSpace(fields[0])
			}
		}
	}
	actualHost, err := FileSHA256(hostPath)
	if err != nil {
		return "", err
	}
	if hostSum != "" && !strings.EqualFold(actualHost, hostSum) {
		return "", NewRefusal(
			RefusalGuestPayloadDigestMismatch,
			fmt.Sprintf("host file %s sha256 %s does not match expected %s", hostPath, actualHost, hostSum),
		)
	}
	return actualHost, nil
}

func guestStampMatches(ctx context.Context, runner *LimaRunner, instName, stampPath, expectedSum, extraCheck string) bool {
	cmd := fmt.Sprintf("test -s %q && [ \"$(cat %q)\" = %q ]", stampPath, stampPath, expectedSum)
	if strings.TrimSpace(extraCheck) != "" {
		cmd = cmd + " && " + extraCheck
	}
	_, err := runner.RunShell(ctx, nil, instName, "sudo", "sh", "-c", cmd)
	return err == nil
}

func copyAndVerifyGuestFileWithSum(ctx context.Context, runner *LimaRunner, instName, hostPath, hostSum, guestDest string) error {
	prep := fmt.Sprintf("mkdir -p %s && touch %s", filepath.Dir(guestDest), guestDest)
	if _, err := runner.RunShell(ctx, nil, instName, "sudo", "sh", "-c", prep); err != nil {
		return err
	}
	guestStaging := "/tmp/kakt-copy-" + filepath.Base(guestDest)
	if _, err := runner.Run(ctx, "copy", hostPath, fmt.Sprintf("%s:%s", instName, guestStaging)); err != nil {
		return err
	}
	verifyCmd := fmt.Sprintf("mv %s %s && sha256sum %s | awk '{print $1}'", guestStaging, guestDest, guestDest)
	out, err := runner.RunShell(ctx, nil, instName, "sudo", "sh", "-c", verifyCmd)
	if err != nil {
		return err
	}
	guestSum := strings.TrimSpace(string(out))
	if !strings.EqualFold(guestSum, hostSum) {
		return NewRefusal(
			RefusalGuestPayloadDigestMismatch,
			fmt.Sprintf("guest file %s sha256 %q != expected %q", guestDest, guestSum, hostSum),
		)
	}
	return nil
}

// VerifyPortForwards validates HTTPS + CA bundle + /__emu/instance ID on both Gateway and PreviewHost forwards (§A1.3).
func VerifyPortForwards(ctx context.Context, urls *VMURLs, expectedInstanceID string) error {
	caPEM, err := os.ReadFile(urls.CACertPath)
	if err != nil {
		return WrapRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("cannot read CA cert %s", urls.CACertPath), err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return NewRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("failed to parse CA cert %s", urls.CACertPath))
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

	endpoints := []struct {
		label string
		base  string
	}{
		{"gatewayUrl", urls.GatewayURL},
		{"previewHostUrl", urls.PreviewHostURL},
	}
	for _, ep := range endpoints {
		target := strings.TrimRight(ep.base, "/") + "/__emu/instance"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return WrapRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("invalid %s URL %q", ep.label, target), err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return WrapRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("%s %s unreachable or TLS verification failed", ep.label, target), err)
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return WrapRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("%s read error", ep.label), readErr)
		}
		if resp.StatusCode != http.StatusOK {
			return NewRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("%s returned HTTP %d: %s", ep.label, resp.StatusCode, strings.TrimSpace(string(body))))
		}
		var payload struct {
			InstanceID string `json:"instanceId"`
		}
		if uErr := json.Unmarshal(body, &payload); uErr != nil || payload.InstanceID == "" {
			return NewRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("%s /__emu/instance invalid payload %q", ep.label, strings.TrimSpace(string(body))))
		}
		if expectedInstanceID != "" && payload.InstanceID != expectedInstanceID {
			return NewRefusal(
				RefusalPortForwardUnreachable,
				fmt.Sprintf("%s returned instanceId %q, expected %q (port conflict with another instance)", ep.label, payload.InstanceID, expectedInstanceID),
			)
		}
	}
	return nil
}

// URLs returns persisted host URLs for an ensured VM instance.
func URLs(ctx context.Context, customLimaHome, name string) (*VMURLs, error) {
	if name == "" {
		name = "waypoint"
	}
	limaHome, err := ResolveLimaHome(customLimaHome, name)
	if err != nil {
		return nil, err
	}
	metaPath := filepath.Join(limaHome, InstanceName(name), StateMetadataFilename)
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, WrapRefusal(RefusalPortForwardUnreachable, fmt.Sprintf("instance %q has not been ensured (%s missing)", name, metaPath), err)
	}
	var out VMURLs
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Down cleanly stops guest services (`kakt-emu` then `k3s`) so PostgreSQL flushes cleanly, then stops the VM.
func Down(ctx context.Context, customLimaHome, name string) error {
	if name == "" {
		name = "waypoint"
	}
	limaHome, err := ResolveLimaHome(customLimaHome, name)
	if err != nil {
		return err
	}
	limactlPath, err := LocateLimactl()
	if err != nil {
		return err
	}
	instName := InstanceName(name)
	runner := &LimaRunner{LimactlPath: limactlPath, LimaHome: limaHome}
	_, _ = runner.RunShell(ctx, nil, instName, "sudo", "systemctl", "stop", "kakt-emu.service", "k3s.service")
	_, err = runner.Run(ctx, "stop", instName)
	return err
}

// Purge deletes the Lima VM instance, persistent data disk, and managed ~/.ssh/config block.
func Purge(ctx context.Context, customLimaHome, name, sshConfigPath string) error {
	if name == "" {
		name = "waypoint"
	}
	limaHome, err := ResolveLimaHome(customLimaHome, name)
	if err != nil {
		return err
	}
	limactlPath, err := LocateLimactl()
	if err != nil {
		return err
	}
	instName := InstanceName(name)
	runner := &LimaRunner{LimactlPath: limactlPath, LimaHome: limaHome}
	if err := RemoveSSHConfigInclude(sshConfigPath, name); err != nil {
		return err
	}
	_, _ = runner.Run(ctx, "delete", "--force", instName)
	_, _ = runner.Run(ctx, "disk", "delete", DiskName(name))
	return nil
}

// Unused helper check to ensure sha256 stays referenced cleanly if refactored.
var _ = sha256.New

// GuestCommand returns the host command line that runs args as root in the guest,
// for callers that stream its stdin or stdout.
func GuestCommand(customLimaHome, name string, args ...string) ([]string, error) {
	limaHome, err := ResolveLimaHome(customLimaHome, name)
	if err != nil {
		return nil, err
	}
	limactlPath, err := LocateLimactl()
	if err != nil {
		return nil, err
	}
	return append([]string{
		"/usr/bin/env", "LIMA_HOME=" + limaHome, "LIMA_SSH_PORT_FORWARDER=false",
		limactlPath, "shell", "--workdir", "/", InstanceName(name), "--", "sudo",
	}, args...), nil
}

// Running reports whether the VM is started.
func Running(ctx context.Context, customLimaHome, name string) (bool, error) {
	limaHome, err := ResolveLimaHome(customLimaHome, name)
	if err != nil {
		return false, err
	}
	limactlPath, err := LocateLimactl()
	if err != nil {
		return false, err
	}
	return isInstanceRunning(ctx, &LimaRunner{LimactlPath: limactlPath, LimaHome: limaHome}, InstanceName(name))
}
