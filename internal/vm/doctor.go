package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// DoctorCheck represents one diagnostic item in `kakt vm doctor --json`.
type DoctorCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

// DoctorReport summarizes host readiness for the fixed OS driver.
type DoctorReport struct {
	HostOS                 string        `json:"hostOs"`
	HostArch               string        `json:"hostArch"`
	VMType                 string        `json:"vmType"`
	LimaHome               string        `json:"limaHome"`
	LimactlPath            string        `json:"limactlPath"`
	HostRAMBytes           int64         `json:"hostRamBytes"`
	RequiredVMRAMBytes     int64         `json:"requiredVmRamBytes"`
	FreeDiskBytes          int64         `json:"freeDiskBytes"`
	RequiredGuestDiskBytes int64         `json:"requiredGuestDiskBytes"`
	Ready                  bool          `json:"ready"`
	Checks                 []DoctorCheck `json:"checks"`
}

// DoctorOptions configures host readiness verification.
type DoctorOptions struct {
	InstanceName string
	LimaHome     string
	VMMemory     string
	// Override probes for deterministic unit testing.
	GOOS              string
	GOARCH            string
	HostRAMFn         func() (int64, error)
	FreeDiskFn        func(dir string) (int64, error)
	MacOSVersionFn    func(ctx context.Context) (string, error)
	WSLMemoryLimitFn  func(ctx context.Context) (int64, error)
	WSLKernelCheckFn  func(ctx context.Context) error
	LinuxKVMCheckFn   func() error
	LimactlLocatorFn  func() (string, error)
	LookPathFn        func(file string) (string, error)
}

// RunDoctor checks all host prerequisites for the single fixed VM driver on this OS.
func RunDoctor(ctx context.Context, opts DoctorOptions) (*DoctorReport, error) {
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	vmType, err := DriverForHost(goos, goarch)
	if err != nil {
		return nil, err
	}

	reqVMRAM := DefaultVMRAMBytes
	if strings.TrimSpace(opts.VMMemory) != "" {
		reqVMRAM, err = ParseByteSize(opts.VMMemory)
		if err != nil {
			return nil, NewRefusal(RefusalVMMemoryInsufficient, err.Error())
		}
	}

	report := &DoctorReport{
		HostOS:                 goos,
		HostArch:               goarch,
		VMType:                 vmType,
		RequiredVMRAMBytes:     reqVMRAM,
	}

	limaHome, err := ResolveLimaHome(opts.LimaHome, opts.InstanceName)
	if err != nil {
		return nil, err
	}
	report.LimaHome = limaHome
	report.Checks = append(report.Checks, DoctorCheck{
		Name:   "lima_home",
		Passed: true,
		Detail: limaHome,
	})

	locateFn := opts.LimactlLocatorFn
	if locateFn == nil {
		locateFn = LocateLimactl
	}
	limactlPath, err := locateFn()
	if err != nil {
		return nil, err
	}
	report.LimactlPath = limactlPath
	report.Checks = append(report.Checks, DoctorCheck{
		Name:   "limactl",
		Passed: true,
		Detail: limactlPath,
	})

	hostRAMFn := opts.HostRAMFn
	if hostRAMFn == nil {
		hostRAMFn = detectHostRAMBytes
	}
	hostRAM, err := hostRAMFn()
	if err != nil {
		return nil, WrapRefusal(RefusalVMHostUnsupported, "failed to read host physical memory", err)
	}
	report.HostRAMBytes = hostRAM
	if hostRAM < MinHostRAMBytes {
		return nil, NewRefusal(
			RefusalVMMemoryInsufficient,
			fmt.Sprintf("host RAM is %.2f GiB; Waypoint Local VM requires at least 8 GiB host RAM", float64(hostRAM)/float64(1<<30)),
		)
	}
	report.Checks = append(report.Checks, DoctorCheck{
		Name:   "host_ram",
		Passed: true,
		Detail: fmt.Sprintf("%.2f GiB", float64(hostRAM)/float64(1<<30)),
	})

	diskCheckDir := existingAncestorDir(limaHome)
	freeDiskFn := opts.FreeDiskFn
	if freeDiskFn == nil {
		freeDiskFn = availableDiskBytes
	}
	freeBytes, err := freeDiskFn(diskCheckDir)
	if err != nil {
		return nil, WrapRefusal(RefusalHostDiskInsufficient, fmt.Sprintf("failed to inspect free space on %s", diskCheckDir), err)
	}
	report.FreeDiskBytes = freeBytes
	required := HostDiskReserveBytes +
		max(0, InstalledDataBytes-allocatedBytesInDir(filepath.Join(limaHome, "_disks", DiskName(opts.InstanceName)))) +
		max(0, InstalledSystemBytes-allocatedBytesInDir(filepath.Join(limaHome, InstanceName(opts.InstanceName))))
	report.RequiredGuestDiskBytes = required
	if freeBytes < required {
		return nil, NewRefusal(
			RefusalHostDiskInsufficient,
			fmt.Sprintf("%s has %.1f GiB free; the VM needs %.1f GiB (what it has yet to install, plus an %d GiB reserve)", diskCheckDir, float64(freeBytes)/float64(1<<30), float64(required)/float64(1<<30), HostDiskReserveBytes>>30),
		)
	}
	report.Checks = append(report.Checks, DoctorCheck{
		Name:   "host_disk",
		Passed: true,
		Detail: fmt.Sprintf("%.2f GiB free on %s", float64(freeBytes)/float64(1<<30), diskCheckDir),
	})

	switch vmType {
	case "vz":
		verFn := opts.MacOSVersionFn
		if verFn == nil {
			verFn = detectMacOSVersion
		}
		ver, vErr := verFn(ctx)
		if vErr != nil {
			return nil, WrapRefusal(RefusalVMHostUnsupported, "cannot determine macOS version", vErr)
		}
		if !semverAtLeast(ver, 13, 5) {
			return nil, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("macOS %s is unsupported; Virtualization.framework requires macOS >= 13.5", ver))
		}
		report.Checks = append(report.Checks, DoctorCheck{
			Name:   "macos_version",
			Passed: true,
			Detail: ver,
		})

	case "qemu":
		kvmFn := opts.LinuxKVMCheckFn
		if kvmFn == nil {
			kvmFn = checkLinuxKVM
		}
		if kErr := kvmFn(); kErr != nil {
			return nil, kErr
		}
		lookFn := opts.LookPathFn
		if lookFn == nil {
			lookFn = exec.LookPath
		}
		qemuBin := "qemu-system-x86_64"
		if goarch == "arm64" {
			qemuBin = "qemu-system-aarch64"
		}
		qPath, qErr := lookFn(qemuBin)
		if qErr != nil {
			return nil, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("missing %s package dependency", qemuBin))
		}
		report.Checks = append(report.Checks, DoctorCheck{
			Name:   "kvm_and_qemu",
			Passed: true,
			Detail: qPath,
		})

	case "wsl2":
		if ln, lErr := net.Listen("tcp", "127.0.0.1:22"); lErr != nil {
			return nil, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("port 127.0.0.1:22 is already occupied (%v); Lima wsl2 driver requires loopback port 22", lErr))
		} else {
			_ = ln.Close()
		}
		wslMemFn := opts.WSLMemoryLimitFn
		if wslMemFn == nil {
			wslMemFn = detectWSL2MemoryLimit
		}
		wslRAM, wErr := wslMemFn(ctx)
		if wErr != nil {
			return nil, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("WSL2 / Virtual Machine Platform prerequisite check failed: %v", wErr))
		}
		if wslRAM < reqVMRAM {
			return nil, NewRefusal(RefusalVMMemoryInsufficient, fmt.Sprintf("effective WSL2 memory %d bytes is below required vm.memory %d bytes", wslRAM, reqVMRAM))
		}
		kernelFn := opts.WSLKernelCheckFn
		if kernelFn == nil {
			kernelFn = checkWSLKernel
		}
		if kErr := kernelFn(ctx); kErr != nil {
			return nil, kErr
		}
		report.Checks = append(report.Checks, DoctorCheck{
			Name:   "wsl2",
			Passed: true,
			Detail: fmt.Sprintf("memory=%d kernel=ok", wslRAM),
		})
	}

	report.Ready = true
	return report, nil
}

