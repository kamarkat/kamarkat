package emulator

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/observability"
)

// ObservabilityArtifact is one pinned upstream VictoriaMetrics release archive
// for capabilities.observability (ADR-078 addendum 12 in Agent Sandbox Mode).
// Checksums are embedded; nothing a developer configures can replace them.
type ObservabilityArtifact struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	AssetName string `json:"assetName"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	// Binary is the executable this archive provides.
	Binary string `json:"binary"`
}

// observabilityPins are the SHA-256 checksums of the upstream release archives,
// from the release's own *_checksums.txt files, per GOOS/GOARCH.
var observabilityPins = map[string]map[string]string{
	"victoria-metrics": {
		"darwin/arm64": "2867ec3ce6f190be6c391a77d116a0bcde6a06a304799b3d248dbf97bac1f5fd",
		"darwin/amd64": "84ea6ca39c4d8d840251b1f798f3803ca937e75dea91636ad39384c5614cb053",
		"linux/arm64":  "2d09ef656cce7f6b5b7252ff2eb7e5325ee996100fcd562a18eb89693c6344ef",
		"linux/amd64":  "1be2fc4bbdbfa56ba0480e6b0aff736f0c17e5e5b8b888587b69c3a21b42114a",
	},
	"vmutils": {
		"darwin/arm64": "22192226f8f6dd7e4950630c74fa4e32a4f08e1f220913f76b14db899977f2a1",
		"darwin/amd64": "8f7f98934c4ca27a48168217e6e28a16e74a69c9d7bbd9aed96ebd275a26051e",
		"linux/arm64":  "57c567b262962a4cb8e35c0c34efe64629a3e1ea69ac0611d8d67e168df8b1e8",
		"linux/amd64":  "8eee4a98ff1665c60682475e8a8b292b8d718b63a2f023124384dd2f6a220c79",
	},
}

// PinnedObservabilityArtifacts returns the store (victoria-metrics-prod) and
// vmauth (from vmutils) archives for goos/goarch, at the version production pins.
func PinnedObservabilityArtifacts(goos, goarch string) ([]ObservabilityArtifact, error) {
	platform := goos + "/" + goarch
	switch platform {
	case "darwin/arm64", "darwin/amd64", "linux/arm64", "linux/amd64":
	default:
		return nil, fmt.Errorf("VictoriaMetrics %s publishes no binary for %s; run on darwin or linux, arm64 or amd64", observability.PinnedVictoriaMetricsVersion, platform)
	}
	v := observability.PinnedVictoriaMetricsVersion
	var out []ObservabilityArtifact
	for _, spec := range []struct{ id, binary string }{{"victoria-metrics", "victoria-metrics-prod"}, {"vmutils", "vmauth-prod"}} {
		sha := observabilityPins[spec.id][platform]
		if sha == "" {
			return nil, fmt.Errorf("no SHA-256 pin for %s %s on %s: the pin table in observability_artifacts.go is incomplete", spec.id, v, platform)
		}
		asset := fmt.Sprintf("%s-%s-%s-%s.tar.gz", spec.id, goos, goarch, v)
		out = append(out, ObservabilityArtifact{
			ID:        spec.id,
			Version:   v,
			AssetName: asset,
			URL:       "https://github.com/VictoriaMetrics/VictoriaMetrics/releases/download/" + v + "/" + asset,
			SHA256:    sha,
			Binary:    spec.binary,
		})
	}
	return out, nil
}

// ObservabilityCacheDir is the shared download cache, outside every instance's
// state, so `kakt emu down` and `/__emu/reset` keep it.
func ObservabilityCacheDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_OBSERVABILITY_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "observability"), nil
}

// ObservabilityBinaries are the verified executables the supervisor runs.
type ObservabilityBinaries struct {
	VictoriaMetrics string
	VMAuth          string
}

func observabilityUnpackedDir(cacheDir string, a ObservabilityArtifact) string {
	return filepath.Join(cacheDir, "unpacked", fmt.Sprintf("%s-%s-%s-%s", a.ID, a.Version, runtime.GOOS, runtime.GOARCH))
}

// FetchObservabilityArtifacts downloads (cache first), verifies against the
// embedded pins, and unpacks the store and vmauth for this host.
func FetchObservabilityArtifacts(ctx context.Context) (ObservabilityBinaries, error) {
	arts, err := PinnedObservabilityArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return ObservabilityBinaries{}, err
	}
	cacheDir, err := ObservabilityCacheDir()
	if err != nil {
		return ObservabilityBinaries{}, err
	}
	archives := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archives, 0o755); err != nil {
		return ObservabilityBinaries{}, err
	}
	client := &http.Client{Timeout: 10 * time.Minute}
	for _, a := range arts {
		dst := filepath.Join(archives, a.AssetName)
		if _, statErr := os.Stat(dst); os.IsNotExist(statErr) {
			if err := downloadAndVerify(ctx, client, a.URL, dst, a.SHA256); err != nil {
				return ObservabilityBinaries{}, fmt.Errorf("downloading %s: %w", a.ID, err)
			}
		} else if err := verifyFileSHA256(dst, a.SHA256); err != nil {
			return ObservabilityBinaries{}, fmt.Errorf("cached %s (%s): %w", a.ID, dst, err)
		}
		if err := ensureUnpacked(dst, observabilityUnpackedDir(cacheDir, a), a.SHA256); err != nil {
			return ObservabilityBinaries{}, fmt.Errorf("unpacking %s: %w", a.ID, err)
		}
	}
	return ResolveCachedObservabilityBinaries()
}

// ResolveCachedObservabilityBinaries finds the verified executables in the
// cache without touching the network. `kakt emu up` never downloads: a missing
// or tampered archive fails with the command that fetches it.
func ResolveCachedObservabilityBinaries() (ObservabilityBinaries, error) {
	arts, err := PinnedObservabilityArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return ObservabilityBinaries{}, err
	}
	cacheDir, err := ObservabilityCacheDir()
	if err != nil {
		return ObservabilityBinaries{}, err
	}
	found := map[string]string{}
	for _, a := range arts {
		archive := filepath.Join(cacheDir, "archives", a.AssetName)
		if err := verifyFileSHA256(archive, a.SHA256); err != nil {
			return ObservabilityBinaries{}, fmt.Errorf("observability artifact %s %s is missing or fails its pin (%v); run `kakt emu fetch observability`", a.ID, a.Version, err)
		}
		dir := observabilityUnpackedDir(cacheDir, a)
		if err := ensureUnpacked(archive, dir, a.SHA256); err != nil {
			return ObservabilityBinaries{}, fmt.Errorf("unpacking cached %s: %w", a.ID, err)
		}
		bin, ok := findInUnpacked(dir, a.Binary, false)
		if !ok {
			return ObservabilityBinaries{}, fmt.Errorf("%s has no %s under %s", a.AssetName, a.Binary, dir)
		}
		found[a.ID] = bin
	}
	return ObservabilityBinaries{VictoriaMetrics: found["victoria-metrics"], VMAuth: found["vmutils"]}, nil
}
