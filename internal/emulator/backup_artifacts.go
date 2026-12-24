package emulator

import (
	"archive/zip"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

const (
	// PinnedResticVersion is the released upstream Restic CLI version (ADR-125 §4).
	PinnedResticVersion = "0.20.0"
	// PinnedRcloneVersion is the released upstream rclone CLI version for restic copy (ADR-125 §4).
	PinnedRcloneVersion = "1.76.1"
	// PinnedPGClientVersion is the PostgreSQL client toolset (pg_dump, pg_dumpall,
	// pg_restore, psql). It equals pinnedPostgresVersion; the embedded server
	// bundle carries only initdb, pg_ctl and postgres.
	PinnedPGClientVersion = pinnedPostgresVersion
)

// BackupArtifact describes one pinned upstream release archive for kakt emu backup.
type BackupArtifact struct {
	ID        string `json:"id"`
	Version   string `json:"version"`
	AssetName string `json:"assetName"`
	URL       string `json:"url"`
	SHA256    string `json:"sha256"`
	Binary    string `json:"binary"`
}

// BackupBinaries holds the verified executables for coordinated backup and restore.
type BackupBinaries struct {
	Restic string `json:"restic"`
	Rclone string `json:"rclone"`
	// PGClientBin is the directory holding pg_dump, pg_dumpall, pg_restore and psql.
	PGClientBin string `json:"pgClientBin"`
}

// backupArtifactPins holds upstream SHA256SUMS per GOOS/GOARCH.
var backupArtifactPins = map[string]map[string]string{
	"restic": {
		"darwin/amd64": "21f0070ef2bc6f3da2e33c070628e3e026e5237ba5fcddb1f9e0e8cabdd809d5",
		"darwin/arm64": "0962c515acd9fb6937a658e9d8505200f72a6a0c6a2d334c0290b8002377dfb7",
		"linux/amd64":  "0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7",
		"linux/arm64":  "1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef",
	},
	"rclone": {
		"darwin/amd64": "e87e6578a46f1f4fc6c47f06cc998b738c6ef4499ead8409f1a85fef63386213",
		"darwin/arm64": "f8a11796fca19cf93e8f2ea9975c63ce976b48975af3f3ccf734441479eac292",
		"linux/amd64":  "76e009a1d5d9325eeec3f9e0f6140c48f7b06a8cc66cec4d8ce8f1024ffa6c31",
		"linux/arm64":  "3eef4b7ed3f71f9d8c37ab63939caafb35f61441819bb91c53b4ce5c1181c698",
	},
	"postgres-client": {
		"darwin/amd64": "9cd649259d6bf4af60a235e772c83853df215b63f4c1967c2eed7f9376aefb89",
		"darwin/arm64": "86456c0ed99d2466524eaa074db6580cf7d748b91042e252c83eaca9a9d216e7",
		"linux/amd64":  "53ca01952cb581145e4fb16b6b3b675da345a82879f350707b9f65863a0642f4",
		"linux/arm64":  "6fcf45163aa044fe58597885b0e27c4b1614c53ad088d4d0ebbbfdf5df510eaf",
	},
}

// PinnedBackupArtifacts returns the pinned released restic and rclone archives for goos/goarch.
func PinnedBackupArtifacts(goos, goarch string) ([]BackupArtifact, error) {
	platform := goos + "/" + goarch
	switch platform {
	case "darwin/arm64", "darwin/amd64", "linux/arm64", "linux/amd64":
	default:
		return nil, fmt.Errorf("backup tools publish no pinned binaries for %s", platform)
	}
	rcloneOS := goos
	if goos == "darwin" {
		rcloneOS = "osx"
	}
	resticAsset := fmt.Sprintf("restic_%s_%s_%s.bz2", PinnedResticVersion, goos, goarch)
	rcloneAsset := fmt.Sprintf("rclone-v%s-%s-%s.zip", PinnedRcloneVersion, rcloneOS, goarch)

	resticSHA := backupArtifactPins["restic"][platform]
	rcloneSHA := backupArtifactPins["rclone"][platform]
	pgSHA := backupArtifactPins["postgres-client"][platform]
	pgTriple := map[string]string{
		"darwin/amd64": "x86_64-apple-darwin",
		"darwin/arm64": "aarch64-apple-darwin",
		"linux/amd64":  "x86_64-unknown-linux-gnu",
		"linux/arm64":  "aarch64-unknown-linux-gnu",
	}[platform]
	pgAsset := fmt.Sprintf("postgresql-%s-%s.tar.gz", PinnedPGClientVersion, pgTriple)
	if resticSHA == "" || rcloneSHA == "" || pgSHA == "" {
		return nil, fmt.Errorf("incomplete SHA-256 pins for backup tools on %s", platform)
	}

	return []BackupArtifact{
		{
			ID:        "restic",
			Version:   "v" + PinnedResticVersion,
			AssetName: resticAsset,
			URL:       fmt.Sprintf("https://github.com/restic/restic/releases/download/v%s/%s", PinnedResticVersion, resticAsset),
			SHA256:    resticSHA,
			Binary:    "restic",
		},
		{
			ID:        "rclone",
			Version:   "v" + PinnedRcloneVersion,
			AssetName: rcloneAsset,
			URL:       fmt.Sprintf("https://github.com/rclone/rclone/releases/download/v%s/%s", PinnedRcloneVersion, rcloneAsset),
			SHA256:    rcloneSHA,
			Binary:    "rclone",
		},
		{
			ID:        "postgres-client",
			Version:   "v" + PinnedPGClientVersion,
			AssetName: pgAsset,
			URL:       fmt.Sprintf("https://github.com/theseus-rs/postgresql-binaries/releases/download/%s/%s", PinnedPGClientVersion, pgAsset),
			SHA256:    pgSHA,
			Binary:    filepath.Join(strings.TrimSuffix(pgAsset, ".tar.gz"), "bin", "pg_dump"),
		},
	}, nil
}

// BackupToolsCacheDir returns the shared download cache outside per-instance stateDirs.
func BackupToolsCacheDir() (string, error) {
	if p := strings.TrimSpace(os.Getenv("KAKT_EMU_BACKUP_CACHE")); p != "" {
		return p, nil
	}
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "cache", "backup"), nil
}

