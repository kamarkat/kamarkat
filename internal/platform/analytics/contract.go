package analytics

// Names that cross a process or product boundary (ADR-123). Each is defined
// once here. packages/analytics-cube/cube.js and server.js can't import Go:
// they hold the Cube-side ones in a single constants block that must match.
const (
	// Projected token audiences: queries to Cube, and a builder's signing call.
	CubeAudience    = "analytics-cube"
	SigningAudience = "analytics-signing"
	// ServingAudience is the platform's own: Cube's sync sidecar and a build
	// Job authenticate to the controller with it. No application holds it.
	ServingAudience = "analytics-serving"

	// Request headers a calling workload sends with its token (cube.js HEADER_*).
	HeaderScope  = "x-analytics-scope"
	HeaderDigest = "x-analytics-digest"
	// HeaderApp names the application on the controller's /meta compile probe.
	HeaderApp = "x-analytics-app"

	// Cube's REST API base and the compile probe path under it.
	CubeAPIPath  = "/cubejs-api"
	CubeMetaPath = "/v1/meta"
	// SignPath is the builder-workload signing endpoint (POST).
	SignPath = "/v1/sign"
	// ServingBundlePath is the controller's serving bundle for Cube (GET).
	ServingBundlePath = "/v1/serving"
	// BuildProjectPath is the controller's dbt project for a build Job (GET).
	BuildProjectPath = "/v1/build/project"

	// HTTP header names and values the analytics APIs use.
	HeaderAuthorization = "Authorization"
	BearerPrefix        = "Bearer "
	HeaderContentType   = "Content-Type"
	MediaTypeJSON       = "application/json"

	// Cube process environment (cube.js, server.js).
	EnvCubeRegistry = "KAMARKAT_ANALYTICS_REGISTRY"
	EnvCubeBind     = "KAMARKAT_ANALYTICS_BIND"

	// SSLModeDisable is the emulator's loopback Postgres mode (cube.js SSL_DISABLE);
	// SSLModeRequire is a cluster's, where analytics-cnpg serves TLS.
	SSLModeDisable = "disable"
	SSLModeRequire = "require"

	// ServiceAccountUserPrefix is a ServiceAccount's username in a TokenReview.
	ServiceAccountUserPrefix = "system:serviceaccount:"

	// BuildTypeBuilderWorkload is the provenance build type of a builder-workload signature.
	BuildTypeBuilderWorkload = "https://kamarkat.io/analytics/builder-workload/v1"
)

// The model contract: names an application's models and dbt project see.
const (
	// ScopeDimension is the dimension every cube must expose (§7a).
	ScopeDimension = "scope"
	// BuildTable is the build record in each serving schema (§6).
	BuildTable = "_build"
	// RefreshKeyMember is the cube property the platform owns.
	RefreshKeyMember = "refresh_key"

	// The dbt source and its two tables, bounded by the build's watermarks.
	DBTSource                    = "kamarkat"
	DBTSourceFacts               = "facts"
	DBTSourceFactsSinceLastBuild = "facts_since_last_build"
	// The dbt variables carrying both bounds.
	DBTVarWatermark                 = "kamarkat_watermark"
	DBTVarPreviousWatermark         = "kamarkat_previous_watermark"
	DBTVarRetentionBoundary         = "kamarkat_retention_boundary"
	DBTVarPreviousRetentionBoundary = "kamarkat_previous_retention_boundary"
	// DBTProfile and DBTTarget name the platform-written profile.
	DBTProfile = "kamarkat"
	DBTTarget  = "platform"
)
