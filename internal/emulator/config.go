// Package emulator implements Kamarkat's local Agent Sandbox Mode emulator
// (kakt emu). Each instance runs as an isolated OS process backed by envtest
// (kube-apiserver + etcd), Kamarkat's real Go controllers, and local capability
// engines with zero Docker/Kind/k3d dependencies.
package emulator

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	plakehouse "github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	"gopkg.in/yaml.v3"
)

// Config defines a kamarkat-emu.yaml configuration for a consumer workspace.
type Config struct {
	Name               string                       `yaml:"name" json:"name"`
	Namespace          string                       `yaml:"namespace" json:"namespace"`
	PlatformNamespace  string                       `yaml:"platformNamespace" json:"platformNamespace"`
	TenantID           string                       `yaml:"tenantId" json:"tenantId"`
	AppID              string                       `yaml:"appId" json:"appId"`
	AppOrigin          string                       `yaml:"appOrigin" json:"appOrigin"`
	PreviewDomain      string                       `yaml:"previewDomain" json:"previewDomain"`
	NetworkPolicy      string                       `yaml:"networkPolicy" json:"networkPolicy"`
	UpstreamBFF        string                       `yaml:"upstreamBff,omitempty" json:"upstreamBff,omitempty"`
	AgentServeURL      string                       `yaml:"agentServeUrl,omitempty" json:"agentServeUrl,omitempty"`
	PostgresURL        string                       `yaml:"postgresUrl,omitempty" json:"postgresUrl,omitempty"`
	AllowedEgressHosts []string                     `yaml:"allowedEgressHosts,omitempty" json:"allowedEgressHosts,omitempty"`
	Ports              map[string]int               `yaml:"ports,omitempty" json:"ports,omitempty"`
	Capabilities       CapabilitiesConfig           `yaml:"capabilities" json:"capabilities"`
	Lakehouse          LakehouseConfig              `yaml:"lakehouse,omitempty" json:"lakehouse,omitempty"`
	ImageMap           map[string]ImageTarget       `yaml:"imageMap,omitempty" json:"imageMap,omitempty"`
	Secrets            map[string]map[string]string `yaml:"secrets,omitempty" json:"secrets,omitempty"`
}

// CapabilitiesConfig toggles Kamarkat selectable capabilities (ADR-066).
// Consumer-facing machineries are always enabled.
type CapabilitiesConfig struct {
	Credits       bool `yaml:"credits" json:"credits"`
	Billing       bool `yaml:"billing" json:"billing"`
	OpenFGA       bool `yaml:"openfga" json:"openfga"`
	Observability bool `yaml:"observability" json:"observability"`
	PlatformMCP   bool `yaml:"platformMcp" json:"platformMcp"`
	Lakehouse     bool `yaml:"lakehouse" json:"lakehouse"`
}

// LakehouseConfig configures the optional ADR-118 Iceberg lakehouse capability.
// All fields live under lakehouse: in kamarkat-emu.yaml and require PostgreSQL 18
// source (wal_level=logical) + analytics servers unless omitted outside tests.
type LakehouseConfig struct {
	SourcePostgresURL        string            `yaml:"sourcePostgresUrl,omitempty" json:"sourcePostgresUrl,omitempty"`
	AnalyticsPostgresURL     string            `yaml:"analyticsPostgresUrl,omitempty" json:"analyticsPostgresUrl,omitempty"`
	JavaHome25               string            `yaml:"javaHome25,omitempty" json:"javaHome25,omitempty"`
	JavaHome17               string            `yaml:"javaHome17,omitempty" json:"javaHome17,omitempty"`
	OfflineCacheDir          string            `yaml:"offlineCacheDir,omitempty" json:"offlineCacheDir,omitempty"`
	ArtifactMirrors          map[string]string `yaml:"artifactMirrors,omitempty" json:"artifactMirrors,omitempty"`
	Catalogs                 []string          `yaml:"catalogs,omitempty" json:"catalogs,omitempty"`
	Publications             []PublicationDecl `yaml:"publications,omitempty" json:"publications,omitempty"`
	Data                     []DataDeclaration `yaml:"data,omitempty" json:"data,omitempty"`
	ResolutionWindowMinutes  int               `yaml:"resolutionWindowMinutes,omitempty" json:"resolutionWindowMinutes,omitempty"`
	RetentionMarginMinutes   int               `yaml:"retentionMarginMinutes,omitempty" json:"retentionMarginMinutes,omitempty"`
	TrinoMemoryHeapMB        int               `yaml:"trinoMemoryHeapMb,omitempty" json:"trinoMemoryHeapMb,omitempty"`
	OLakeMemoryHeapMB        int               `yaml:"olakeMemoryHeapMb,omitempty" json:"olakeMemoryHeapMb,omitempty"`
	ReconcileLeaseTTLSeconds int               `yaml:"reconcileLeaseTtlSeconds,omitempty" json:"reconcileLeaseTtlSeconds,omitempty"`
	ReconcileIntervalSeconds int               `yaml:"reconcileIntervalSeconds,omitempty" json:"reconcileIntervalSeconds,omitempty"`
}

