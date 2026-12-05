package emulator

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// LakehousePrereqReport captures the shared runtime prerequisite inspection
// used identically by `kakt emu up` / `Start` and `kakt emu check-project`.
type LakehousePrereqReport struct {
	OK           bool                   `json:"ok"`
	Diagnostics  []CompatibilityFinding `json:"diagnostics"`
	Unsupported  []string               `json:"unsupported,omitempty"`
	Resolved     ResolvedLakehousePaths `json:"-"`
}

// Error returns a formatted error listing every unsupported prerequisite cause,
// or nil when OK is true.
func (r LakehousePrereqReport) Error() error {
	if r.OK || len(r.Unsupported) == 0 {
		return nil
	}
	return fmt.Errorf("lakehouse prerequisites failed (%d unsupported):\n  - %s",
		len(r.Unsupported), strings.Join(r.Unsupported, "\n  - "))
}

// CheckLakehousePrerequisites validates all runtime requirements for
// capabilities.lakehouse: both Java runtimes (25 + 17), pinned artifact
// downloads & SHA-256 integrity, and both PostgreSQL 18 servers (versions,
// wal_level=logical, CREATEDB, REPLICATION/pg_create_subscription).
func CheckLakehousePrerequisites(ctx context.Context, cfg Config) LakehousePrereqReport {
	rep := LakehousePrereqReport{OK: true}
	addFinding := func(feature, status, note string) {
		rep.Diagnostics = append(rep.Diagnostics, CompatibilityFinding{
			Feature: feature,
			Status:  status,
			Note:    note,
		})
		if status == "unsupported" {
			rep.OK = false
			rep.Unsupported = append(rep.Unsupported, fmt.Sprintf("%s: %s", feature, note))
		}
	}

	cacheDir, err := LakehouseCacheDir(cfg.Lakehouse)
	if err != nil {
		addFinding("lakehouse/cache", "unsupported", err.Error())
		return rep
	}
	rep.Resolved.CacheDir = cacheDir

	// 1. Validate PostgreSQL 18 source & analytics servers.
	checkPGServer(ctx, "lakehouse/source-postgres", cfg.Lakehouse.SourcePostgresURL, true, addFinding)
	checkPGServer(ctx, "lakehouse/analytics-postgres", cfg.Lakehouse.AnalyticsPostgresURL, false, addFinding)

	// 2. Validate separate Java 25 (Trino) & Java 17 (OLake) homes.
	java25, err25 := resolveJDKHome(ctx, cfg.Lakehouse, 25, cacheDir)
	if err25 != nil {
		addFinding("lakehouse/jvm-25", "unsupported", err25.Error())
	} else {
		rep.Resolved.Java25Home = java25
		addFinding("lakehouse/jvm-25", "supported", fmt.Sprintf("Java 25 verified at %s", java25))
	}

	java17, err17 := resolveJDKHome(ctx, cfg.Lakehouse, 17, cacheDir)
	if err17 != nil {
		addFinding("lakehouse/jvm-17", "unsupported", err17.Error())
	} else {
		rep.Resolved.Java17Home = java17
		addFinding("lakehouse/jvm-17", "supported", fmt.Sprintf("Java 17 verified at %s", java17))
	}

	// 3. Validate pinned runtime artifacts, source-build toolchains, and SHA-256 integrity (no fallback).
	artifacts := PinnedLakehouseArtifacts(runtime.GOOS, runtime.GOARCH, cfg.Lakehouse)
	unpackedByID := map[string]string{}
	for _, art := range artifacts {
		if art.ID == "temurin-jdk-25" {
			checkOptionalCachedJDK(cacheDir, art, addFinding)
			continue
		}
		if !art.Supported {
			addFinding("lakehouse/artifact/"+art.ID, "unsupported", art.Unsupported)
			continue
		}
		resolvedPath, aErr := verifyCachedArtifact(cacheDir, art)
		if aErr != nil {
			addFinding("lakehouse/artifact/"+art.ID, "unsupported", aErr.Error())
			continue
		}
		unpackedByID[art.ID] = resolvedPath
		switch art.ID {
		case "versitygw":
			if bin, ok := findInUnpacked(resolvedPath, "versitygw", false); ok {
				rep.Resolved.VersityGWBin = bin
			} else {
				addFinding("lakehouse/artifact/versitygw", "unsupported", fmt.Sprintf("versitygw binary missing inside unpacked %s", resolvedPath))
				continue
			}
		case "lakekeeper":
			if bin, ok := findInUnpacked(resolvedPath, "lakekeeper", false); ok {
				rep.Resolved.LakekeeperBin = bin
			} else {
				addFinding("lakehouse/artifact/lakekeeper", "unsupported", fmt.Sprintf("lakekeeper binary missing inside unpacked %s", resolvedPath))
				continue
			}
		case "trino-server":
			if home, ok := findTrinoHome(resolvedPath); ok {
				rep.Resolved.TrinoHome = home
			} else {
				addFinding("lakehouse/artifact/trino-server", "unsupported", fmt.Sprintf("trino-server launcher missing inside unpacked %s", resolvedPath))
				continue
			}
		}
		addFinding("lakehouse/artifact/"+art.ID, "supported", fmt.Sprintf("%s %s verified (sha256:%s...)", art.ID, art.Version, art.SHA256[:12]))
	}

	// Verify source-built OLake v1.2.2 binary + non-SNAPSHOT Iceberg Java writer jar.
	if olakeBin, olakeJar, oErr := verifyBuiltOLake(cacheDir); oErr != nil {
		addFinding("lakehouse/artifact/olake", "unsupported", oErr.Error())
	} else {
		rep.Resolved.OLakeBin = olakeBin
		rep.Resolved.OLakeWriterJar = olakeJar
		addFinding("lakehouse/artifact/olake", "supported", fmt.Sprintf("olake v%s built from commit %s with %s (no SNAPSHOT jar)", olakeVersion, olakeGitCommit[:12], olakeWriterJarName))
	}

	// 4. Validate declarative projections (column allowlists required per ADR-118 §5).
	for _, pub := range cfg.Lakehouse.Publications {
		if pub.Name == "" {
			addFinding("lakehouse/projection", "unsupported", "publication declaration has empty name")
			continue
		}
		for _, t := range pub.Tables {
			if len(t.Columns) == 0 {
				addFinding("lakehouse/projection/"+pub.Name, "unsupported", fmt.Sprintf("publication %q table %s.%s must declare an explicit column allowlist", pub.Name, t.Schema, t.Table))
			}
		}
	}

	return rep
}

