package emulator

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	// Pinned OLake v1.2.2 upstream source commit and verified source archive SHA-256.
	olakeVersion         = "1.2.2"
	olakeGitCommit       = "4a8fd2432e89a13d743d08a4934ba3d9ddd8a59a"
	olakeSourceArchive   = "olake-" + olakeGitCommit + ".tar.gz"
	olakeSourceSHA256    = "fca9ed6739ca115fedf9d494361a3b7d99cee325e9efd45394acca5a5a033d8f"
	olakeGoVersion       = "go1.26.11" // from datazip-inc/olake go.mod & Dockerfile
	olakeMavenVersion    = "3.9.9"     // from datazip-inc/olake Makefile (maven:3.9-eclipse-temurin-17)
	olakeMavenSHA256     = "7a9cdf674fc1703d6382f5f330b3d110ea1b512b51f1652846d9e4e8a588d766"
	olakeWriterJarName   = "olake-iceberg-java-writer-1.2.2.jar" // non-SNAPSHOT build artifact
)

// LakehouseArtifact describes a pinned upstream runtime or build-toolchain
// dependency required by capabilities.lakehouse. Checksums are strictly
// embedded; developers may supply mirror URLs only via lakehouse.artifactMirrors.
type LakehouseArtifact struct {
	ID          string `json:"id"`
	Version     string `json:"version"`
	Commit      string `json:"commit,omitempty"`
	AssetName   string `json:"assetName"`
	URL         string `json:"url"`
	MirrorPath  string `json:"mirrorPath,omitempty"`
	SHA256      string `json:"sha256"`
	Format      string `json:"format"` // tar.gz | source
	Supported   bool   `json:"supported"`
	Unsupported string `json:"unsupported,omitempty"`
}

// ResolvedLakehousePaths points to the verified binaries, JARs, and JDK homes on disk.
type ResolvedLakehousePaths struct {
	CacheDir       string
	VersityGWBin   string
	LakekeeperBin  string
	TrinoHome      string
	OLakeBin       string
	OLakeWriterJar string
	Java25Home     string
	Java17Home     string
}

// LakehouseCacheDir returns the shared download/build cache outside per-instance
// stateDir so `kakt emu down` and `/__emu/reset` preserve downloads and builds.
func LakehouseCacheDir(cfg LakehouseConfig) (string, error) {
	if p := strings.TrimSpace(cfg.OfflineCacheDir); p != "" {
		return p, nil
	}
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_LAKEHOUSE_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "lakehouse"), nil
}

// PinnedLakehouseArtifacts returns the platform-specific pinned upstream
// artifacts and source-build toolchains with embedded SHA-256 checksums.
// Developers may set lakehouse.artifactMirrors[<id>] to an HTTP(S) mirror URL
// or local tarball path, but every download is strictly verified against the
// embedded SHA-256 pin (no user-supplied checksums are accepted).
func PinnedLakehouseArtifacts(goos, goarch string, cfg LakehouseConfig) []LakehouseArtifact {
	list := []LakehouseArtifact{
		versitygwArtifact(goos, goarch),
		lakekeeperArtifact(goos, goarch),
		{
			ID:        "trino-server",
			Version:   "484",
			AssetName: "trino-server-484.tar.gz",
			URL:       "https://repo1.maven.org/maven2/io/trino/trino-server/484/trino-server-484.tar.gz",
			SHA256:    "4b2d05f2e52fcc156b2f137cabc886353e5dde782d12bf71e290ffc13463b81a",
			Format:    "tar.gz",
			Supported: true,
		},
		{
			ID:        "olake-source",
			Version:   "v" + olakeVersion,
			Commit:    olakeGitCommit,
			AssetName: olakeSourceArchive,
			URL:       "https://github.com/datazip-inc/olake/archive/" + olakeGitCommit + ".tar.gz",
			SHA256:    olakeSourceSHA256,
			Format:    "source",
			Supported: true,
		},
		temurinJDK25Artifact(goos, goarch),
		temurinJDK17Artifact(goos, goarch),
		goToolchainArtifact(goos, goarch),
		{
			ID:        "apache-maven",
			Version:   olakeMavenVersion,
			AssetName: "apache-maven-" + olakeMavenVersion + "-bin.tar.gz",
			URL:       "https://archive.apache.org/dist/maven/maven-3/" + olakeMavenVersion + "/binaries/apache-maven-" + olakeMavenVersion + "-bin.tar.gz",
			SHA256:    olakeMavenSHA256,
			Format:    "tar.gz",
			Supported: true,
		},
	}

	for i := range list {
		if mirror := strings.TrimSpace(cfg.ArtifactMirrors[list[i].ID]); mirror != "" {
			if strings.HasPrefix(mirror, "http://") || strings.HasPrefix(mirror, "https://") {
				list[i].URL = mirror
			} else {
				list[i].MirrorPath = strings.TrimPrefix(mirror, "file://")
			}
		}
	}
	return list
}

