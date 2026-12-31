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
	Substrate          string                       `yaml:"substrate,omitempty" json:"substrate,omitempty"`
	EphemeralJobs      *bool                        `yaml:"ephemeralJobs,omitempty" json:"ephemeralJobs,omitempty"`
	Kubeconfig         string                       `yaml:"kubeconfig,omitempty" json:"kubeconfig,omitempty"`
	NodeIP             string                       `yaml:"nodeIp,omitempty" json:"nodeIp,omitempty"`
	VM                 VMConfig                     `yaml:"vm,omitempty" json:"vm,omitempty"`
	GatewayPort        int                          `yaml:"gatewayPort,omitempty" json:"gatewayPort,omitempty"`
	PreviewHostPort    int                          `yaml:"previewHostPort,omitempty" json:"previewHostPort,omitempty"`
	IDTokenAudience    string                       `yaml:"idTokenAudience,omitempty" json:"idTokenAudience,omitempty"`
	PostgresURL        string                       `yaml:"postgresUrl,omitempty" json:"postgresUrl,omitempty"`
	AllowedEgressHosts []string                     `yaml:"allowedEgressHosts,omitempty" json:"allowedEgressHosts,omitempty"`
	Ports              map[string]int               `yaml:"ports,omitempty" json:"ports,omitempty"`
	Capabilities       CapabilitiesConfig           `yaml:"capabilities" json:"capabilities"`
	Databases          []DatabaseDecl               `yaml:"databases,omitempty" json:"databases,omitempty"`
	Lakehouse          LakehouseConfig              `yaml:"lakehouse,omitempty" json:"lakehouse,omitempty"`
	S3                 S3Config                     `yaml:"s3,omitempty" json:"s3,omitempty"`
	Kagent             KagentConfig                 `yaml:"kagent,omitempty" json:"kagent,omitempty"`
	GitHub             GitHubConfig                 `yaml:"github,omitempty" json:"github,omitempty"`
	Gitea              GiteaConfig                  `yaml:"gitea,omitempty" json:"gitea,omitempty"`
	StandIns           []HTTPStandInConfig          `yaml:"standIns,omitempty" json:"standIns,omitempty"`
	YouTube            YouTubeConfig                `yaml:"youtube,omitempty" json:"youtube,omitempty"`
	Analytics          *analytics.Declaration       `yaml:"analytics,omitempty" json:"analytics,omitempty"` // ADR-123 §1; workloads are app names
	ImageMap           map[string]ImageTarget       `yaml:"imageMap,omitempty" json:"imageMap,omitempty"`
	Secrets            map[string]map[string]string `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	Apps               []AppSpec                    `yaml:"apps,omitempty" json:"apps,omitempty"`
	Callers            []CallerSpec                 `yaml:"callers,omitempty" json:"callers,omitempty"`
	Routes             []RouteSpec                  `yaml:"routes,omitempty" json:"routes,omitempty"`
	Webhooks           []WebhookSourceSpec          `yaml:"webhooks,omitempty" json:"webhooks,omitempty"`
	RepoDir            string                       `yaml:"-" json:"repoDir,omitempty"`
}

// HTTPStandInConfig declares a local HTTP Bearer-checking stand-in origin.
type HTTPStandInConfig struct {
	Name        string `yaml:"name" json:"name"`
	ExpectedKey string `yaml:"expectedKey" json:"expectedKey"`
}

// CallerSpec declares a cross-application caller that obtains platform tokens
// without running as a managed app process under apps[].
type CallerSpec struct {
	Name                string   `yaml:"name" json:"name"`
	AppID               string   `yaml:"appId,omitempty" json:"appId,omitempty"`
	BackendDependencies []string `yaml:"backendDependencies" json:"backendDependencies"`
}

// EffectiveAppID returns the caller application identifier recorded in target allowlists.
func (c CallerSpec) EffectiveAppID() string {
	if s := strings.TrimSpace(c.AppID); s != "" {
		return s
	}
	return strings.TrimSpace(c.Name)
}

// AppSpec declares a consumer application executed by PodRunner inside the
// consumer namespace as a tenant workload.
type AppSpec struct {
	Name                string            `yaml:"name" json:"name"`
	AppID               string            `yaml:"appId,omitempty" json:"appId,omitempty"`
	Identity            string            `yaml:"identity,omitempty" json:"identity,omitempty"`
	ServiceName         string            `yaml:"serviceName,omitempty" json:"serviceName,omitempty"`
	Mode                string            `yaml:"mode,omitempty" json:"mode,omitempty"`
	Artifact            AppArtifactSpec   `yaml:"artifact" json:"artifact"`
	Ports               []AppPortSpec     `yaml:"ports,omitempty" json:"ports,omitempty"`
	Env                 map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Readiness           *AppReadinessSpec `yaml:"readiness,omitempty" json:"readiness,omitempty"`
	DependsOn           []string          `yaml:"dependsOn,omitempty" json:"dependsOn,omitempty"`
	BackendDependencies []string          `yaml:"backendDependencies,omitempty" json:"backendDependencies,omitempty"`
	// Telemetry declares this workload's own telemetry (ADR-078 addendum 12),
	// as the platform-workload chart's workload.telemetry does on a cluster.
	Telemetry *AppTelemetrySpec `yaml:"telemetry,omitempty" json:"telemetry,omitempty"`
}

// EffectiveAppID returns the caller application identifier recorded when this
// app calls another application via backendDependencies.
func (a AppSpec) EffectiveAppID() string {
	if s := strings.TrimSpace(a.AppID); s != "" {
		return s
	}
	return strings.TrimSpace(a.Name)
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

// EffectiveMode returns this app's normalized execution mode, falling back to defaultMode.
func (a AppSpec) EffectiveMode(defaultMode string) string {
	if m := strings.ToLower(strings.TrimSpace(a.Mode)); m != "" {
		return m
	}
	m := strings.ToLower(strings.TrimSpace(defaultMode))
	if m == "" {
		return ModeRelease
	}
	return m
}

// AppArtifactSpec declares both release (immutable imageMap ref) and source
// (working-tree command) execution targets for an app, plus optional source and
// built artifact paths for stale-release build detection.
type AppArtifactSpec struct {
	Release       string         `yaml:"release,omitempty" json:"release,omitempty"`
	Exec          *AppSourceSpec `yaml:"exec,omitempty" json:"exec,omitempty"`
	Source        *AppSourceSpec `yaml:"source,omitempty" json:"source,omitempty"`
	SourcePaths   []string       `yaml:"sourcePaths,omitempty" json:"sourcePaths,omitempty"`
	ArtifactPaths []string       `yaml:"artifactPaths,omitempty" json:"artifactPaths,omitempty"`
}

// VMConfig holds VM sizing configuration read by `kakt emu` in `substrate: k3s` mode.
type VMConfig struct {
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty"`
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
	// AppHosts admits the application's own app hosts (its preview and published records) cross-origin on this
	// route (ADR-108 amendment 2026-12-25): CORS for exactly those origins, no credentials mode, and the route's own
	// authentication only, never an identity the platform holds for the person.
	AppHosts bool `yaml:"appHosts,omitempty" json:"appHosts,omitempty"`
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
	GitHub        bool  `yaml:"github" json:"github"`
	// Gitea runs a real Gitea beside, and independent of, the GitHub stand-in.
	Gitea       bool `yaml:"gitea" json:"gitea"`
	S3          bool `yaml:"s3" json:"s3"`
	OCIRegistry bool `yaml:"ociRegistry" json:"ociRegistry"`
	Kagent      bool `yaml:"kagent" json:"kagent"`
	// Analytics runs ADR-123's analytics capability; it needs the analytics:
	// declaration.
	Analytics bool `yaml:"analytics" json:"analytics"`
	// YouTube runs the YouTube stand-in (Google's OAuth, the Data API's upload,
	// video and playlist operations, and the embedded player); it needs the
	// youtube: declaration.
	YouTube bool `yaml:"youtube" json:"youtube"`
}