func checkOptionalCachedJDK(cacheDir string, art LakehouseArtifact, addFinding func(string, string, string)) {
	archive := filepath.Join(cacheDir, "archives", art.AssetName)
	if _, err := os.Stat(archive); err == nil {
		if vErr := verifyFileSHA256(archive, art.SHA256); vErr != nil {
			addFinding("lakehouse/artifact/"+art.ID, "unsupported", vErr.Error())
		}
	}
}

func verifyCachedArtifact(cacheDir string, art LakehouseArtifact) (string, error) {
	if strings.TrimSpace(art.SHA256) == "" {
		return "", fmt.Errorf("%s has empty SHA-256 pin", art.ID)
	}
	archivePath := filepath.Join(cacheDir, "archives", art.AssetName)
	srcPath := archivePath
	if art.MirrorPath != "" {
		srcPath = art.MirrorPath
	}
	if _, err := os.Stat(srcPath); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("missing artifact %s (%s); run `kakt emu fetch lakehouse` or configure lakehouse.offlineCacheDir", art.ID, art.AssetName)
		}
		return "", err
	}
	if err := verifyFileSHA256(srcPath, art.SHA256); err != nil {
		return "", err
	}
	unpackedDir := filepath.Join(cacheDir, "unpacked", art.ID+"-"+art.Version)
	if err := ensureUnpacked(srcPath, unpackedDir, art.SHA256); err != nil {
		return "", err
	}
	return unpackedDir, nil
}

func verifyBuiltOLake(cacheDir string) (binPath, jarPath string, err error) {
	outDir := olakeBuiltDir(cacheDir)
	stampPath := outDir + ".stamp"
	data, err := os.ReadFile(stampPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", "", fmt.Errorf("missing source-built OLake v%s bundle in %s; run `kakt emu fetch lakehouse`", olakeVersion, outDir)
		}
		return "", "", err
	}
	if string(data) != olakeBuildStampValue() {
		return "", "", fmt.Errorf("source-built OLake build stamp mismatch in %s; re-run `kakt emu fetch lakehouse`", outDir)
	}
	binPath = filepath.Join(outDir, "olake")
	jarPath = filepath.Join(outDir, olakeWriterJarName)
	if _, bErr := os.Stat(binPath); bErr != nil {
		return "", "", fmt.Errorf("missing built olake binary %s: %w", binPath, bErr)
	}
	if _, jErr := os.Stat(jarPath); jErr != nil {
		return "", "", fmt.Errorf("missing built Iceberg writer jar %s: %w", jarPath, jErr)
	}
	if strings.Contains(filepath.Base(jarPath), "SNAPSHOT") {
		return "", "", fmt.Errorf("refusing SNAPSHOT writer jar %s", jarPath)
	}
	return binPath, jarPath, nil
}