func versitygwArtifact(goos, goarch string) LakehouseArtifact {
	a := LakehouseArtifact{ID: "versitygw", Version: "v1.11.0", Format: "tar.gz"}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = "versitygw_v1.11.0_Darwin_arm64.tar.gz"
		a.SHA256 = "678555913e0eb574f38d1daef36fcc584392e9ae2bb966ee6d3d6bbab1e14c31"
		a.Supported = true
	case "darwin/amd64":
		a.AssetName = "versitygw_v1.11.0_Darwin_x86_64.tar.gz"
		a.SHA256 = "1a2b405a3c2e4d771510d528c2b1ea364d382b2afe1e3b08f0295a16613a6674"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = "versitygw_v1.11.0_Linux_arm64.tar.gz"
		a.SHA256 = "8bd88019511c288de3ce2e5f0efb86f4092a98f7067371a1a8fa461ec0cc161b"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = "versitygw_v1.11.0_Linux_x86_64.tar.gz"
		a.SHA256 = "1f075c9dc92fef232f5b3c7465711ddc5e1b062b2b6df4a3bd246a4be5b35b52"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("versitygw v1.11.0 has no binary for %s/%s", goos, goarch)
		return a
	}
	a.URL = "https://github.com/versity/versitygw/releases/download/v1.11.0/" + a.AssetName
	return a
}

func lakekeeperArtifact(goos, goarch string) LakehouseArtifact {
	a := LakehouseArtifact{ID: "lakekeeper", Version: "v0.15.1", Format: "tar.gz"}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = "lakekeeper-aarch64-apple-darwin.tar.gz"
		a.SHA256 = "6c034d4511c682723a35565016e2a4d20838353d614c1e32f88b24d81e4ff044"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = "lakekeeper-aarch64-unknown-linux-gnu.tar.gz"
		a.SHA256 = "75ae321291e114ef3a11bc5b67e3899c38051b648d6b26994477aa16b14a81e6"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = "lakekeeper-x86_64-unknown-linux-gnu.tar.gz"
		a.SHA256 = "450da6b37afce87a6e40ee94467def0664b5e879f5a8a2296b43c5a3e1796c33"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("lakekeeper v0.15.1 publishes no binary for %s/%s; run on darwin/arm64, linux/arm64, or linux/amd64", goos, goarch)
		return a
	}
	a.URL = "https://github.com/lakekeeper/lakekeeper/releases/download/v0.15.1/" + a.AssetName
	return a
}

func temurinJDK25Artifact(goos, goarch string) LakehouseArtifact {
	a := LakehouseArtifact{ID: "temurin-jdk-25", Version: "25.0.5+100000002.0.LTS", Format: "tar.gz"}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = "OpenJDK25U-jdk_aarch64_mac_hotspot_25.0.5.1_2.tar.gz"
		a.SHA256 = "248353ea41be39d5d2c1c67c7ce0ae4d1668966aacd0c5308464bc1be42f677b"
		a.Supported = true
	case "darwin/amd64":
		a.AssetName = "OpenJDK25U-jdk_x64_mac_hotspot_25.0.5.1_2.tar.gz"
		a.SHA256 = "b4b96fb7b9babd1b4faab1238e1835d0d7dd77b0690d220643c749a9ac00db36"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = "OpenJDK25U-jdk_aarch64_linux_hotspot_25.0.5.1_2.tar.gz"
		a.SHA256 = "c37879e0d08eeb1baa69fcbb7758cd455b7b1c0ceab1e2a136ccb1713c530984"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = "OpenJDK25U-jdk_x64_linux_hotspot_25.0.5.1_2.tar.gz"
		a.SHA256 = "760f91b22c3efc9bd1b64ff950598231be82928cc807e30691a0e7a2995a62c0"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("Temurin JDK 25 has no binary for %s/%s", goos, goarch)
		return a
	}
	a.URL = "https://github.com/adoptium/temurin25-binaries/releases/download/jdk-25.0.5.1%2B2/" + a.AssetName
	return a
}

