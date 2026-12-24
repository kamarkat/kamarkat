package vm

import (
	"fmt"
	"sort"
)

const (
	// LimaVersion is the pinned Lima release shipped alongside kakt.
	LimaVersion = "2.3.1"

	// DefaultVMMemory is the hard 3 GiB ceiling for the guest VM (never raised automatically).
	DefaultVMMemory   = "3GiB"
	DefaultVMCPUs     = 4
	MinHostRAMBytes   = int64(8) * 1024 * 1024 * 1024
	DefaultVMRAMBytes = int64(3) * 1024 * 1024 * 1024

	GuestDataDir       = "/var/lib/kamarkat"
	GuestDataDiskSize  = "48GiB"
	GuestDataDiskBytes = int64(48) * 1024 * 1024 * 1024

	// Host space a VM really takes. Both disks are sparse, so their sizes are limits,
	// not use. Measured 2026-12-15 after a first install; the reserve keeps the host
	// from filling up, which would fail writes inside the guest.
	InstalledDataBytes   = int64(22) * 1024 * 1024 * 1024
	InstalledSystemBytes = int64(10) * 1024 * 1024 * 1024
	HostDiskReserveBytes = int64(8) * 1024 * 1024 * 1024

	// MacOSSocketPathLimit is sockaddr_un.sun_path max on macOS minus NUL.
	MacOSSocketPathLimit = 104

	// Fixed guest ports forwarded statically by Lima (§A1.3).
	GatewayGuestPort     = 8443
	PreviewHostGuestPort = 8444

	// Pinned Kubernetes / sandbox runtime / Substrate commits & releases.
	K3sVersion      = "v1.36.7+k3s1"
	GVisorRelease   = "20261012"
	SubstrateCommit = "dabcddfc"
	KagentCommit    = "92ea3e68"
)

// ImageSpec identifies a digest-pinned VM image or rootfs archive.
type ImageSpec struct {
	Location string `yaml:"location" json:"location"`
	Arch     string `yaml:"arch" json:"arch"`
	Digest   string `yaml:"digest" json:"digest"`
	Variant  string `yaml:"variant,omitempty" json:"variant,omitempty"`
}

// K3sArtifactSpec pins the k3s binary and airgap image archive per Go arch.
type K3sArtifactSpec struct {
	BinaryURL       string
	BinarySHA256    string
	AirgapURL       string
	AirgapFilename  string
	AirgapSHA256    string
}

// PinnedImageSpec pins an OCI image by repo, tag, and digest.
type PinnedImageSpec struct {
	Ref string
}

