package vm

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const InstancePrefix = "kakt-"

// InstanceName returns Lima's instance directory/name (`kakt-<name>`).
func InstanceName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "waypoint"
	}
	if strings.HasPrefix(name, InstancePrefix) {
		return name
	}
	return InstancePrefix + name
}

// DiskName returns the persistent Lima data disk name (`kakt-<name>-data`).
func DiskName(name string) string {
	return InstanceName(name) + "-data"
}

// SSHHostName returns the Lima SSH host alias (`lima-kakt-<name>`).
func SSHHostName(name string) string {
	return "lima-" + InstanceName(name)
}

// ResolveLimaHome resolves LIMA_HOME (defaulting to ~/.kakt/lima), verifies
// macOS socket path length, and refuses if _config/{default,override}.yaml exist.
func ResolveLimaHome(custom, instanceName string) (string, error) {
	limaHome := strings.TrimSpace(custom)
	if limaHome == "" {
		limaHome = strings.TrimSpace(os.Getenv("KAKT_LIMA_HOME"))
	}
	if limaHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", WrapRefusal(RefusalLimaHomePathTooLong, "cannot determine user home directory for ~/.kakt/lima", err)
		}
		limaHome = filepath.Join(home, ".kakt", "lima")
	}
	absHome, err := filepath.Abs(limaHome)
	if err != nil {
		return "", WrapRefusal(RefusalLimaHomePathTooLong, fmt.Sprintf("invalid LIMA_HOME %q", limaHome), err)
	}
	inst := InstanceName(instanceName)
	sockPath := filepath.Join(absHome, inst, "ha.sock")
	if runtime.GOOS == "darwin" && len(sockPath) > MacOSSocketPathLimit {
		return "", NewRefusal(
			RefusalLimaHomePathTooLong,
			fmt.Sprintf("LIMA_HOME socket path %q is %d bytes (macOS limit is %d)", sockPath, len(sockPath), MacOSSocketPathLimit),
		)
	}
	for _, overlay := range []string{"default.yaml", "override.yaml"} {
		overlayPath := filepath.Join(absHome, "_config", overlay)
		if _, statErr := os.Stat(overlayPath); statErr == nil {
			return "", NewRefusal(
				RefusalLimaGlobalConfigPresent,
				fmt.Sprintf("global Lima overlay %s must not exist", overlayPath),
			)
		}
	}
	return absHome, nil
}

// AdditionalDiskConfig mirrors Lima additionalDisks entries.
type AdditionalDiskConfig struct {
	Name       string `yaml:"name"`
	Format     bool   `yaml:"format"`
	FSType     string `yaml:"fsType,omitempty"`
	MountPoint string `yaml:"mountPoint"`
}

// ContainerdConfig mirrors Lima containerd toggles.
type ContainerdConfig struct {
	System bool `yaml:"system"`
	User   bool `yaml:"user"`
}

// PortForwardConfig mirrors Lima portForwards entries.
type PortForwardConfig struct {
	GuestIP           string `yaml:"guestIP,omitempty"`
	GuestPort         int    `yaml:"guestPort,omitempty"`
	GuestIPMustBeZero *bool  `yaml:"guestIPMustBeZero,omitempty"`
	HostIP            string `yaml:"hostIP,omitempty"`
	HostPort          int    `yaml:"hostPort,omitempty"`
	Proto             string `yaml:"proto,omitempty"`
	Static            bool   `yaml:"static,omitempty"`
	Ignore            bool   `yaml:"ignore,omitempty"`
}

// ProvisionConfig mirrors Lima provision entries.
type ProvisionConfig struct {
	Mode   string `yaml:"mode"`
	Script string `yaml:"script"`
}

// MountConfig mirrors Lima mounts entries.
type MountConfig struct {
	Location string `yaml:"location"`
}

// UserConfig mirrors Lima user home config.
type UserConfig struct {
	Home string `yaml:"home,omitempty"`
}