func temurinJDK17Artifact(goos, goarch string) LakehouseArtifact {
	// Pinned per OLake v1.2.2 destination/iceberg/olake-iceberg-java-writer/pom.xml:
	//   <maven.compiler.source>17</maven.compiler.source>
	//   <maven.compiler.target>17</maven.compiler.target>
	//   <maven.compiler.release>17</maven.compiler.release>
	// and Dockerfile (`FROM eclipse-temurin:17-jre-noble`).
	a := LakehouseArtifact{ID: "temurin-jdk-17", Version: "17.0.21+100000002", Format: "tar.gz"}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = "OpenJDK17U-jdk_aarch64_mac_hotspot_17.0.21.1_2.tar.gz"
		a.SHA256 = "2a88ccb044a8fb00957be93245da6357c11b55717511509d147cbcc5d93b2109"
		a.Supported = true
	case "darwin/amd64":
		a.AssetName = "OpenJDK17U-jdk_x64_mac_hotspot_17.0.21.1_2.tar.gz"
		a.SHA256 = "63a1469b52a8063a9f70e539f815093f3a33ef71e6f901b5f43545dbe4e72858"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = "OpenJDK17U-jdk_aarch64_linux_hotspot_17.0.21.1_2.tar.gz"
		a.SHA256 = "1d808f4b558e9de63d8ba3ead21ffc8b9de204894eff3c19d52c1480aa17cc58"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = "OpenJDK17U-jdk_x64_linux_hotspot_17.0.21.1_2.tar.gz"
		a.SHA256 = "0b0ac5eab6db6abaec68c9913bcddb31321e5da411c45073d520d9c125e6f7b4"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("Temurin JDK 17 has no binary for %s/%s", goos, goarch)
		return a
	}
	a.URL = "https://github.com/adoptium/temurin17-binaries/releases/download/jdk-17.0.21.1%2B2/" + a.AssetName
	return a
}

func goToolchainArtifact(goos, goarch string) LakehouseArtifact {
	a := LakehouseArtifact{ID: "go-toolchain", Version: olakeGoVersion, Format: "tar.gz"}
	switch goos + "/" + goarch {
	case "darwin/arm64":
		a.AssetName = olakeGoVersion + ".darwin-arm64.tar.gz"
		a.SHA256 = "e3a42e67a7a8acf450ebada2b074c7ca863000ca514907b7185b45e8f5cdff57"
		a.Supported = true
	case "darwin/amd64":
		a.AssetName = olakeGoVersion + ".darwin-amd64.tar.gz"
		a.SHA256 = "394baae971332f2bc783d6e2004ae57101479bd3b06ed8209a3fe3570d4ce498"
		a.Supported = true
	case "linux/arm64":
		a.AssetName = olakeGoVersion + ".linux-arm64.tar.gz"
		a.SHA256 = "6c2f29b458b5add0835f18b776f69c8881a6d88428f1484a6da55755e620757e"
		a.Supported = true
	case "linux/amd64":
		a.AssetName = olakeGoVersion + ".linux-amd64.tar.gz"
		a.SHA256 = "9849f4e04ee35303714e34fbc3ac8ab44ea3e448a95aa182f91e3b9b79c710ec"
		a.Supported = true
	default:
		a.Unsupported = fmt.Sprintf("Go %s has no archive for %s/%s", olakeGoVersion, goos, goarch)
		return a
	}
	a.URL = "https://go.dev/dl/" + a.AssetName
	return a
}

