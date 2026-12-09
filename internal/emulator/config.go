// Package emulator implements Kamarkat's local Agent Sandbox Mode emulator
// (kakt emu). Each instance runs as an isolated OS process backed by envtest
// (kube-apiserver + etcd), Kamarkat's real Go controllers, and local capability
// engines with zero Docker/Kind/k3d dependencies.
package emulator

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
	plakehouse "github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	"gopkg.in/yaml.v3"
)

const (
	// ModeRelease executes every declared consumer app via its pinned release
	// artifact (resolved in imageMap) so acceptance stays isolated from source edits.
	ModeRelease = "release"
	// ModeSource executes every declared consumer app via its working-tree source
	// command for local development.
	ModeSource = "source"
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
	Mode               string                       `yaml:"mode,omitempty" json:"mode,omitempty"`
	IDTokenAudience    string                       `yaml:"idTokenAudience,omitempty" json:"idTokenAudience,omitempty"`
	PostgresURL        string                       `yaml:"postgresUrl,omitempty" json:"postgresUrl,omitempty"`
	AllowedEgressHosts []string                     `yaml:"allowedEgressHosts,omitempty" json:"allowedEgressHosts,omitempty"`
	Ports              map[string]int               `yaml:"ports,omitempty" json:"ports,omitempty"`
	Capabilities       CapabilitiesConfig           `yaml:"capabilities" json:"capabilities"`
	Databases          []DatabaseDecl               `yaml:"databases,omitempty" json:"databases,omitempty"`
	Lakehouse          LakehouseConfig              `yaml:"lakehouse,omitempty" json:"lakehouse,omitempty"`
	Analytics          *analytics.Declaration       `yaml:"analytics,omitempty" json:"analytics,omitempty"` // ADR-123 §1; workloads are app names
	ImageMap           map[string]ImageTarget       `yaml:"imageMap,omitempty" json:"imageMap,omitempty"`
	Secrets            map[string]map[string]string `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Apps               []AppSpec                    `yaml:"apps,omitempty" json:"apps,omitempty"`
	Routes             []RouteSpec                  `yaml:"routes,omitempty" json:"routes,omitempty"`
	Webhooks           []WebhookSourceSpec          `yaml:"webhooks,omitempty" json:"webhooks,omitempty"`
	RepoDir            string                       `yaml:"-" json:"repoDir,omitempty"`
}

// AppSpec declares a consumer application executed by PodRunner inside the
// consumer namespace as a tenant workload.
type AppSpec struct {
	Name        string            `yaml:"name" json:"name"`
	Identity    string            `yaml:"identity,omitempty" json:"identity,omitempty"`
	ServiceName string            `yaml:"serviceName,omitempty" json:"serviceName,omitempty"`
	Artifact    AppArtifactSpec   `yaml:"artifact" json:"artifact"`
	Ports       []AppPortSpec     `yaml:"ports,omitempty" json:"ports,omitempty"`
	Env         map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Readiness   *AppReadinessSpec `yaml:"readiness,omitempty" json:"readiness,omitempty"`
	DependsOn   []string          `yaml:"dependsOn,omitempty" json:"dependsOn,omitempty"`
	// Telemetry declares this workload's own telemetry (ADR-078 addendum 12),
	// as the platform-workload chart's workload.telemetry does on a cluster.
	Telemetry *AppTelemetrySpec `yaml:"telemetry,omitempty" json:"telemetry,omitempty"`
}

// AppTelemetrySpec opts a workload in to sending metrics over OTLP (it receives
// OTEL_EXPORTER_OTLP_ENDPOINT, _PROTOCOL and OTEL_TRACES_EXPORTER) and to
// querying its application's metrics (OBSERVABILITY_QUERY_URL and _TOKEN).
// Both need capabilities.observability.
type AppTelemetrySpec struct {
	OTLP  bool `yaml:"otlp,omitempty" json:"otlp,omitempty"`
	Query bool `yaml:"query,omitempty" json:"query,omitempty"`
}

// DeclaresTelemetry reports whether any app opts in to application telemetry.
func (c Config) DeclaresTelemetry() bool {
	for _, a := range c.Apps {
		if a.Telemetry != nil && (a.Telemetry.OTLP || a.Telemetry.Query) {
			return true
		}
	}
	return false
}

// EffectiveServiceName returns the Kubernetes Service name exposing this app.
func (a AppSpec) EffectiveServiceName() string {
	if s := strings.TrimSpace(a.ServiceName); s != "" {
		return s
	}
	return a.Name
}

// AppArtifactSpec declares both release (immutable imageMap ref) and source
// (working-tree command) execution targets for an app.
type AppArtifactSpec struct {
	Release string         `yaml:"release,omitempty" json:"release,omitempty"`
	Source  *AppSourceSpec `yaml:"source,omitempty" json:"source,omitempty"`
}

// AppSourceSpec runs an app from the consumer's working tree in source mode.
type AppSourceSpec struct {
	Command []string          `yaml:"command" json:"command"`
	Workdir string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
}

// AppPortSpec declares a named loopback port owned by an app.
type AppPortSpec struct {
	Name          string `yaml:"name" json:"name"`
	ContainerPort int    `yaml:"containerPort,omitempty" json:"containerPort,omitempty"`
	Preferred     int    `yaml:"preferred,omitempty" json:"preferred,omitempty"`
	Env           string `yaml:"env,omitempty" json:"env,omitempty"`
	Internal      bool   `yaml:"internal,omitempty" json:"internal,omitempty"`
}

// AppReadinessSpec configures an app's startup probe and failure deadline.
type AppReadinessSpec struct {
	HTTP           *HTTPReadinessSpec `yaml:"http,omitempty" json:"http,omitempty"`
	TCP            *TCPReadinessSpec  `yaml:"tcp,omitempty" json:"tcp,omitempty"`
	TimeoutSeconds int                `yaml:"timeoutSeconds,omitempty" json:"timeoutSeconds,omitempty"`
}

// HTTPReadinessSpec checks an HTTP GET endpoint returning 2xx/3xx.
type HTTPReadinessSpec struct {
	Port string `yaml:"port" json:"port"`
	Path string `yaml:"path,omitempty" json:"path,omitempty"`
}

// TCPReadinessSpec checks a TCP connect probe on a declared app port.
type TCPReadinessSpec struct {
	Port string `yaml:"port" json:"port"`
}

// RouteSpec maps an AgentGateway HTTP path prefix to a declared app port.
type RouteSpec struct {
	Path           string          `yaml:"path" json:"path"`
	Target         RouteTargetSpec `yaml:"target" json:"target"`
	StripPrefix    string          `yaml:"stripPrefix,omitempty" json:"stripPrefix,omitempty"`
	Auth           string          `yaml:"auth,omitempty" json:"auth,omitempty"` // inject | verify | none
	SkipAuthPaths  []string        `yaml:"skipAuthPaths,omitempty" json:"skipAuthPaths,omitempty"`
	AllowAuthPaths []string        `yaml:"allowAuthPaths,omitempty" json:"allowAuthPaths,omitempty"`
	Audience       string          `yaml:"audience,omitempty" json:"audience,omitempty"`
}

// RouteTargetSpec identifies the app and named port backing a gateway route.
type RouteTargetSpec struct {
	App  string `yaml:"app" json:"app"`
	Port string `yaml:"port,omitempty" json:"port,omitempty"`
}

// WebhookSourceSpec declares a local external-provider webhook endpoint and
// signing secret so AgentGateway and `/__emu/webhooks/<name>` can deliver signed events.
type WebhookSourceSpec struct {
	Name            string `yaml:"name" json:"name"`
	Path            string `yaml:"path,omitempty" json:"path,omitempty"`
	Secret          string `yaml:"secret,omitempty" json:"secret,omitempty"`
	SignatureHeader string `yaml:"signatureHeader,omitempty" json:"signatureHeader,omitempty"`
	Algorithm       string `yaml:"algorithm,omitempty" json:"algorithm,omitempty"`
}

// DatabaseDecl declares a PostgreSQL database provisioned by the emulator
// using the exact same shape as universal-tenant values.yaml (ADR-120 §6).
type DatabaseDecl struct {
	Key    string              `yaml:"key" json:"key"`
	Pooler *DatabasePoolerSpec `yaml:"pooler,omitempty" json:"pooler,omitempty"`
}

// DatabasePoolerSpec declares optional pooler concurrency settings for a database.
type DatabasePoolerSpec struct {
	MaxConnections *int `yaml:"maxConnections,omitempty" json:"maxConnections,omitempty"`
}

// CapabilitiesConfig toggles Kamarkat selectable capabilities (ADR-066).
// Consumer-facing machineries are always enabled.
type CapabilitiesConfig struct {
	Credits       bool  `yaml:"credits" json:"credits"`
	Billing       bool  `yaml:"billing" json:"billing"`
	OpenFGA       bool  `yaml:"openfga" json:"openfga"`
	Observability bool  `yaml:"observability" json:"observability"`
	PlatformMCP   bool  `yaml:"platformMcp" json:"platformMcp"`
	Postgres      *bool `yaml:"postgres,omitempty" json:"postgres,omitempty"`
	Lakehouse     bool  `yaml:"lakehouse" json:"lakehouse"`
	// Analytics runs ADR-123's analytics capability; it needs the analytics:
	// declaration.
	Analytics bool `yaml:"analytics" json:"analytics"`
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
		Mode:              ModeRelease,
		IDTokenAudience:   "kakt-gateway",
		Capabilities: CapabilitiesConfig{
			Observability: true,
			PlatformMCP:   true,
		},
	}
}

// LoadConfig reads kamarkat-emu.yaml from path (falling back to DefaultConfig
// when path is empty), strictly rejecting unknown fields and validating typed references.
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
	if len(bytes.TrimSpace(data)) > 0 {
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil && err != io.EOF {
			return Config{}, fmt.Errorf("parsing emulator config %q: %w", abs, err)
		}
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
	if cfg.Mode == "" {
		cfg.Mode = def.Mode
	}
	if cfg.IDTokenAudience == "" {
		cfg.IDTokenAudience = def.IDTokenAudience
	}
	baseDir := filepath.Dir(abs)
	cfg.RepoDir = baseDir
	resolveRel := func(p string) string {
		if p != "" && !filepath.IsAbs(p) && !strings.Contains(p, "${") {
			return filepath.Clean(filepath.Join(baseDir, p))
		}
		return p
	}
	for k, target := range cfg.ImageMap {
		target.Workdir = resolveRel(target.Workdir)
		cfg.ImageMap[k] = target
	}
	for i := range cfg.Apps {
		if cfg.Apps[i].Artifact.Source != nil {
			cfg.Apps[i].Artifact.Source.Workdir = resolveRel(cfg.Apps[i].Artifact.Source.Workdir)
		}
	}
	cfg.Lakehouse.OfflineCacheDir = resolveRel(cfg.Lakehouse.OfflineCacheDir)
	cfg.Lakehouse.JavaHome25 = resolveRel(cfg.Lakehouse.JavaHome25)
	cfg.Lakehouse.JavaHome17 = resolveRel(cfg.Lakehouse.JavaHome17)
	for k, mirror := range cfg.Lakehouse.ArtifactMirrors {
		if mirror != "" && !strings.Contains(mirror, "://") {
			cfg.Lakehouse.ArtifactMirrors[k] = resolveRel(mirror)
		}
	}
	if err := ValidateConfig(cfg); err != nil {
		return Config{}, fmt.Errorf("validating emulator config %q: %w", abs, err)
	}
	return cfg, nil
}

// EffectiveMode returns normalized execution mode ("release" or "source").
func (c Config) EffectiveMode() string {
	m := strings.ToLower(strings.TrimSpace(c.Mode))
	if m == "" {
		return ModeRelease
	}
	return m
}

// EffectiveAudience returns the OIDC token audience configured for gateway/consumer tokens.
func (c Config) EffectiveAudience() string {
	if a := strings.TrimSpace(c.IDTokenAudience); a != "" {
		return a
	}
	return "kakt-gateway"
}

// CanonicalHash returns a deterministic SHA-256 digest of cfg including execution mode
// so kakt emu up/ensure never reuses a source daemon for release mode (or vice versa).
func (c Config) CanonicalHash() string {
	b, _ := json.Marshal(c) // encoding/json sorts map keys deterministically
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