func resolveJDKHome(ctx context.Context, cfg LakehouseConfig, major int, cacheDir string) (string, error) {
	explicit := cfg.JavaHome25
	art := temurinJDK25Artifact(runtime.GOOS, runtime.GOARCH)
	if major == 17 {
		explicit = cfg.JavaHome17
		art = temurinJDK17Artifact(runtime.GOOS, runtime.GOARCH)
	}
	if explicit != "" {
		if ok, err := verifyJavaHomeMajor(ctx, explicit, major); err != nil || !ok {
			if err != nil {
				return "", fmt.Errorf("configured Java %d home %q failed verification: %w", major, explicit, err)
			}
			return "", fmt.Errorf("configured Java %d home %q is not Java %d", major, explicit, major)
		}
		return explicit, nil
	}
	// Check cached Temurin tarball first if unpacked & verified.
	unpackedDir := filepath.Join(cacheDir, "unpacked", art.ID+"-"+art.Version)
	stamp := unpackedDir + ".sha256"
	if data, err := os.ReadFile(stamp); err == nil {
		s := strings.TrimSpace(string(data))
		if strings.EqualFold(s, art.SHA256) || strings.EqualFold(s, "hardlinks-v2:"+art.SHA256) {
			if binJava, ok := findInUnpacked(unpackedDir, filepath.Join("bin", "java"), false); ok {
				home := filepath.Dir(filepath.Dir(binJava))
				if vOK, _ := verifyJavaHomeMajor(ctx, home, major); vOK {
					return home, nil
				}
			}
		}
	}
	// If archive is in cache, verify & unpack it cleanly.
	archive := filepath.Join(cacheDir, "archives", art.AssetName)
	if _, err := os.Stat(archive); err == nil {
		if err := verifyFileSHA256(archive, art.SHA256); err != nil {
			return "", err
		}
		if err := ensureUnpacked(archive, unpackedDir, art.SHA256); err != nil {
			return "", err
		}
		if binJava, ok := findInUnpacked(unpackedDir, filepath.Join("bin", "java"), false); ok {
			home := filepath.Dir(filepath.Dir(binJava))
			if vOK, _ := verifyJavaHomeMajor(ctx, home, major); vOK {
				return home, nil
			}
		}
	}
	// Fall back to verified host JDK matching exact major version (never cross-version --add-opens).
	if home, ok := findSystemJDKHome(ctx, "", major); ok {
		return home, nil
	}
	return "", fmt.Errorf("missing Java %d runtime (requires Temurin %d; no cross-version fallback permitted). Run `kakt emu fetch lakehouse` or set lakehouse.javaHome%d", major, major, major)
}