// FetchLakehouseArtifacts downloads (from upstream or mirror) and SHA-256 verifies
// all pinned artifacts and builds OLake v1.2.2 from pinned source (with pinned
// Go 1.26.11, Apache Maven 3.9.9, and Temurin JDK 17) producing a non-SNAPSHOT writer JAR.
func FetchLakehouseArtifacts(ctx context.Context, cfg LakehouseConfig, skipJDKIfPresent bool) (map[string]string, error) {
	cacheDir, err := LakehouseCacheDir(cfg)
	if err != nil {
		return nil, err
	}
	archivesDir := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archivesDir, 0o755); err != nil {
		return nil, err
	}

	results := map[string]string{}
	artifacts := PinnedLakehouseArtifacts(runtime.GOOS, runtime.GOARCH, cfg)
	client := &http.Client{Timeout: 15 * time.Minute}
	unpackedByID := map[string]string{}

	for _, art := range artifacts {
		if skipJDKIfPresent && art.ID == "temurin-jdk-25" {
			if home, ok := findSystemJDKHome(ctx, cfg.JavaHome25, 25); ok {
				unpackedByID[art.ID] = home
				results[art.ID] = "using system JDK 25 (" + home + ")"
				continue
			}
		}
		if !art.Supported {
			return results, fmt.Errorf("artifact %s unsupported: %s", art.ID, art.Unsupported)
		}

		dstArchive := filepath.Join(archivesDir, art.AssetName)
		if art.MirrorPath != "" {
			if err := verifyFileSHA256(art.MirrorPath, art.SHA256); err != nil {
				return results, fmt.Errorf("mirror artifact %s (%q) failed pinned checksum: %w", art.ID, art.MirrorPath, err)
			}
			if err := copyFile(art.MirrorPath, dstArchive, 0o644); err != nil {
				return results, err
			}
		} else if _, err := os.Stat(dstArchive); os.IsNotExist(err) {
			if err := downloadAndVerify(ctx, client, art.URL, dstArchive, art.SHA256); err != nil {
				return results, fmt.Errorf("downloading %s: %w", art.ID, err)
			}
		} else {
			if err := verifyFileSHA256(dstArchive, art.SHA256); err != nil {
				return results, fmt.Errorf("cached artifact %s (%s): %w", art.ID, dstArchive, err)
			}
		}

		unpackedDir := filepath.Join(cacheDir, "unpacked", art.ID+"-"+art.Version)
		if err := ensureUnpacked(dstArchive, unpackedDir, art.SHA256); err != nil {
			return results, fmt.Errorf("unpacking %s: %w", art.ID, err)
		}
		unpackedByID[art.ID] = unpackedDir
		results[art.ID] = unpackedDir
	}

	// Locate unpacked toolchains for OLake v1.2.2 source build.
	jdk17Home, err := resolveJDK17FromUnpacked(ctx, cfg, unpackedByID["temurin-jdk-17"])
	if err != nil {
		return results, err
	}
	goHome, ok := findInUnpacked(unpackedByID["go-toolchain"], "bin", true)
	if !ok {
		return results, fmt.Errorf("go toolchain bin missing under %s", unpackedByID["go-toolchain"])
	}
	goHome = filepath.Dir(goHome)

	mvnBin, ok := findInUnpacked(unpackedByID["apache-maven"], filepath.Join("bin", "mvn"), false)
	if !ok {
		return results, fmt.Errorf("apache maven bin/mvn missing under %s", unpackedByID["apache-maven"])
	}

	olakeSrcRoot, err := locateTopLevelDir(unpackedByID["olake-source"])
	if err != nil {
		return results, err
	}

	olakeOut, err := EnsureOLakeBuiltFromSource(ctx, cacheDir, olakeSrcRoot, goHome, mvnBin, jdk17Home)
	if err != nil {
		return results, err
	}
	results["olake-built"] = olakeOut
	return results, nil
}

func resolveJDK17FromUnpacked(ctx context.Context, cfg LakehouseConfig, unpacked string) (string, error) {
	if cfg.JavaHome17 != "" {
		if ok, _ := verifyJavaHomeMajor(ctx, cfg.JavaHome17, 17); ok {
			return cfg.JavaHome17, nil
		}
	}
	if binJava, ok := findInUnpacked(unpacked, filepath.Join("bin", "java"), false); ok {
		home := filepath.Dir(filepath.Dir(binJava))
		if ok2, _ := verifyJavaHomeMajor(ctx, home, 17); ok2 {
			return home, nil
		}
	}
	return "", fmt.Errorf("temurin-jdk-17 under %s failed verification", unpacked)
}

func locateTopLevelDir(unpacked string) (string, error) {
	if _, err := os.Stat(filepath.Join(unpacked, "go.mod")); err == nil {
		return unpacked, nil
	}
	entries, err := os.ReadDir(unpacked)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if e.IsDir() {
			cand := filepath.Join(unpacked, e.Name())
			if _, err := os.Stat(filepath.Join(cand, "go.mod")); err == nil {
				return cand, nil
			}
		}
	}
	return "", fmt.Errorf("could not locate go.mod inside unpacked OLake source %s", unpacked)
}

func olakeBuiltDir(cacheDir string) string {
	return filepath.Join(cacheDir, "built", fmt.Sprintf("olake-v%s-%s-%s", olakeVersion, runtime.GOOS, runtime.GOARCH))
}