func backupUnpackedDir(cacheDir string, a BackupArtifact) string {
	return filepath.Join(cacheDir, "unpacked", fmt.Sprintf("%s-%s-%s-%s", a.ID, a.Version, runtime.GOOS, runtime.GOARCH))
}

// FetchBackupArtifacts downloads (cache-first), SHA-256 verifies, and unpacks restic + rclone.
func FetchBackupArtifacts(ctx context.Context) (BackupBinaries, error) {
	arts, err := PinnedBackupArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return BackupBinaries{}, err
	}
	cacheDir, err := BackupToolsCacheDir()
	if err != nil {
		return BackupBinaries{}, err
	}
	archives := filepath.Join(cacheDir, "archives")
	if err := os.MkdirAll(archives, 0o755); err != nil {
		return BackupBinaries{}, err
	}

	client := &http.Client{Timeout: 10 * time.Minute}
	var out BackupBinaries
	for _, a := range arts {
		dst := filepath.Join(archives, a.AssetName)
		if _, statErr := os.Stat(dst); os.IsNotExist(statErr) {
			if err := downloadAndVerify(ctx, client, a.URL, dst, a.SHA256); err != nil {
				return BackupBinaries{}, fmt.Errorf("downloading %s: %w", a.ID, err)
			}
		} else if err := verifyFileSHA256(dst, a.SHA256); err != nil {
			if dlErr := downloadAndVerify(ctx, client, a.URL, dst, a.SHA256); dlErr != nil {
				return BackupBinaries{}, fmt.Errorf("re-downloading %s after checksum mismatch: %w", a.ID, dlErr)
			}
		}

		if err := unpackBackupArtifact(cacheDir, dst, a); err != nil {
			return BackupBinaries{}, err
		}
		out.set(a, filepath.Join(backupUnpackedDir(cacheDir, a), a.Binary))
	}
	return out, nil
}

func (b *BackupBinaries) set(a BackupArtifact, binPath string) {
	switch a.ID {
	case "restic":
		b.Restic = binPath
	case "rclone":
		b.Rclone = binPath
	case "postgres-client":
		b.PGClientBin = filepath.Dir(binPath)
	}
}