var (
	// Pinned Ubuntu 26.04 LTS (resolute/release-20261129) images per Lima arch ("aarch64", "x86_64").
	ubuntu2604CloudImages = map[string]ImageSpec{
		"aarch64": {
			Location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261129/ubuntu-26.04-server-cloudimg-arm64.img",
			Arch:     "aarch64",
			Digest:   "sha256:acb311a9343b123eab094ffd2bc21ba29dea96a39d40f24f0aff3feef1492a89",
			Variant:  "server",
		},
		"x86_64": {
			Location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261129/ubuntu-26.04-server-cloudimg-amd64.img",
			Arch:     "x86_64",
			Digest:   "sha256:28e6cfe70a195c262710462f8047639f7948b48adcb4a3f1417fe1a53850ab6d",
			Variant:  "server",
		},
	}

	// Pinned Ubuntu 26.04 LTS WSL2 tar rootfs per Lima arch ("aarch64", "x86_64").
	ubuntu2604WSLRootfs = map[string]ImageSpec{
		"aarch64": {
			Location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261129/ubuntu-26.04-server-cloudimg-arm64-root.tar.xz",
			Arch:     "aarch64",
			Digest:   "sha256:193129bca8091eaffdb0f28a3b194b726fa9430838dc6edad05dda6dc92e12f6",
		},
		"x86_64": {
			Location: "https://cloud-images.ubuntu.com/releases/resolute/release-20261129/ubuntu-26.04-server-cloudimg-amd64-root.tar.xz",
			Arch:     "x86_64",
			Digest:   "sha256:f14ebc252fe9040dc92010ac27da1180cac10051019150552395e7041419d9d2",
		},
	}

	k3sArtifacts = map[string]K3sArtifactSpec{
		"arm64": {
			BinaryURL:      "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s-arm64",
			BinarySHA256:   "07c1f431b6fb6a809092a530fe3050215592b6a853f1918b8273dcfc9406b21b",
			AirgapURL:      "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s-airgap-images-arm64.tar.zst",
			AirgapFilename: "k3s-airgap-images-arm64.tar.zst",
			AirgapSHA256:   "d81cb3c154ffde6655c19f376cb594efca0393b438fd58f5bd65041d38baab0c",
		},
		"amd64": {
			BinaryURL:      "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s",
			BinarySHA256:   "4fb5ac92de0e3a374e84120d2b4b593aa70e2b48a15a5f75fe5b609bf056122f",
			AirgapURL:      "https://github.com/k3s-io/k3s/releases/download/v1.36.7%2Bk3s1/k3s-airgap-images-amd64.tar.zst",
			AirgapFilename: "k3s-airgap-images-amd64.tar.zst",
			AirgapSHA256:   "c7b8304be598b57acfe2a992b84e0e51c683ce17f0a609d694405d202689d4a0",
		},
	}

	gvisorSHA512 = map[string]string{
		"aarch64": "2fe7425abd16ad6ca649ab9bc3d7e8e76756834d86ffcc08dbe97c82c3b7262a7d6401f23632f2b296649cc1408b560416b2ab65a4043aa123fc7b90f3a1b2e2",
		"x86_64":  "9606445eed5aedfcf05310e7ccef61d994089914c6622fc82624c24d2b18db1b2210f40e40a7be27b8b7772859de7d95c501b4eba66423053c960bf671377c5e",
	}

	// Per-driver top-level YAML property allowlists matching pinned Lima v2 drivers:
	// - vz: feature-references/desktop/lima/pkg/driver/vz/vz_driver_darwin.go
	// - wsl2: feature-references/desktop/lima/pkg/driver/wsl2/wsl_driver_windows.go
	// - qemu: feature-references/desktop/lima/pkg/driver/qemu/qemu_driver.go
	driverKnownYAMLProperties = map[string][]string{
		"vz": {
			"AdditionalDisks",
			"Arch",
			"Audio",
			"BlockDevices",
			"CACertificates",
			"Containerd",
			"CopyToHost",
			"CPUs",
			"CPUType",
			"Disk",
			"DNS",
			"Env",
			"Firmware",
			"GuestInstallPrefix",
			"HostResolver",
			"Images",
			"Memory",
			"Message",
			"MinimumLimaVersion",
			"Mounts",
			"MountType",
			"MountTypesUnsupported",
			"MountInotify",
			"NestedVirtualization",
			"NetworkOpts",
			"Networks",
			"OS",
			"OsOpts",
			"Param",
			"Plain",
			"PortForwards",
			"Probes",
			"PropagateProxyEnv",
			"Provision",
			"Rosetta",
			"SSH",
			"TimeZone",
			"TPM",
			"UpgradePackages",
			"User",
			"Video",
			"VMType",
			"VMOpts",
		},
		"wsl2": {
			"Arch",
			"Audio",
			"Containerd",
			"CopyToHost",
			"CPUType",
			"Disk",
			"DNS",
			"Env",
			"HostResolver",
			"Images",
			"Message",
			"Mounts",
			"MountType",
			"NetworkOpts",
			"Param",
			"Plain",
			"PortForwards",
			"Probes",
			"PropagateProxyEnv",
			"Provision",
			"SSH",
			"TPM",
			"VMType",
		},
		"qemu": {
			"AdditionalDisks",
			"Arch",
			"Audio",
			"CACertificates",
			"Containerd",
			"CopyToHost",
			"CPUs",
			"CPUType",
			"Disk",
			"DNS",
			"Env",
			"Firmware",
			"GuestInstallPrefix",
			"HostResolver",
			"Images",
			"Memory",
			"Message",
			"MinimumLimaVersion",
			"Mounts",
			"MountType",
			"MountTypesUnsupported",
			"MountInotify",
			"NestedVirtualization",
			"NetworkOpts",
			"Networks",
			"OS",
			"OsOpts",
			"Param",
			"Plain",
			"PortForwards",
			"Probes",
			"PropagateProxyEnv",
			"Provision",
			"SSH",
			"TimeZone",
			"UpgradePackages",
			"User",
			"Video",
			"VMType",
			"VMOpts",
		},
	}
)