func olakeBuildStampValue() string {
	return fmt.Sprintf("src=%s|go=%s|mvn=%s|jdk17=%s|jar=%s\n", olakeSourceSHA256, olakeGoVersion, olakeMavenVersion, temurinJDK17Artifact(runtime.GOOS, runtime.GOARCH).SHA256, olakeWriterJarName)
}

// EnsureOLakeBuiltFromSource compiles OLake drivers/postgres AND the Iceberg Java
// writer JAR from pinned commit source using pinned Go, Maven, and Temurin 17,
// replacing 0.0.1-SNAPSHOT in pom.xml so no SNAPSHOT jar is produced or shipped.
func EnsureOLakeBuiltFromSource(ctx context.Context, cacheDir, srcDir, goHome, mvnBin, jdk17Home string) (string, error) {
	outDir := olakeBuiltDir(cacheDir)
	stampPath := outDir + ".stamp"
	wantStamp := olakeBuildStampValue()
	if data, err := os.ReadFile(stampPath); err == nil && string(data) == wantStamp {
		if _, bErr := os.Stat(filepath.Join(outDir, "olake")); bErr == nil {
			if _, jErr := os.Stat(filepath.Join(outDir, olakeWriterJarName)); jErr == nil {
				return outDir, nil
			}
		}
	}

	tmpWork, err := os.MkdirTemp("", "olake-build-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpWork)

	// Work on a clean copy of the verified source tree so cacheDir/unpacked stays pristine.
	srcCopy := filepath.Join(tmpWork, "src")
	if err := copyTree(srcDir, srcCopy); err != nil {
		return "", fmt.Errorf("staging OLake source copy: %w", err)
	}

	// Strip -SNAPSHOT from olake-iceberg-java-writer/pom.xml (project version 0.0.1-SNAPSHOT -> 1.2.2).
	pomPath := filepath.Join(srcCopy, "destination", "iceberg", "olake-iceberg-java-writer", "pom.xml")
	pomBytes, err := os.ReadFile(pomPath)
	if err != nil {
		return "", fmt.Errorf("reading OLake pom.xml: %w", err)
	}
	rewritten := strings.Replace(string(pomBytes), "<version>0.0.1-SNAPSHOT</version>", "<version>"+olakeVersion+"</version>", 1)
	if strings.Contains(rewritten, "SNAPSHOT") {
		return "", fmt.Errorf("refusing OLake build: SNAPSHOT remains in pom.xml")
	}
	if err := os.WriteFile(pomPath, []byte(rewritten), 0o644); err != nil {
		return "", err
	}

	m2Repo := filepath.Join(cacheDir, "m2-repository")
	_ = os.MkdirAll(m2Repo, 0o755)
	goModCache := filepath.Join(cacheDir, "gomodcache")
	goBuildCache := filepath.Join(cacheDir, "gocache")
	_ = os.MkdirAll(goModCache, 0o755)
	_ = os.MkdirAll(goBuildCache, 0o755)

	mvnCmd := exec.CommandContext(ctx, mvnBin,
		"-B",
		"-Dmaven.repo.local="+m2Repo,
		"-f", pomPath,
		"clean", "package",
		"-Dmaven.test.skip=true", "-DskipTests",
	)
	mvnCmd.Env = mergeEnv(map[string]string{
		"JAVA_HOME": jdk17Home,
		"PATH":      filepath.Join(jdk17Home, "bin") + string(os.PathListSeparator) + filepath.Dir(mvnBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	})
	if out, mErr := mvnCmd.CombinedOutput(); mErr != nil {
		return "", fmt.Errorf("building OLake Iceberg Java writer via Maven %s (%w):\n%s", olakeMavenVersion, mErr, string(out))
	}
	builtJar := filepath.Join(srcCopy, "destination", "iceberg", "olake-iceberg-java-writer", "target", olakeWriterJarName)
	if _, err := os.Stat(builtJar); err != nil {
		return "", fmt.Errorf("expected non-SNAPSHOT writer jar %s missing after Maven build", builtJar)
	}

	// Build OLake Postgres Go driver using pinned Go toolchain cleanly (CGO_ENABLED=0 GOTOOLCHAIN=local).
	goBin := filepath.Join(goHome, "bin", "go")
	driverDir := filepath.Join(srcCopy, "drivers", "postgres")
	builtBin := filepath.Join(tmpWork, "olake")
	goCmd := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-o", builtBin, "main.go")
	goCmd.Dir = driverDir
	goCmd.Env = mergeEnv(map[string]string{
		"GOROOT":      goHome,
		"GOTOOLCHAIN": "local",
		"CGO_ENABLED": "0",
		"GOMODCACHE":  goModCache,
		"GOCACHE":     goBuildCache,
		"PATH":        filepath.Join(goHome, "bin") + string(os.PathListSeparator) + os.Getenv("PATH"),
	})
	if out, gErr := goCmd.CombinedOutput(); gErr != nil {
		return "", fmt.Errorf("building OLake Go postgres driver with %s (%w):\n%s", olakeGoVersion, gErr, string(out))
	}

	_ = os.RemoveAll(outDir)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	if err := copyFile(builtBin, filepath.Join(outDir, "olake"), 0o755); err != nil {
		return "", err
	}
	if err := copyFile(builtJar, filepath.Join(outDir, olakeWriterJarName), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(stampPath, []byte(wantStamp), 0o644); err != nil {
		return "", err
	}
	return outDir, nil
}

func downloadAndVerify(ctx context.Context, client *http.Client, url, dstPath, wantSHA string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	tmp := dstPath + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, wantSHA) {
		_ = os.Remove(tmp)
		return fmt.Errorf("checksum mismatch: expected %s, got %s", wantSHA, got)
	}
	return os.Rename(tmp, dstPath)
}

func verifyFileSHA256(path, wantSHA string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, wantSHA) {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s", path, wantSHA, got)
	}
	return nil
}

func ensureUnpacked(tarGzPath, destDir, wantSHA string) error {
	stampPath := destDir + ".sha256"
	stampVal := "hardlinks-v2:" + wantSHA
	if data, err := os.ReadFile(stampPath); err == nil {
		if strings.EqualFold(strings.TrimSpace(string(data)), stampVal) {
			if st, sErr := os.Stat(destDir); sErr == nil && st.IsDir() {
				return nil
			}
		}
	}
	_ = os.RemoveAll(destDir)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	if err := extractTarGz(tarGzPath, destDir); err != nil {
		_ = os.RemoveAll(destDir)
		return err
	}
	return os.WriteFile(stampPath, []byte(stampVal+"\n"), 0o644)
}

func extractTarGz(src, destDir string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	return extractTarStream(gz, destDir)
}

func extractTarStream(r io.Reader, destDir string) error {
	tr := tar.NewReader(r)
	cleanDest := filepath.Clean(destDir) + string(os.PathSeparator)

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		target := filepath.Clean(filepath.Join(destDir, hdr.Name))
		if target != filepath.Clean(destDir) && !strings.HasPrefix(target, cleanDest) {
			return fmt.Errorf("illegal archive path %q", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0o777|0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o777|0o644)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				_ = out.Close()
				return err
			}
			_ = out.Close()
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkTarget := filepath.Clean(filepath.Join(destDir, hdr.Linkname))
			if linkTarget != filepath.Clean(destDir) && !strings.HasPrefix(linkTarget, cleanDest) {
				return fmt.Errorf("illegal hardlink target %q", hdr.Linkname)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				if cErr := copyFile(linkTarget, target, 0o644); cErr != nil {
					return err
				}
			}
		}
	}
	return nil
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func copyTree(src, dst string) error {
	return copyTreeSkipping(src, dst, map[string]bool{})
}

// copyTreeSkipping copies src to dst without the directories below src whose base name is in skip.
func copyTreeSkipping(src, dst string, skip map[string]bool) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if p != src && skip[d.Name()] {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		info, iErr := d.Info()
		if iErr != nil {
			return iErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, lErr := os.Readlink(p)
			if lErr != nil {
				return lErr
			}
			return os.Symlink(link, target)
		}
		return copyFile(p, target, info.Mode()&0o777)
	})
}

func findInUnpacked(root, relOrName string, isDir bool) (string, bool) {
	if root == "" {
		return "", false
	}
	direct := filepath.Join(root, relOrName)
	if st, err := os.Stat(direct); err == nil && st.IsDir() == isDir {
		return direct, true
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", false
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(root, e.Name(), relOrName)
		if st, err := os.Stat(candidate); err == nil && st.IsDir() == isDir {
			return candidate, true
		}
		macCandidate := filepath.Join(root, e.Name(), "Contents", "Home", relOrName)
		if st, err := os.Stat(macCandidate); err == nil && st.IsDir() == isDir {
			return macCandidate, true
		}
	}
	return "", false
}