// YouTubeConfig declares the YouTube stand-in's Google projects (OAuth clients,
// each with its own quota) and the Google accounts that can approve them.
type YouTubeConfig struct {
	Projects []YouTubeProjectConfig `yaml:"projects,omitempty" json:"projects,omitempty"`
	Accounts []YouTubeAccountConfig `yaml:"accounts,omitempty" json:"accounts,omitempty"`
	// ProcessingSeconds is how long a complete upload processes before YouTube
	// reports it processed (default 3).
	ProcessingSeconds int `yaml:"processingSeconds,omitempty" json:"processingSeconds,omitempty"`
}

// YouTubeProjectConfig is one Google Cloud project: an OAuth client and its
// daily quota. Its client file is exported as KAKT_YOUTUBE_CLIENT_<NAME>_FILE.
type YouTubeProjectConfig struct {
	Name string `yaml:"name" json:"name"`
	// DailyUploads is videos.insert's own daily allowance (default 100).
	DailyUploads int `yaml:"dailyUploads,omitempty" json:"dailyUploads,omitempty"`
	// DailyUnits is the project's daily quota for every other operation (default 10000).
	DailyUnits int `yaml:"dailyUnits,omitempty" json:"dailyUnits,omitempty"`
}

// YouTubeAccountConfig is a Google account that can sign in; it has a channel
// unless NoChannel is set.
type YouTubeAccountConfig struct {
	Email        string `yaml:"email" json:"email"`
	ChannelTitle string `yaml:"channelTitle,omitempty" json:"channelTitle,omitempty"`
	NoChannel    bool   `yaml:"noChannel,omitempty" json:"noChannel,omitempty"`
}