func findSystemJDKHome(ctx context.Context, preferred string, wantMajor int) (string, bool) {
	candidates := []string{}
	if preferred != "" {
		candidates = append(candidates, preferred)
	}
	envSpecific := fmt.Sprintf("JAVA_HOME_%d", wantMajor)
	if v := strings.TrimSpace(os.Getenv(envSpecific)); v != "" {
		candidates = append(candidates, v)
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.CommandContext(ctx, "/usr/libexec/java_home", "-v", strconv.Itoa(wantMajor)).Output()
		if err == nil {
			if p := strings.TrimSpace(string(out)); p != "" {
				candidates = append(candidates, p)
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("JAVA_HOME")); v != "" {
		candidates = append(candidates, v)
	}
	if p, err := exec.LookPath("java"); err == nil {
		resolved, _ := filepath.EvalSymlinks(p)
		if resolved == "" {
			resolved = p
		}
		candidates = append(candidates, filepath.Dir(filepath.Dir(resolved)))
	}
	seen := map[string]bool{}
	for _, c := range candidates {
		if c == "" || seen[c] {
			continue
		}
		seen[c] = true
		if ok, _ := verifyJavaHomeMajor(ctx, c, wantMajor); ok {
			return c, true
		}
	}
	return "", false
}

var javaVersionRe = regexp.MustCompile(`version "(\d+)`)

func verifyJavaHomeMajor(ctx context.Context, home string, wantMajor int) (bool, error) {
	javaBin := filepath.Join(home, "bin", "java")
	keytoolBin := filepath.Join(home, "bin", "keytool")
	if _, err := os.Stat(javaBin); err != nil {
		return false, err
	}
	if _, err := os.Stat(keytoolBin); err != nil {
		return false, fmt.Errorf("keytool missing at %s", keytoolBin)
	}
	out, err := exec.CommandContext(ctx, javaBin, "-version").CombinedOutput()
	if err != nil {
		return false, fmt.Errorf("running %s -version: %w", javaBin, err)
	}
	m := javaVersionRe.FindSubmatch(out)
	if len(m) < 2 {
		return false, fmt.Errorf("could not parse java -version output: %s", strings.TrimSpace(string(out)))
	}
	major, _ := strconv.Atoi(string(m[1]))
	return major == wantMajor, nil
}

func checkPGServer(ctx context.Context, feature, connURL string, isSource bool, addFinding func(string, string, string)) {
	if strings.TrimSpace(connURL) == "" {
		addFinding(feature, "unsupported", fmt.Sprintf("%s URL is not configured (set lakehouse.%s)",
			feature, map[bool]string{true: "sourcePostgresUrl", false: "analyticsPostgresUrl"}[isSource]))
		return
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := pgx.Connect(cctx, connURL)
	if err != nil {
		addFinding(feature, "unsupported", fmt.Sprintf("cannot connect to PostgreSQL: %v", err))
		return
	}
	defer conn.Close(cctx)

	var versionNumStr, walLevel string
	if err := conn.QueryRow(cctx, "SHOW server_version_num").Scan(&versionNumStr); err != nil {
		addFinding(feature, "unsupported", fmt.Sprintf("failed to inspect server_version_num: %v", err))
		return
	}
	vnum, _ := strconv.Atoi(versionNumStr)
	if vnum < 180000 {
		addFinding(feature, "unsupported", fmt.Sprintf("PostgreSQL server version %s is < 18 (180000 required for ADR-118 column-list/logical replication)", versionNumStr))
		return
	}
	if err := conn.QueryRow(cctx, "SHOW wal_level").Scan(&walLevel); err != nil {
		addFinding(feature, "unsupported", fmt.Sprintf("failed to inspect wal_level: %v", err))
		return
	}
	if strings.ToLower(strings.TrimSpace(walLevel)) != "logical" {
		roleLabel := "analytics"
		if isSource {
			roleLabel = "source"
		}
		addFinding(feature, "unsupported", fmt.Sprintf("%s PostgreSQL wal_level is %q, expected 'logical'", roleLabel, walLevel))
		return
	}

	var roleSuper, roleCreateDB, roleRepl, canCreateSub bool
	err = conn.QueryRow(cctx, `
		SELECT rolsuper, rolcreatedb, rolreplication,
		       pg_has_role(current_user, 'pg_create_subscription', 'member')
		FROM pg_roles WHERE rolname = current_user
	`).Scan(&roleSuper, &roleCreateDB, &roleRepl, &canCreateSub)
	if err != nil {
		addFinding(feature, "unsupported", fmt.Sprintf("failed to inspect current_user privileges: %v", err))
		return
	}
	if !roleSuper && !roleCreateDB {
		addFinding(feature, "unsupported", "PostgreSQL role lacks CREATEDB privilege required for per-instance database isolation")
		return
	}
	if !roleSuper && !roleRepl {
		addFinding(feature, "unsupported", "PostgreSQL role lacks REPLICATION privilege required for logical replication / OLake slots")
		return
	}
	if !isSource && !roleSuper && !canCreateSub {
		addFinding(feature, "unsupported", "analytics PostgreSQL role lacks pg_create_subscription / superuser privilege")
		return
	}
	addFinding(feature, "supported", fmt.Sprintf("PostgreSQL %s verified (CREATEDB, wal_level=logical, REPLICATION%s)", versionNumStr, map[bool]string{true: "", false: ", subscription capable"}[isSource]))
}

func findTrinoHome(root string) (string, bool) {
	if launcher, ok := findInUnpacked(root, filepath.Join("bin", "launcher"), false); ok {
		return filepath.Dir(filepath.Dir(launcher)), true
	}
	return "", false
}