// LimaInstanceConfig is the typed subset of LimaYAML rendered by kakt vm.
// Struct field names intentionally match Lima's LimaYAML top-level fields so
// CheckDriverProperties can validate against KnownYAMLProperties(vmType).
type LimaInstanceConfig struct {
	MinimumLimaVersion string                 `yaml:"minimumLimaVersion,omitempty"`
	VMType             string                 `yaml:"vmType"`
	Arch               string                 `yaml:"arch"`
	CPUs               int                    `yaml:"cpus,omitempty"`
	Memory             string                 `yaml:"memory,omitempty"`
	Images             []ImageSpec            `yaml:"images"`
	Mounts             []MountConfig          `yaml:"mounts"`
	User               *UserConfig            `yaml:"user,omitempty"`
	AdditionalDisks    []AdditionalDiskConfig `yaml:"additionalDisks,omitempty"`
	Containerd         ContainerdConfig       `yaml:"containerd"`
	PortForwards       []PortForwardConfig    `yaml:"portForwards"`
	Provision          []ProvisionConfig      `yaml:"provision,omitempty"`
	Param              map[string]string      `yaml:"param,omitempty"`
}

// RenderOptions configures rendering a LimaInstanceConfig.
type RenderOptions struct {
	Name            string
	VMType          string
	GOArch          string
	CPUs            int
	Memory          string
	GatewayHostPort int
	PreviewHostPort int
	CustomImage     *ImageSpec
	ProvisionScript string
}

// ValidateDriverProperties verifies that every non-zero field on cfg is in the
// pinned driver's KnownYAMLProperties allowlist. Any field outside the allowlist
// refuses with VMDriverFieldUnsupported.
func ValidateDriverProperties(vmType string, cfg *LimaInstanceConfig) error {
	allowed, ok := KnownYAMLProperties(vmType)
	if !ok {
		return NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("unknown Lima vmType %q", vmType))
	}
	allowSet := make(map[string]bool, len(allowed))
	for _, f := range allowed {
		allowSet[f] = true
	}
	rv := reflect.ValueOf(cfg)
	if rv.Kind() == reflect.Pointer {
		rv = rv.Elem()
	}
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		field := rt.Field(i)
		val := rv.Field(i)
		if isEmptyYAMLField(val) {
			continue
		}
		if !allowSet[field.Name] {
			return NewRefusal(
				RefusalVMDriverFieldUnsupported,
				fmt.Sprintf("field %q is not supported by Lima driver %q", field.Name, vmType),
			)
		}
	}
	return nil
}

func isEmptyYAMLField(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Slice, reflect.Map:
		return v.IsNil() // explicitly empty slice `mounts: []` IS rendered and intentional
	case reflect.Pointer:
		return v.IsNil()
	default:
		return v.IsZero()
	}
}