// DataDeclaration re-exports the shared platform lakehouse DataDeclaration.
type DataDeclaration = plakehouse.DataDeclaration

// PublicationDecl describes an ADR-118 §5 logical projection (Publication + Subscription)
// with explicit column allowlists and truncate suppression.
type PublicationDecl struct {
	Name   string             `yaml:"name" json:"name"`
	Tables []PublicationTable `yaml:"tables" json:"tables"`
}

// PublicationTable binds a source table and its allowlisted replication columns.
type PublicationTable struct {
	Schema  string   `yaml:"schema" json:"schema"`
	Table   string   `yaml:"table" json:"table"`
	Columns []string `yaml:"columns" json:"columns"`
}

// ImageTarget maps an @sha256:-pinned container image reference to a local
// command executed by the Agent Sandbox Mode Process Workload Runner.
type ImageTarget struct {
	Command       []string          `yaml:"command" json:"command"`
	Workdir       string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Env           map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	LocalPortEnvs []string          `yaml:"localPortEnvs,omitempty" json:"localPortEnvs,omitempty"`
	LocalPorts    []int             `yaml:"localPorts,omitempty" json:"localPorts,omitempty"`
}

// DefaultConfig returns a ready-to-run configuration for a consumer sandbox.
func DefaultConfig() Config {
	return Config{
		Name:              "default",
		Namespace:         "tenant-local-app",
		PlatformNamespace: "platform-ops",
		TenantID:          "local",
		AppID:             "app",
		AppOrigin:         "http://127.0.0.1:3002",
		PreviewDomain:     "preview.localhost",
		NetworkPolicy:     "cilium",
		Capabilities: CapabilitiesConfig{
			Observability: true,
			PlatformMCP:   true,
		},
	}
}

// LoadConfig reads kamarkat-emu.yaml from path (falling back to DefaultConfig
// when path is empty) and fills unset fields with defaults.
func LoadConfig(path string) (Config, error) {
	cfg := DefaultConfig()
	if path == "" {
		return cfg, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, fmt.Errorf("resolving config path %q: %w", path, err)
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return Config{}, fmt.Errorf("reading emulator config %q: %w", abs, err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing emulator config %q: %w", abs, err)
	}
	def := DefaultConfig()
	if cfg.Name == "" {
		cfg.Name = def.Name
	}
	if cfg.Namespace == "" {
		cfg.Namespace = def.Namespace
	}
	if cfg.PlatformNamespace == "" {
		cfg.PlatformNamespace = def.PlatformNamespace
	}
	if cfg.TenantID == "" {
		cfg.TenantID = def.TenantID
	}
	if cfg.AppID == "" {
		cfg.AppID = def.AppID
	}
	if cfg.AppOrigin == "" {
		cfg.AppOrigin = def.AppOrigin
	}
	if cfg.PreviewDomain == "" {
		cfg.PreviewDomain = def.PreviewDomain
	}
	if cfg.NetworkPolicy == "" {
		cfg.NetworkPolicy = def.NetworkPolicy
	}
	baseDir := filepath.Dir(abs)
	for k, target := range cfg.ImageMap {
		if target.Workdir != "" && !filepath.IsAbs(target.Workdir) {
			target.Workdir = filepath.Clean(filepath.Join(baseDir, target.Workdir))
			cfg.ImageMap[k] = target
		}
	}
	resolveRel := func(p string) string {
		if p != "" && !filepath.IsAbs(p) {
			return filepath.Clean(filepath.Join(baseDir, p))
		}
		return p
	}
	cfg.Lakehouse.OfflineCacheDir = resolveRel(cfg.Lakehouse.OfflineCacheDir)
	cfg.Lakehouse.JavaHome25 = resolveRel(cfg.Lakehouse.JavaHome25)
	cfg.Lakehouse.JavaHome17 = resolveRel(cfg.Lakehouse.JavaHome17)
	for k, mirror := range cfg.Lakehouse.ArtifactMirrors {
		if mirror != "" && !strings.Contains(mirror, "://") {
			cfg.Lakehouse.ArtifactMirrors[k] = resolveRel(mirror)
		}
	}
	return cfg, nil
}

// CanonicalHash returns a deterministic SHA-256 digest of cfg (modeled on
// alchemy's LocalProvider canonicalHash) so kakt emu ensure can detect config drift.
func (c Config) CanonicalHash() string {
	b, _ := json.Marshal(c) // encoding/json sorts map keys deterministically
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