func backupArtifactUnpacked(cacheDir string, a BackupArtifact) bool {
	unpacked := backupUnpackedDir(cacheDir, a)
	stamp, err := os.ReadFile(unpacked + ".sha256")
	return err == nil && strings.TrimSpace(string(stamp)) == a.SHA256 && isExecutableFile(filepath.Join(unpacked, a.Binary))
}

// unpackBackupArtifact unpacks an already verified archive unless its stamp is current.
func unpackBackupArtifact(cacheDir, archive string, a BackupArtifact) error {
	if backupArtifactUnpacked(cacheDir, a) {
		return nil
	}
	unpacked := backupUnpackedDir(cacheDir, a)
	binPath := filepath.Join(unpacked, a.Binary)
	if err := os.RemoveAll(unpacked); err != nil {
		return err
	}
	if err := os.MkdirAll(unpacked, 0o755); err != nil {
		return err
	}
	var err error
	switch {
	case strings.HasSuffix(a.AssetName, ".tar.gz"):
		err = unpackTarGz(archive, unpacked)
	case strings.HasSuffix(a.AssetName, ".bz2"):
		err = unpackBzip2Binary(archive, binPath)
	case strings.HasSuffix(a.AssetName, ".zip"):
		err = unpackZipBinary(archive, a.Binary, binPath)
	default:
		err = fmt.Errorf("unsupported archive format %q", a.AssetName)
	}
	if err != nil {
		return fmt.Errorf("unpacking %s: %w", a.ID, err)
	}
	if !isExecutableFile(binPath) {
		return fmt.Errorf("unpacking %s: %s is missing from %s", a.ID, a.Binary, a.AssetName)
	}
	return os.WriteFile(unpacked+".sha256", []byte(a.SHA256+"\n"), 0o644)
}

// ResolveCachedBackupTools resolves the backup tools from the shared cache without
// network access, unpacking a cached archive when its checksum matches.
func ResolveCachedBackupTools() (BackupBinaries, error) {
	return resolveCachedBackupTools("restic", "rclone", "postgres-client")
}

// ResolveCachedPGClient resolves only the PostgreSQL client tools, all the Local VM's
// guest carries: Restic and rclone run on its host.
func ResolveCachedPGClient() (string, error) {
	bins, err := resolveCachedBackupTools("postgres-client")
	return bins.PGClientBin, err
}

func resolveCachedBackupTools(ids ...string) (BackupBinaries, error) {
	arts, err := PinnedBackupArtifacts(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		return BackupBinaries{}, err
	}
	cacheDir, err := BackupToolsCacheDir()
	if err != nil {
		return BackupBinaries{}, err
	}
	var out BackupBinaries
	for _, a := range arts {
		if !slices.Contains(ids, a.ID) {
			continue
		}
		if !backupArtifactUnpacked(cacheDir, a) {
			archive := filepath.Join(cacheDir, "archives", a.AssetName)
			if err := verifyFileSHA256(archive, a.SHA256); err != nil {
				return BackupBinaries{}, fmt.Errorf("cached %s %s not found or unverified; run `kakt emu fetch backup`", a.ID, a.Version)
			}
			if err := unpackBackupArtifact(cacheDir, archive, a); err != nil {
				return BackupBinaries{}, err
			}
		}
		out.set(a, filepath.Join(backupUnpackedDir(cacheDir, a), a.Binary))
	}
	return out, nil
}

func unpackTarGz(src, destDir string) error {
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

func isExecutableFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func unpackBzip2Binary(srcBZ2, dstBin string) error {
	f, err := os.Open(srcBZ2)
	if err != nil {
		return err
	}
	defer f.Close()
	tmp := dstBin + ".tmp"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, bzip2.NewReader(f)); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dstBin)
}

func unpackZipBinary(srcZip, binaryName, dstBin string) error {
	zr, err := zip.OpenReader(srcZip)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		if filepath.Base(f.Name) != binaryName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		tmp := dstBin + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, copyErr := io.Copy(out, rc)
		_ = rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(tmp)
			return copyErr
		}
		if closeErr != nil {
			_ = os.Remove(tmp)
			return closeErr
		}
		return os.Rename(tmp, dstBin)
	}
	return fmt.Errorf("binary %q not found in %s", binaryName, srcZip)
}