// BuildInstanceConfig validates inputs and returns a typed LimaInstanceConfig.
func BuildInstanceConfig(opts RenderOptions) (*LimaInstanceConfig, error) {
	limaArch, err := LimaArch(opts.GOArch)
	if err != nil {
		return nil, err
	}
	if opts.VMType == "wsl2" {
		if opts.CPUs > 0 || strings.TrimSpace(opts.Memory) != "" {
			return nil, NewRefusal(
				RefusalWSLSizingUnsupported,
				"setting cpus or memory on vmType wsl2 is unsupported (configure .wslconfig on Windows instead)",
			)
		}
	} else {
		if opts.CPUs <= 0 {
			opts.CPUs = DefaultVMCPUs
		}
		if strings.TrimSpace(opts.Memory) == "" {
			opts.Memory = DefaultVMMemory
		}
		memBytes, parseErr := ParseByteSize(opts.Memory)
		if parseErr != nil {
			return nil, NewRefusal(RefusalVMMemoryInsufficient, fmt.Sprintf("invalid vm.memory %q: %v", opts.Memory, parseErr))
		}
		if memBytes > DefaultVMRAMBytes {
			return nil, NewRefusal(
				RefusalVMMemoryInsufficient,
				fmt.Sprintf("requested vm.memory %s exceeds the 3 GiB release ceiling; refusing automatic resize", opts.Memory),
			)
		}
	}

	var img ImageSpec
	if opts.CustomImage != nil {
		img = *opts.CustomImage
		if img.Arch == "" {
			img.Arch = limaArch
		}
	} else {
		img, err = PinnedImageFor(opts.VMType, opts.GOArch)
		if err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(img.Location) == "" || !strings.HasPrefix(strings.TrimSpace(img.Digest), "sha256:") || len(strings.TrimPrefix(strings.TrimSpace(img.Digest), "sha256:")) != 64 {
		return nil, NewRefusal(
			RefusalImageDigestMissing,
			fmt.Sprintf("VM image %q must declare a valid sha256 digest", img.Location),
		)
	}
	if opts.GatewayHostPort <= 0 || opts.PreviewHostPort <= 0 || opts.GatewayHostPort == opts.PreviewHostPort {
		return nil, NewRefusal(
			RefusalPortForwardUnreachable,
			fmt.Sprintf("distinct positive host ports required for gateway (%d) and previewHost (%d)", opts.GatewayHostPort, opts.PreviewHostPort),
		)
	}

	guestIPMustBeZero := false
	provisionScript := opts.ProvisionScript
	if strings.TrimSpace(provisionScript) == "" {
		provisionScript = defaultProvisionScript()
	}

	cfg := &LimaInstanceConfig{
		VMType: opts.VMType,
		Arch:   limaArch,
		Images: []ImageSpec{img},
		Mounts: []MountConfig{},
		Containerd: ContainerdConfig{
			System: false,
			User:   false,
		},
		PortForwards: []PortForwardConfig{
			{
				GuestIP:   "127.0.0.1",
				GuestPort: GatewayGuestPort,
				HostIP:    "127.0.0.1",
				HostPort:  opts.GatewayHostPort,
				Static:    true,
			},
			{
				GuestIP:   "127.0.0.1",
				GuestPort: PreviewHostGuestPort,
				HostIP:    "127.0.0.1",
				HostPort:  opts.PreviewHostPort,
				Static:    true,
			},
			{
				GuestIP:           "0.0.0.0",
				GuestIPMustBeZero: &guestIPMustBeZero,
				Proto:             "any",
				Ignore:            true,
			},
		},
		Provision: []ProvisionConfig{
			{
				Mode:   "system",
				Script: provisionScript,
			},
		},
		// Ubuntu 26.04 first-boot NIC rename workaround from lima templates/_images/ubuntu-26.04.yaml.
		Param: map[string]string{
			"internal_netplanOptional": "true",
		},
	}

	if opts.VMType != "wsl2" {
		cfg.MinimumLimaVersion = "2.0.0"
		cfg.CPUs = opts.CPUs
		cfg.Memory = opts.Memory
		cfg.AdditionalDisks = []AdditionalDiskConfig{
			{
				Name:       DiskName(opts.Name),
				Format:     true,
				FSType:     "ext4",
				MountPoint: GuestDataDir,
			},
		}
	}

	if err := ValidateDriverProperties(opts.VMType, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// RenderInstanceYAML marshals cfg into deterministic YAML after validation.
func RenderInstanceYAML(cfg *LimaInstanceConfig) ([]byte, error) {
	if err := ValidateDriverProperties(cfg.VMType, cfg); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func defaultProvisionScript() string {
	return strings.TrimSpace(`
#!/bin/bash
set -euo pipefail
mkdir -p /var/lib/kamarkat/k3s /var/lib/kamarkat/home /var/lib/kamarkat/waypoint /opt/kamarkat
chmod 0755 /var/lib/kamarkat /opt/kamarkat
mkdir -p /etc/rancher/k3s /var/lib/rancher/k3s/agent/images
ln -sfn /var/lib/kamarkat/k3s /var/lib/rancher/k3s
`) + "\n"
}

// CheckExistingInstanceDrift compares the stored <instDir>/lima.yaml against renderedYAML.
func CheckExistingInstanceDrift(vmType, existingPath string, renderedYAML []byte) error {
	existingBytes, err := os.ReadFile(existingPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var existingCfg, renderedCfg LimaInstanceConfig
	if uErr := yaml.Unmarshal(existingBytes, &existingCfg); uErr != nil {
		return WrapRefusal(RefusalVMConfigDrift, fmt.Sprintf("cannot parse existing %s", existingPath), uErr)
	}
	if uErr := yaml.Unmarshal(renderedYAML, &renderedCfg); uErr != nil {
		return WrapRefusal(RefusalVMConfigDrift, "cannot parse rendered Lima YAML", uErr)
	}
	if vmType == "wsl2" && !reflect.DeepEqual(existingCfg.Images, renderedCfg.Images) {
		return NewRefusal(
			RefusalWSLBaseImageUpgradeUnsupported,
			"changing the base rootfs image on an existing WSL2 instance would destroy /var/lib/kamarkat",
		)
	}
	if !bytes.Equal(bytes.TrimSpace(existingBytes), bytes.TrimSpace(renderedYAML)) {
		return NewRefusal(
			RefusalVMConfigDrift,
			fmt.Sprintf("existing instance config %s differs from rendered configuration (purge and recreate instead of in-place edit)", existingPath),
		)
	}
	return nil
}

// PersistedForwardPorts extracts previously allocated static host ports for 8443 and 8444 from lima.yaml.
func PersistedForwardPorts(existingPath string) (gwPort, previewPort int, ok bool) {
	raw, err := os.ReadFile(existingPath)
	if err != nil {
		return 0, 0, false
	}
	var cfg LimaInstanceConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return 0, 0, false
	}
	for _, pf := range cfg.PortForwards {
		if !pf.Static || pf.GuestIP != "127.0.0.1" {
			continue
		}
		switch pf.GuestPort {
		case GatewayGuestPort:
			gwPort = pf.HostPort
		case PreviewHostGuestPort:
			previewPort = pf.HostPort
		}
	}
	return gwPort, previewPort, gwPort > 0 && previewPort > 0
}

// AllocateFreeLoopbackPort binds briefly to 127.0.0.1:0 to select an unused TCP port.
func AllocateFreeLoopbackPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	addr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || addr.Port <= 0 {
		return 0, fmt.Errorf("unexpected listener address %v", ln.Addr())
	}
	return addr.Port, nil
}

// LimaRunner invokes pinned limactl with strict logging & environment controls.
type LimaRunner struct {
	LimactlPath string
	LimaHome    string
}

// LocateLimactl discovers the pinned limactl binary.
func LocateLimactl() (string, error) {
	if env := strings.TrimSpace(os.Getenv("KAKT_LIMACTL_PATH")); env != "" {
		if info, err := os.Stat(env); err == nil && !info.IsDir() {
			return env, nil
		}
		return "", NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("KAKT_LIMACTL_PATH %q not found", env))
	}
	exe, _ := os.Executable()
	candidates := []string{}
	if exe != "" {
		exeDir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(exeDir, "limactl"),
			filepath.Join(exeDir, "..", "Resources", "limactl"),
		)
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".kakt", "bin", "limactl"),
			filepath.Join(home, "Projects", "soloz-io", "ide", "waypoint", "feature-references", "desktop", "lima", "_output", "bin", "limactl"),
		)
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			abs, err := filepath.Abs(c)
			if err == nil {
				return abs, nil
			}
			return c, nil
		}
	}
	if p, err := exec.LookPath("limactl"); err == nil {
		return p, nil
	}
	return "", NewRefusal(RefusalVMHostUnsupported, "pinned limactl binary not found")
}