// GitHubConfig configures the local GitHub App / Git / Actions / Release
// stand-in enabled by capabilities.github. Zero consumer-specific defaults
// exist here; consumers supply their own App identity, orgs, and package overrides.
type GitHubConfig struct {
	AppID            string                     `yaml:"appId,omitempty" json:"appId,omitempty"`
	Slug             string                     `yaml:"slug,omitempty" json:"slug,omitempty"`
	ClientID         string                     `yaml:"clientId,omitempty" json:"clientId,omitempty"`
	ClientSecret     string                     `yaml:"clientSecret,omitempty" json:"clientSecret,omitempty"`
	PrivateKey       string                     `yaml:"privateKey,omitempty" json:"privateKey,omitempty"`
	WebhookSecret    string                     `yaml:"webhookSecret,omitempty" json:"webhookSecret,omitempty"`
	WebhookName      string                     `yaml:"webhookName,omitempty" json:"webhookName,omitempty"`
	CallbackURL      string                     `yaml:"callbackUrl,omitempty" json:"callbackUrl,omitempty"`
	SourceHost       string                     `yaml:"sourceHost,omitempty" json:"sourceHost,omitempty"`
	TokenTTLSeconds  int64                      `yaml:"tokenTtlSeconds,omitempty" json:"tokenTtlSeconds,omitempty"`
	Apps             []GitHubAppConfig          `yaml:"apps,omitempty" json:"apps,omitempty"`
	Orgs             []GitHubOrgConfig          `yaml:"orgs,omitempty" json:"orgs,omitempty"`
	Repositories     []GitHubRepoConfig         `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Tokens           []GitHubTokenBindingConfig `yaml:"tokens,omitempty" json:"tokens,omitempty"`
	PackageOverrides map[string]string          `yaml:"packageOverrides,omitempty" json:"packageOverrides,omitempty"`
}

// GitHubAppConfig declares an additional GitHub App identity recognized by the
// local GitHub stand-in (for multi-app / actor-scoped branch protection rules).
type GitHubAppConfig struct {
	AppID      string `yaml:"appId" json:"appId"`
	Slug       string `yaml:"slug,omitempty" json:"slug,omitempty"`
	PrivateKey string `yaml:"privateKey,omitempty" json:"privateKey,omitempty"`
}

// GitHubTokenBindingConfig declares an auto-minted and proactively renewed
// installation token materialized as a 0600 file (KAKT_GITHUB_TOKEN_<NAME>_FILE)
// and/or a Kubernetes Secret in the instance namespace before expires_at.
type GitHubTokenBindingConfig struct {
	Name           string            `yaml:"name" json:"name"`
	AppID          string            `yaml:"appId,omitempty" json:"appId,omitempty"`
	InstallationID int64             `yaml:"installationId,omitempty" json:"installationId,omitempty"`
	Repositories   []string          `yaml:"repositories,omitempty" json:"repositories,omitempty"`
	Permissions    map[string]string `yaml:"permissions,omitempty" json:"permissions,omitempty"`
	SecretName     string            `yaml:"secretName,omitempty" json:"secretName,omitempty"`
	SecretKey      string            `yaml:"secretKey,omitempty" json:"secretKey,omitempty"`
	TTLSeconds     int64             `yaml:"ttlSeconds,omitempty" json:"ttlSeconds,omitempty"`
}

// EffectiveSourceHost returns the canonical HTTPS hostname used in repo html_url
// and analytics provenance (lowercase hostname without scheme or port).
func (g GitHubConfig) EffectiveSourceHost() string {
	h := strings.ToLower(strings.TrimSpace(g.SourceHost))
	if h == "" {
		return "github.local"
	}
	return h
}

// GitHubOrgConfig pre-declares an organisation / user account with an App installation.
type GitHubOrgConfig struct {
	Login          string   `yaml:"login" json:"login"`
	Type           string   `yaml:"type,omitempty" json:"type,omitempty"`
	InstallationID int64    `yaml:"installationId,omitempty" json:"installationId,omitempty"`
	UserLogin      string   `yaml:"userLogin,omitempty" json:"userLogin,omitempty"`
	AllowedApps    []string `yaml:"allowedApps,omitempty" json:"allowedApps,omitempty"`
}

// GitHubBranchProtectionRule enforces git receive-pack hook rules on matching branches.
type GitHubBranchProtectionRule struct {
	Pattern         string   `yaml:"pattern" json:"pattern"`
	AllowForcePush  bool     `yaml:"allowForcePush,omitempty" json:"allowForcePush,omitempty"`
	AllowDeletion   bool     `yaml:"allowDeletion,omitempty" json:"allowDeletion,omitempty"`
	PushPermissions string   `yaml:"pushPermissions,omitempty" json:"pushPermissions,omitempty"` // ""|"write"
	AllowedApps     []string `yaml:"allowedApps,omitempty" json:"allowedApps,omitempty"`
	// RequiredChecks and StrictChecks are GitHub's required status checks: the check names, and
	// whether a pull request must be up to date with its base before it merges.
	RequiredChecks []string `yaml:"requiredChecks,omitempty" json:"requiredChecks,omitempty"`
	StrictChecks   bool     `yaml:"strictChecks,omitempty" json:"strictChecks,omitempty"`
}

// GitHubRepoConfig pre-declares a repository hosted by the local GitHub stand-in,
// optionally seeded from a local git repository on disk and scoped to specific app IDs.
type GitHubRepoConfig struct {
	Owner             string                       `yaml:"owner" json:"owner"`
	Repo              string                       `yaml:"repo" json:"repo"`
	InstallationID    int64                        `yaml:"installationId,omitempty" json:"installationId,omitempty"`
	Private           bool                         `yaml:"private,omitempty" json:"private,omitempty"`
	DefaultBranch     string                       `yaml:"defaultBranch,omitempty" json:"defaultBranch,omitempty"`
	Description       string                       `yaml:"description,omitempty" json:"description,omitempty"`
	SourceRepo        string                       `yaml:"sourceRepo,omitempty" json:"sourceRepo,omitempty"`
	Ref               string                       `yaml:"ref,omitempty" json:"ref,omitempty"`
	AllowedApps       []string                     `yaml:"allowedApps,omitempty" json:"allowedApps,omitempty"`
	ProtectedBranches []GitHubBranchProtectionRule `yaml:"protectedBranches,omitempty" json:"protectedBranches,omitempty"`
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
// HostMountSpec declares an explicit host filesystem mount for an Actor's imageMap target.
type HostMountSpec struct {
	Path     string `yaml:"path" json:"path"`
	ReadOnly bool   `yaml:"readOnly,omitempty" json:"readOnly,omitempty"`
}

type ImageTarget struct {
	// Command stands in for the image's entrypoint: what runs when a container names no command of its own, or names
	// a program Commands does not map.
	Command []string `yaml:"command" json:"command"`
	// Commands maps a program inside the image to the host program that stands in for it, so a container whose own
	// command names that program (as Kubernetes overrides the entrypoint) runs it with its arguments.
	Commands      map[string]string `yaml:"commands,omitempty" json:"commands,omitempty"`
	Workdir       string            `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Env           map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Mounts        []HostMountSpec   `yaml:"mounts,omitempty" json:"mounts,omitempty"`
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
		for j := range cfg.Apps[i].Artifact.SourcePaths {
			cfg.Apps[i].Artifact.SourcePaths[j] = resolveRel(cfg.Apps[i].Artifact.SourcePaths[j])
		}
		for j := range cfg.Apps[i].Artifact.ArtifactPaths {
			cfg.Apps[i].Artifact.ArtifactPaths[j] = resolveRel(cfg.Apps[i].Artifact.ArtifactPaths[j])
		}
	}
	for i := range cfg.GitHub.Repositories {
		cfg.GitHub.Repositories[i].SourceRepo = resolveRel(cfg.GitHub.Repositories[i].SourceRepo)
	}
	for i := range cfg.Gitea.Repositories {
		cfg.Gitea.Repositories[i].SourceRepo = resolveRel(cfg.Gitea.Repositories[i].SourceRepo)
	}
	cfg.Gitea.OfflineCacheDir = resolveRel(cfg.Gitea.OfflineCacheDir)
	cfg.S3.OfflineCacheDir = resolveRel(cfg.S3.OfflineCacheDir)
	for k, mirror := range cfg.S3.ArtifactMirrors {
		if mirror != "" && !strings.Contains(mirror, "://") {
			cfg.S3.ArtifactMirrors[k] = resolveRel(mirror)
		}
	}
	cfg.Kagent.OfflineCacheDir = resolveRel(cfg.Kagent.OfflineCacheDir)
	for k, mirror := range cfg.Kagent.ArtifactMirrors {
		if mirror != "" && !strings.Contains(mirror, "://") {
			cfg.Kagent.ArtifactMirrors[k] = resolveRel(mirror)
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

const (
	SubstrateEnvtest = "envtest"
	SubstrateK3s     = "k3s"
)

// EffectiveSubstrate returns normalized substrate ("envtest" or "k3s").
func (c Config) EffectiveSubstrate() string {
	s := strings.ToLower(strings.TrimSpace(c.Substrate))
	if s == "" {
		return SubstrateEnvtest
	}
	return s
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