func existingAncestorDir(p string) string {
	cur := filepath.Clean(p)
	for {
		if st, err := os.Stat(cur); err == nil && st.IsDir() {
			return cur
		}
		next := filepath.Dir(cur)
		if next == cur {
			return "/"
		}
		cur = next
	}
}

func detectMacOSVersion(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "sw_vers", "-productVersion").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func semverAtLeast(ver string, minMajor, minMinor int) bool {
	parts := strings.Split(strings.TrimSpace(ver), ".")
	if len(parts) == 0 {
		return false
	}
	maj, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	min := 0
	if len(parts) > 1 {
		min, _ = strconv.Atoi(parts[1])
	}
	if maj != minMajor {
		return maj > minMajor
	}
	return min >= minMinor
}

func checkLinuxKVM() error {
	f, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
	if err != nil {
		return WrapRefusal(RefusalVMHostUnsupported, "/dev/kvm is not accessible (hardware KVM acceleration required)", err)
	}
	_ = f.Close()
	return nil
}

func detectWSL2MemoryLimit(ctx context.Context) (int64, error) {
	if _, err := exec.CommandContext(ctx, "wsl.exe", "--status").CombinedOutput(); err != nil {
		return 0, err
	}
	out, err := exec.CommandContext(ctx, "wsl.exe", "-e", "awk", "/MemTotal/{print $2 * 1024}", "/proc/meminfo").Output()
	if err != nil {
		return 0, err
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, err
	}
	return val, nil
}

func checkWSLKernel(ctx context.Context) error {
	// Verify netfilter + cgroup v2 requirements for k3s inside WSL2.
	cmd := exec.CommandContext(ctx, "wsl.exe", "-e", "sh", "-c", "test -f /sys/fs/cgroup/cgroup.controllers && (test -d /proc/sys/net/netfilter || test -e /proc/net/nf_conntrack || test -e /proc/net/ip_tables_names)")
	if out, err := cmd.CombinedOutput(); err != nil {
		return WrapRefusal(RefusalGuestKernelUnsupported, fmt.Sprintf("WSL2 kernel lacks netfilter or cgroup v2 controllers (%s)", strings.TrimSpace(string(out))), err)
	}
	return nil
}

// MarshalJSONIndent serializes DoctorReport for `kakt vm doctor --json`.
func (r *DoctorReport) MarshalJSONIndent() ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}

func allocatedBytesInDir(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, iErr := d.Info()
		if iErr != nil {
			return nil
		}
		total += allocatedDiskBlocksBytes(info)
		return nil
	})
	return total
}