// CommandResult captures stdout and parsed JSON log warnings from limactl.
type CommandResult struct {
	Stdout   []byte
	Stderr   []byte
	Warnings []string
}

type limaJSONLogRecord struct {
	Level string `json:"level"`
	Msg   string `json:"msg"`
}

// Run executes limactl with LIMA_HOME, LIMA_SSH_PORT_FORWARDER=false, and --log-format json.
// Any JSON log record at warning or above aborts with LimaWarningEmitted.
func (r *LimaRunner) Run(ctx context.Context, args ...string) (*CommandResult, error) {
	return r.runWithStdin(ctx, nil, true, args...)
}

// RunAllowRaw executes limactl for machine commands (e.g. shell / copy) where guest stdout must remain untouched.
func (r *LimaRunner) RunShell(ctx context.Context, stdin io.Reader, instanceName string, shellArgs ...string) ([]byte, error) {
	fullArgs := append([]string{"--log-format", "json", "shell", "--workdir", "/", instanceName, "--"}, shellArgs...)
	res, err := r.runWithStdin(ctx, stdin, false, fullArgs...)
	if res == nil {
		return nil, err
	}
	return res.Stdout, err
}

func (r *LimaRunner) runWithStdin(ctx context.Context, stdin io.Reader, injectLogFlag bool, args ...string) (*CommandResult, error) {
	fullArgs := args
	if injectLogFlag {
		fullArgs = append([]string{"--log-format", "json"}, args...)
	}
	cmd := exec.CommandContext(ctx, r.LimactlPath, fullArgs...)
	cmd.Stdin = stdin
	env := os.Environ()
	filtered := make([]string, 0, len(env)+4)
	for _, kv := range env {
		if strings.HasPrefix(kv, "LIMA_HOME=") || strings.HasPrefix(kv, "LIMA_SSH_PORT_FORWARDER=") {
			continue
		}
		filtered = append(filtered, kv)
	}
	filtered = append(filtered,
		"LIMA_HOME="+r.LimaHome,
		"LIMA_SSH_PORT_FORWARDER=false",
	)
	cmd.Env = filtered

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	warnings, digestErr, errMsgs := parseLimaJSONLogs(stderr.Bytes())
	res := &CommandResult{
		Stdout:   stdout.Bytes(),
		Stderr:   stderr.Bytes(),
		Warnings: warnings,
	}
	if digestErr != nil {
		return res, digestErr
	}
	if len(warnings) > 0 {
		return res, NewRefusal(RefusalLimaWarningEmitted, strings.Join(warnings, "; "))
	}
	if runErr != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(errMsgs) > 0 {
			detail = strings.Join(errMsgs, "; ")
		}
		if detail == "" {
			detail = runErr.Error()
		}
		return res, fmt.Errorf("limactl %s failed: %s: %w", strings.Join(args, " "), detail, runErr)
	}
	return res, nil
}