// LimaArch maps Go runtime GOARCH to Lima arch names ("aarch64", "x86_64").
func LimaArch(goarch string) (string, error) {
	switch goarch {
	case "arm64":
		return "aarch64", nil
	case "amd64":
		return "x86_64", nil
	default:
		return "", NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("unsupported CPU architecture %q (supported: arm64, amd64)", goarch))
	}
}

// DriverForHost returns the fixed Lima vmType for the host OS (never auto-selected or fallen back).
func DriverForHost(goos, goarch string) (string, error) {
	if _, err := LimaArch(goarch); err != nil {
		return "", err
	}
	switch goos {
	case "darwin":
		return "vz", nil
	case "windows":
		return "wsl2", nil
	case "linux":
		return "qemu", nil
	default:
		return "", NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("unsupported host OS %q (supported: darwin, windows, linux)", goos))
	}
}

// PinnedImageFor returns the pinned Ubuntu 26.04 image for vmType and Go arch.
func PinnedImageFor(vmType, goarch string) (ImageSpec, error) {
	arch, err := LimaArch(goarch)
	if err != nil {
		return ImageSpec{}, err
	}
	if vmType == "wsl2" {
		spec, ok := ubuntu2604WSLRootfs[arch]
		if !ok {
			return ImageSpec{}, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("no pinned WSL2 rootfs for arch %q", goarch))
		}
		return spec, nil
	}
	spec, ok := ubuntu2604CloudImages[arch]
	if !ok {
		return ImageSpec{}, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("no pinned cloud image for arch %q", goarch))
	}
	return spec, nil
}

// K3sArtifactFor returns pinned k3s URL and hashes for goarch ("arm64" or "amd64").
func K3sArtifactFor(goarch string) (K3sArtifactSpec, error) {
	spec, ok := k3sArtifacts[goarch]
	if !ok {
		return K3sArtifactSpec{}, NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("no pinned k3s artifact for arch %q", goarch))
	}
	return spec, nil
}

// GVisorReleaseURLAndSHA512 returns the pinned gVisor release tarball URL and SHA-512 digest.
func GVisorReleaseURLAndSHA512(goarch string) (urlStr, sha512Hex string, err error) {
	arch, err := LimaArch(goarch)
	if err != nil {
		return "", "", err
	}
	sum, ok := gvisorSHA512[arch]
	if !ok {
		return "", "", NewRefusal(RefusalVMHostUnsupported, fmt.Sprintf("no pinned gVisor release for arch %q", goarch))
	}
	return fmt.Sprintf("https://storage.googleapis.com/gvisor/releases/release/%s/%s/gvisor.tar.bz2", GVisorRelease, arch), sum, nil
}

// KnownYAMLProperties returns a sorted copy of the allowlisted top-level LimaYAML fields for vmType.
func KnownYAMLProperties(vmType string) ([]string, bool) {
	props, ok := driverKnownYAMLProperties[vmType]
	if !ok {
		return nil, false
	}
	out := append([]string(nil), props...)
	sort.Strings(out)
	return out, true
}