func parseLimaJSONLogs(stderr []byte) (warnings []string, digestErr error, errMsgs []string) {
	sc := bufio.NewScanner(bytes.NewReader(stderr))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var rec limaJSONLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		lvl := strings.ToLower(strings.TrimSpace(rec.Level))
		msgLower := strings.ToLower(rec.Msg)
		if strings.Contains(msgLower, "digest") && (strings.Contains(msgLower, "mismatch") || strings.Contains(msgLower, "does not match")) {
			digestErr = NewRefusal(RefusalImageDigestMismatch, rec.Msg)
		}
		switch lvl {
		case "warning", "warn":
			warnings = append(warnings, rec.Msg)
		case "error", "fatal", "panic":
			errMsgs = append(errMsgs, rec.Msg)
		}
	}
	return warnings, digestErr, errMsgs
}

// ValidateYAML writes renderedYAML to a temporary file and runs `limactl validate`.
func (r *LimaRunner) ValidateYAML(ctx context.Context, renderedYAML []byte) error {
	f, err := os.CreateTemp("", "kakt-lima-*.yaml")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)
	if _, err := f.Write(renderedYAML); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	_, err = r.Run(ctx, "validate", tmpPath)
	return err
}

// ParseByteSize parses Kubernetes/Lima byte sizes like "3GiB", "3Gi", "150Mi", "48GiB".
var sizeRe = regexp.MustCompile(`^([0-9]+)\s*([A-Za-z]+)?$`)

func ParseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	m := sizeRe.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("invalid byte quantity %q", raw)
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return 0, err
	}
	unit := m[2]
	switch unit {
	case "", "B":
		return n, nil
	case "Ki", "KiB":
		return n << 10, nil
	case "Mi", "MiB":
		return n << 20, nil
	case "Gi", "GiB":
		return n << 30, nil
	case "Ti", "TiB":
		return n << 40, nil
	case "K", "KB":
		return n * 1000, nil
	case "M", "MB":
		return n * 1000 * 1000, nil
	case "G", "GB":
		return n * 1000 * 1000 * 1000, nil
	default:
		return 0, fmt.Errorf("unsupported unit %q in %q", unit, raw)
	}
}

// FileSHA256 computes hex-encoded SHA-256 digest of path.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Errors helper for cleanly stopping when warnings occur.
func StopSilently(ctx context.Context, r *LimaRunner, instanceName string) {
	if r == nil {
		return
	}
	_, _ = r.runWithStdin(ctx, nil, false, "stop", "-f", instanceName)
}

var _ = errors.Is
