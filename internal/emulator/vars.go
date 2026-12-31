package emulator

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/kamarkat/kamarkat/internal/platform/observability"
)

var manifestVarRe = regexp.MustCompile(`\$\{([^}]*)\}`)

// knownBindings lists every ${binding.<KAKT_NAME>} key exported by the emulator.
// Optional capability bindings are rejected if referenced when their capability is off.
var requiredKnownBindings = map[string]bool{
	"KAKT_ENV":                                true,
	"KAKT_IN_CLUSTER":                         true,
	"KAKT_EMU_URL":                            true,
	"KAKT_EMU_INSTANCE":                       true,
	"KAKT_EMU_MODE":                           true,
	"KAKT_K8S_API_URL":                        true,
	"KAKT_K8S_NAMESPACE":                      true,
	"KAKT_K8S_NODE_HOST":                      true,
	"KAKT_KUBECONFIG":                         true,
	"KAKT_OIDC_ISSUER_URL":                    true,
	"KAKT_OIDC_JWKS_URL":                      true,
	"KAKT_OIDC_ORG_ID":                        true,
	"KAKT_OIDC_CLIENT_ID":                     true,
	"KAKT_OIDC_CLIENT_SECRET":                 true,
	"KAKT_ID_TOKEN_AUDIENCE":                  true,
	"KAKT_OIDC_BACKEND_PROJECT_ID_CREDITS":    true,
	"KAKT_OIDC_BACKEND_PROJECT_ID_BILLING":    true,
	"KAKT_GATEWAY_URL":                        true,
	"KAKT_CALLBACK_PUBLIC_BASE_URL":           true,
	"KAKT_PREVIEW_ACCESS_URL":                 true,
	"KAKT_PREVIEW_HOST_URL":                   true,
	"KAKT_S3_ENDPOINT":                        true,
	"KAKT_WORKSPACE_SYNC_URL":                 true,
	"KAKT_AGENT_VAULT_URL":                    true,
	"KAKT_OTEL_EXPORTER_OTLP_ENDPOINT":        true,
	"KAKT_MCP_URL":                            true,
	"KAKT_CA_CERT":                            true,
	"KAKT_CA_BUNDLE":                          true,
	"KAKT_SSL_CERT_FILE":                      true,
	"KAKT_SANDBOX_CPU_REQUEST":                true,
	"KAKT_SANDBOX_MEMORY_REQUEST":             true,
	"KAKT_SANDBOX_EPHEMERAL_STORAGE_REQUEST":  true,
	"KAKT_AGENT_VAULT_SECRET_NAME":            true,
	"KAKT_K8S_AGENT_VAULT_IMAGE":              true,
}

var capabilityBindingNames = map[string]string{
	"KAKT_CREDITS_URL":                   "credits",
	"KAKT_BILLING_URL":                   "billing",
	"KAKT_GITHUB_API_URL":                "github",
	"KAKT_GITHUB_WEB_URL":                "github",
	"KAKT_GITHUB_PROXY_URL":              "github",
	"KAKT_GITHUB_SOURCE_HOST":            "github",
	"KAKT_YOUTUBE_API_URL":               "youtube",
	"KAKT_YOUTUBE_EMBED_URL":             "youtube",
	"KAKT_GITEA_URL":                     "gitea",
	"KAKT_GITEA_ADMIN_FILE":              "gitea",
	"KAKT_OPENFGA_API_URL":               "openfga",
	"KAKT_OPENFGA_API_TOKEN":             "openfga",
	"KAKT_OPENFGA_MAX_TUPLES_PER_WRITE":  "openfga",
	"KAKT_TRINO_URL":                     "lakehouse",
	"KAKT_TRINO_CA_BUNDLE":               "lakehouse",
	"KAKT_TRINO_TRUSTSTORE_PATH":         "lakehouse",
	"KAKT_TRINO_TRUSTSTORE_PASSWORD":     "lakehouse",
	"KAKT_LAKEKEEPER_URL":                "lakehouse",
	"KAKT_LAKEKEEPER_CATALOG_URL":        "lakehouse",
	"KAKT_OPA_URL":                       "lakehouse",
	"KAKT_TRINO_QUERY_EVENTS_URL":        "lakehouse",
	"KAKT_RECONCILER_CREDENTIALS_FILE":   "lakehouse",
	"KAKT_EXECUTOR_CREDENTIALS_FILE":     "lakehouse",
	"KAKT_LAKEHOUSE_CATALOG":             "lakehouse",
	"KAKT_S3_REGION":                     "s3",
	"KAKT_S3_CREDENTIALS_FILE":           "s3",
	"KAKT_S3_FORCE_PATH_STYLE":           "s3",
	"KAKT_OCI_REGISTRY":                  "ociRegistry",
	"KAKT_NPM_REGISTRY":                  "npmRegistryUrl",
	"KAKT_KAGENT_API_URL":                "kagent",
	"KAKT_KAGENT_GATEWAY_URL":            "kagent",
	"KAKT_KAGENT_ATEAPI_URL":             "kagent",
	"KAKT_KAGENT_ROUTER_URL":             "kagent",
	"KAKT_KAGENT_AGENT_NAMESPACE":        "kagent",
	"KAKT_KAGENT_CALLER_TOKEN_FILE":      "kagent",
	"KAKT_KAGENT_ACTOR_ISSUER":           "kagent",
	"KAKT_KAGENT_ACTOR_JWKS_URL":         "kagent",
}

// AppPortTable maps appName -> portName -> allocated loopback port.
type AppPortTable map[string]map[string]int

var dbKeyPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// PostgresBindingName returns the exported binding environment variable for a
// declared database key (ADR-120 §6), e.g. "main" -> "KAKT_POSTGRES_MAIN_URL".
func PostgresBindingName(key string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(key), "-", "_"))
	return "KAKT_POSTGRES_" + norm + "_URL"
}

// GitHubTokenBindingName returns the exported binding environment variable for
// a declared github.tokens[] entry, e.g. "sdk" -> "KAKT_GITHUB_TOKEN_SDK_FILE".
func GitHubTokenBindingName(name string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "KAKT_GITHUB_TOKEN_" + norm + "_FILE"
}

// StandInBindingName returns the exported binding environment variable for a
// declared standIns[] entry, e.g. "tavily" -> "KAKT_STANDIN_TAVILY_URL".
func StandInBindingName(name string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "KAKT_STANDIN_" + norm + "_URL"
}

// ValidateConfig performs static validation across execution mode, declared apps,
// dependency cycles, routes, webhooks, and typed manifest references (${...}).
// Any invalid declaration or unresolved reference returns an explicit error.
func ValidateConfig(cfg Config) error {
	if err := validateYouTubeConfig(cfg); err != nil {
		return err
	}
	seenStandIns := make(map[string]bool, len(cfg.StandIns))
	for i, s := range cfg.StandIns {
		name := strings.TrimSpace(s.Name)
		if !dbKeyPattern.MatchString(name) {
			return fmt.Errorf("standIns[%d].name %q must match ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$", i, s.Name)
		}
		if seenStandIns[name] {
			return fmt.Errorf("duplicate standIns entry %q", name)
		}
		seenStandIns[name] = true
		if strings.TrimSpace(s.ExpectedKey) == "" {
			return fmt.Errorf("standIns[%d] (%s).expectedKey is required", i, name)
		}
	}
	if cfg.Capabilities.Postgres != nil {
		return fmt.Errorf("capabilities.postgres is removed (ADR-120): declare entries in databases[] with key instead (for example: databases: [{key: main}])")
	}
	seenDBs := make(map[string]bool, len(cfg.Databases))
	for i, db := range cfg.Databases {
		k := strings.TrimSpace(db.Key)
		if k == "" {
			return fmt.Errorf("databases[%d].key is required (ADR-120)", i)
		}
		if !dbKeyPattern.MatchString(k) {
			return fmt.Errorf("databases[%d].key %q must match ^[a-z0-9]([-a-z0-9]*[a-z0-9])?$", i, k)
		}
		if seenDBs[k] {
			return fmt.Errorf("duplicate database key %q in databases[]", k)
		}
		seenDBs[k] = true
		if len(cfg.TenantID)+len(cfg.AppID)+len(k) > 49 {
			return fmt.Errorf("tenantId (%d), appId (%d) and databases[%q].key (%d) exceed 49 characters (postgres 63-byte identifier budget)", len(cfg.TenantID), len(cfg.AppID), k, len(k))
		}
		if db.Pooler != nil && db.Pooler.MaxConnections != nil && *db.Pooler.MaxConnections < 1 {
			return fmt.Errorf("databases[%q].pooler.maxConnections must be at least 1 (got %d)", k, *db.Pooler.MaxConnections)
		}
	}
	if cfg.Capabilities.Kagent && strings.TrimSpace(cfg.Kagent.WorkerPoolName) == "" {
		return fmt.Errorf("KagentConfigIncomplete: capabilities.kagent requires kagent.workerPoolName")
	}
	substrate := cfg.EffectiveSubstrate()
	switch substrate {
	case SubstrateEnvtest, SubstrateK3s:
	default:
		return fmt.Errorf("EmuSubstrateMismatch: unsupported substrate %q (expected %q or %q)", cfg.Substrate, SubstrateEnvtest, SubstrateK3s)
	}
	if substrate == SubstrateK3s {
		if cfg.EphemeralJobs == nil {
			return fmt.Errorf("ephemeralJobs is required in substrate: k3s mode (declare ephemeralJobs: false or true)")
		}
		if *cfg.EphemeralJobs {
			return fmt.Errorf("EphemeralJobsNotDelivered: ephemeralJobs: true is refused until Cilium and sandboxed runtime are delivered")
		}
		if len(cfg.ImageMap) > 0 {
			return fmt.Errorf("EmuSubstrateMismatch: imageMap is host-mode only and cannot be used with substrate: k3s")
		}
		if strings.TrimSpace(cfg.Kagent.OfflineCacheDir) != "" {
			return fmt.Errorf("EmuSubstrateMismatch: kagent.offlineCacheDir is host-mode only and cannot be used with substrate: k3s")
		}
		if cfg.GatewayPort <= 0 || cfg.PreviewHostPort <= 0 || cfg.GatewayPort == cfg.PreviewHostPort {
			return fmt.Errorf("EmuSubstrateMismatch: substrate: k3s requires distinct fixed gatewayPort and previewHostPort")
		}
		if cfg.Capabilities.Kagent {
			if err := validateK3sKagentSizing(cfg); err != nil {
				return err
			}
		}
	}
	if err := validateAnalyticsConfig(cfg); err != nil {
		return err
	}
	if err := validateGitHubConfig(cfg); err != nil {
		return err
	}
	if err := validateGiteaConfig(cfg); err != nil {
		return err
	}
	mode := cfg.EffectiveMode()
	if mode != ModeRelease && mode != ModeSource {
		return fmt.Errorf("invalid mode %q (expected %q or %q)", cfg.Mode, ModeRelease, ModeSource)
	}

	appByName := make(map[string]AppSpec, len(cfg.Apps))
	appPorts := make(map[string]map[string]AppPortSpec, len(cfg.Apps))
	svcNames := make(map[string]string, len(cfg.Apps))

	for _, app := range cfg.Apps {
		name := strings.TrimSpace(app.Name)
		if name == "" {
			return fmt.Errorf("app declaration is missing required name")
		}
		if _, dup := appByName[name]; dup {
			return fmt.Errorf("duplicate app name %q", name)
		}
		appByName[name] = app

		svc := app.EffectiveServiceName()
		if prev, dupSvc := svcNames[svc]; dupSvc {
			return fmt.Errorf("apps %q and %q collide on serviceName %q", prev, name, svc)
		}
		svcNames[svc] = name

		if app.Telemetry != nil && (app.Telemetry.OTLP || app.Telemetry.Query) {
			if !cfg.Capabilities.Observability {
				return fmt.Errorf("app %q declares telemetry but capabilities.observability is false", name)
			}
			for _, k := range observability.ReservedWorkloadEnv {
				_, inEnv := app.Env[k]
				inSource := false
				if app.Artifact.Source != nil {
					_, inSource = app.Artifact.Source.Env[k]
				}
				if inEnv || inSource {
					return fmt.Errorf("app %q sets %s, which telemetry provides: remove it from env (ADR-078 addendum 12)", name, k)
				}
			}
		}

		// R2: Host mode requires release + source artifacts; substrate: k3s accepts packaged artifact.exec without imageMap.
		if rawAppMode := strings.ToLower(strings.TrimSpace(app.Mode)); rawAppMode != "" && rawAppMode != ModeRelease && rawAppMode != ModeSource {
			return fmt.Errorf("app %q has invalid mode %q (expected %q or %q)", name, app.Mode, ModeRelease, ModeSource)
		}
		hasExec := app.Artifact.Exec != nil && len(app.Artifact.Exec.Command) > 0
		if substrate == SubstrateK3s && app.EffectiveMode(mode) == ModeRelease && hasExec {
			// Packaged release app runs directly in guest without imageMap.
		} else {
			if strings.TrimSpace(app.Artifact.Release) == "" {
				return fmt.Errorf("app %q must declare artifact.release (pinned ref in imageMap)", name)
			}
			if app.Artifact.Source == nil || len(app.Artifact.Source.Command) == 0 {
				return fmt.Errorf("app %q must declare artifact.source.command", name)
			}
			if app.EffectiveMode(mode) == ModeRelease {
				if _, ok := resolveImageTargetMap(cfg.ImageMap, app.Artifact.Release); !ok {
					return fmt.Errorf("app %q release artifact %q not found in imageMap (mode=%s)", name, app.Artifact.Release, app.EffectiveMode(mode))
				}
			}
		}

		pm := make(map[string]AppPortSpec, len(app.Ports))
		for _, p := range app.Ports {
			pn := strings.TrimSpace(p.Name)
			if pn == "" {
				return fmt.Errorf("app %q declares a port without a name", name)
			}
			if _, dup := pm[pn]; dup {
				return fmt.Errorf("app %q declares duplicate port %q", name, pn)
			}
			if p.Preferred < 0 || p.Preferred > 65535 {
				return fmt.Errorf("app %q port %q has invalid preferred port %d", name, pn, p.Preferred)
			}
			if p.ContainerPort < 0 || p.ContainerPort > 65535 {
				return fmt.Errorf("app %q port %q has invalid containerPort %d", name, pn, p.ContainerPort)
			}
			pm[pn] = p
		}
		appPorts[name] = pm

		if app.Readiness != nil {
			if app.Readiness.HTTP != nil && app.Readiness.TCP != nil {
				return fmt.Errorf("app %q readiness cannot set both http and tcp", name)
			}
			if app.Readiness.HTTP != nil {
				pn := strings.TrimSpace(app.Readiness.HTTP.Port)
				if _, ok := pm[pn]; !ok {
					return fmt.Errorf("app %q readiness.http.port %q is not declared in ports", name, pn)
				}
			}
			if app.Readiness.TCP != nil {
				pn := strings.TrimSpace(app.Readiness.TCP.Port)
				if _, ok := pm[pn]; !ok {
					return fmt.Errorf("app %q readiness.tcp.port %q is not declared in ports", name, pn)
				}
			}
		}
	}

	if _, err := TopologicalAppOrder(cfg.Apps); err != nil {
		return err
	}
	if err := validateBackendDependencies(cfg, appByName); err != nil {
		return err
	}

	for _, r := range cfg.Routes {
		if !strings.HasPrefix(r.Path, "/") {
			return fmt.Errorf("route path %q must start with '/'", r.Path)
		}
		targetApp, ok := appByName[r.Target.App]
		if !ok {
			return fmt.Errorf("route %q references undeclared app %q", r.Path, r.Target.App)
		}
		if len(targetApp.Ports) == 0 {
			return fmt.Errorf("route %q targets app %q which declares no ports", r.Path, targetApp.Name)
		}
		if r.Target.Port != "" {
			if _, ok := appPorts[targetApp.Name][r.Target.Port]; !ok {
				return fmt.Errorf("route %q references undeclared port %q on app %q", r.Path, r.Target.Port, targetApp.Name)
			}
		}
		switch strings.ToLower(strings.TrimSpace(r.Auth)) {
		case "", "inject", "verify", "none":
		default:
			return fmt.Errorf("route %q has invalid auth policy %q (expected inject|verify|none)", r.Path, r.Auth)
		}
	}

	seenHooks := map[string]bool{}
	for _, wh := range cfg.Webhooks {
		name := strings.TrimSpace(wh.Name)
		if name == "" {
			return fmt.Errorf("webhook declaration missing name")
		}
		if seenHooks[name] {
			return fmt.Errorf("duplicate webhook declaration %q", name)
		}
		seenHooks[name] = true
		p := wh.Path
		if p == "" {
			p = "/v1/webhooks/" + name
		}
		if !strings.HasPrefix(p, "/v1/webhooks/") {
			return fmt.Errorf("webhook %q path %q must sit under /v1/webhooks/", name, p)
		}
	}

	callerGraph := BuildCallerGraph(cfg)
	// Validate all ${...} tokens statically across every configurable field.
	checkString := func(ctxLabel, raw string) error {
		return validateVarTokens(ctxLabel, raw, cfg, appByName, appPorts, callerGraph)
	}
	if err := checkString("appOrigin", cfg.AppOrigin); err != nil {
		return err
	}
	if err := checkString("postgresUrl", cfg.PostgresURL); err != nil {
		return err
	}
	for i, h := range cfg.AllowedEgressHosts {
		if err := checkString(fmt.Sprintf("allowedEgressHosts[%d]", i), h); err != nil {
			return err
		}
	}
	for img, t := range cfg.ImageMap {
		if err := checkString(fmt.Sprintf("imageMap[%s].workdir", img), t.Workdir); err != nil {
			return err
		}
		for i, c := range t.Command {
			if err := checkString(fmt.Sprintf("imageMap[%s].command[%d]", img, i), c); err != nil {
				return err
			}
		}
		for k, v := range t.Env {
			if err := checkString(fmt.Sprintf("imageMap[%s].env.%s", img, k), v); err != nil {
				return err
			}
		}
		for i, mt := range t.Mounts {
			if strings.TrimSpace(mt.Path) == "" {
				return fmt.Errorf("imageMap[%s].mounts[%d].path: must not be empty", img, i)
			}
			if err := checkString(fmt.Sprintf("imageMap[%s].mounts[%d].path", img, i), mt.Path); err != nil {
				return err
			}
		}
	}
	for _, app := range cfg.Apps {
		if app.Artifact.Source != nil {
			if err := checkString(fmt.Sprintf("apps[%s].artifact.source.workdir", app.Name), app.Artifact.Source.Workdir); err != nil {
				return err
			}
			for i, c := range app.Artifact.Source.Command {
				if err := checkString(fmt.Sprintf("apps[%s].artifact.source.command[%d]", app.Name, i), c); err != nil {
					return err
				}
			}
			for k, v := range app.Artifact.Source.Env {
				if err := checkString(fmt.Sprintf("apps[%s].artifact.source.env.%s", app.Name, k), v); err != nil {
					return err
				}
			}
		}
		for k, v := range app.Env {
			if err := checkString(fmt.Sprintf("apps[%s].env.%s", app.Name, k), v); err != nil {
				return err
			}
		}
	}
	for _, wh := range cfg.Webhooks {
		if err := checkString(fmt.Sprintf("webhooks[%s].secret", wh.Name), wh.Secret); err != nil {
			return err
		}
	}
	if cfg.Capabilities.GitHub {
		if err := checkString("github.privateKey", cfg.GitHub.PrivateKey); err != nil {
			return err
		}
		if err := checkString("github.clientSecret", cfg.GitHub.ClientSecret); err != nil {
			return err
		}
		if err := checkString("github.webhookSecret", cfg.GitHub.WebhookSecret); err != nil {
			return err
		}
		if err := checkString("github.callbackUrl", cfg.GitHub.CallbackURL); err != nil {
			return err
		}
		for pkg, target := range cfg.GitHub.PackageOverrides {
			if err := checkString(fmt.Sprintf("github.packageOverrides[%s]", pkg), target); err != nil {
				return err
			}
		}
	}
	return nil
}

// TopologicalAppOrder validates dependsOn edges and returns apps sorted so every
// dependency appears before its dependents.
func TopologicalAppOrder(apps []AppSpec) ([]AppSpec, error) {
	byName := make(map[string]AppSpec, len(apps))
	for _, a := range apps {
		byName[a.Name] = a
	}
	state := make(map[string]int, len(apps)) // 0=unvisited, 1=visiting, 2=done
	order := make([]AppSpec, 0, len(apps))

	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case 1:
			return fmt.Errorf("cyclic dependsOn involving app %q", name)
		case 2:
			return nil
		}
		app, ok := byName[name]
		if !ok {
			return fmt.Errorf("unknown app %q in dependsOn", name)
		}
		state[name] = 1
		for _, dep := range app.DependsOn {
			if _, ok := byName[dep]; !ok {
				return fmt.Errorf("app %q dependsOn unknown app %q", name, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[name] = 2
		order = append(order, app)
		return nil
	}

	for _, a := range apps {
		if err := visit(a.Name); err != nil {
			return nil, err
		}
	}
	return order, nil
}

func validateVarTokens(ctxLabel, raw string, cfg Config, apps map[string]AppSpec, appPorts map[string]map[string]AppPortSpec, graph *CallerGraph) error {
	// Detect unclosed "${" before regex extraction.
	for i := 0; i < len(raw); i++ {
		if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
			closeIdx := strings.IndexByte(raw[i+2:], '}')
			if closeIdx < 0 {
				return fmt.Errorf("%s: unclosed variable reference in %q", ctxLabel, raw[i:])
			}
			i += 2 + closeIdx
		}
	}

	matches := manifestVarRe.FindAllStringSubmatch(raw, -1)
	for _, m := range matches {
		token := m[0]
		expr := strings.TrimSpace(m[1])
		if expr == "" {
			return fmt.Errorf("%s: empty variable reference %s", ctxLabel, token)
		}
		switch {
		case expr == "repo":
			if strings.TrimSpace(cfg.RepoDir) == "" {
				return fmt.Errorf("%s: unresolved reference %s (config has no repository directory)", ctxLabel, token)
			}
		case strings.HasPrefix(expr, "binding."):
			name := strings.TrimPrefix(expr, "binding.")
			if name == "KAKT_POSTGRES_URL" {
				return fmt.Errorf("%s: binding KAKT_POSTGRES_URL is removed (ADR-120): declare databases[] with key and reference ${binding.KAKT_POSTGRES_<KEY>_URL}", ctxLabel)
			}
			if requiredKnownBindings[name] {
				continue
			}
			for _, db := range cfg.Databases {
				if name == PostgresBindingName(db.Key) {
					name = ""
					break
				}
			}
			if name == "" {
				continue
			}
			if strings.HasPrefix(name, "KAKT_POSTGRES_") && strings.HasSuffix(name, "_URL") {
				return fmt.Errorf("%s: unresolved reference %s (requires matching database key in databases[])", ctxLabel, token)
			}
			for _, gt := range cfg.GitHub.Tokens {
				if name == GitHubTokenBindingName(gt.Name) {
					if !cfg.Capabilities.GitHub {
						return fmt.Errorf("%s: unresolved reference %s (requires capabilities.github enabled)", ctxLabel, token)
					}
					name = ""
					break
				}
			}
			if name == "" {
				continue
			}
			if strings.HasPrefix(name, "KAKT_GITHUB_TOKEN_") && strings.HasSuffix(name, "_FILE") {
				return fmt.Errorf("%s: unresolved reference %s (requires matching token name in github.tokens[])", ctxLabel, token)
			}
			if strings.HasPrefix(name, "KAKT_GITEA_TOKEN_") {
				if cfg.Capabilities.Gitea && slices.ContainsFunc(cfg.Gitea.Tokens, func(t GiteaTokenConfig) bool { return GiteaTokenBindingName(t.Name) == name }) {
					continue
				}
				return fmt.Errorf("%s: unresolved reference %s (requires capabilities.gitea and a matching name in gitea.tokens[])", ctxLabel, token)
			}
			for _, st := range cfg.StandIns {
				if name == StandInBindingName(st.Name) {
					name = ""
					break
				}
			}
			if name == "" {
				continue
			}
			if strings.HasPrefix(name, "KAKT_STANDIN_") && strings.HasSuffix(name, "_URL") {
				return fmt.Errorf("%s: unresolved reference %s (requires matching entry in standIns[])", ctxLabel, token)
			}
			if strings.HasPrefix(name, "KAKT_YOUTUBE_CLIENT_") && strings.HasSuffix(name, "_FILE") {
				if cfg.Capabilities.YouTube && slices.ContainsFunc(cfg.YouTube.Projects, func(p YouTubeProjectConfig) bool { return YouTubeClientBindingName(p.Name) == name }) {
					continue
				}
				return fmt.Errorf("%s: unresolved reference %s (requires capabilities.youtube and a matching name in youtube.projects[])", ctxLabel, token)
			}
			if capName, ok := capabilityBindingNames[name]; ok {
				if !bindingCapabilityEnabled(cfg, capName) {
					return fmt.Errorf("%s: unresolved reference %s (requires capability %q enabled)", ctxLabel, token, capName)
				}
				continue
			}
			if _, ok := cfg.Ports[name]; ok {
				continue
			}
			return fmt.Errorf("%s: unknown binding reference %s", ctxLabel, token)
		case strings.HasPrefix(expr, "secret."):
			parts := strings.SplitN(strings.TrimPrefix(expr, "secret."), ".", 2)
			if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
				return fmt.Errorf("%s: invalid secret reference %s (expected ${secret.<group>.<key>})", ctxLabel, token)
			}
			grp, ok := cfg.Secrets[parts[0]]
			if !ok {
				return fmt.Errorf("%s: unresolved secret group in %s", ctxLabel, token)
			}
			if _, ok := grp[parts[1]]; !ok {
				return fmt.Errorf("%s: unresolved secret key in %s", ctxLabel, token)
			}
		case strings.HasPrefix(expr, "app."):
			rest := strings.Split(strings.TrimPrefix(expr, "app."), ".")
			if len(rest) == 2 {
				a, ok := apps[rest[0]]
				if !ok {
					return fmt.Errorf("%s: unresolved app in %s", ctxLabel, token)
				}
				switch rest[1] {
				case "url":
					if len(a.Ports) == 0 {
						return fmt.Errorf("%s: unresolved %s (app %q declares no ports)", ctxLabel, token, a.Name)
					}
				case "oidcProjectId", "oidcOrgId", "oidcClientId":
				case "allowedAzp", "allowedCallers":
					idSpec := graph.Apps[a.Name]
					if !idSpec.HasCallers {
						return fmt.Errorf("%s: unresolved %s (app %q has no callers declaring backendDependencies on it)", ctxLabel, token, a.Name)
					}
				case "serviceClientId", "serviceClientSecret", "userClientId", "userClientSecret", "audienceScopes":
					idSpec := graph.Apps[a.Name]
					if !idSpec.HasDependencies {
						return fmt.Errorf("%s: unresolved %s (app %q declares no backendDependencies)", ctxLabel, token, a.Name)
					}
				default:
					return fmt.Errorf("%s: invalid app reference %s", ctxLabel, token)
				}
			} else if len(rest) == 3 && (rest[1] == "port" || rest[1] == "url") {
				pm, ok := appPorts[rest[0]]
				if !ok {
					return fmt.Errorf("%s: unresolved app in %s", ctxLabel, token)
				}
				if _, ok := pm[rest[2]]; !ok {
					return fmt.Errorf("%s: unresolved port in %s", ctxLabel, token)
				}
			} else {
				return fmt.Errorf("%s: invalid app reference %s (expected ${app.<name>.url} or ${app.<name>.port.<port>})", ctxLabel, token)
			}
		case strings.HasPrefix(expr, "caller."):
			rest := strings.Split(strings.TrimPrefix(expr, "caller."), ".")
			if len(rest) != 2 || rest[0] == "" {
				return fmt.Errorf("%s: invalid caller reference %s (expected ${caller.<name>.<field>})", ctxLabel, token)
			}
			ci, ok := graph.Callers[rest[0]]
			if !ok {
				return fmt.Errorf("%s: unresolved caller in %s", ctxLabel, token)
			}
			switch rest[1] {
			case "appId", "serviceClientId", "serviceClientSecret", "userClientId", "userClientSecret", "audienceScopes":
				_ = ci
			default:
				return fmt.Errorf("%s: unknown caller field %q in %s", ctxLabel, rest[1], token)
			}
		default:
			return fmt.Errorf("%s: unknown manifest variable %s", ctxLabel, token)
		}
	}
	return nil
}

func bindingCapabilityEnabled(cfg Config, capName string) bool {
	switch capName {
	case "credits":
		return cfg.Capabilities.Credits
	case "billing":
		return cfg.Capabilities.Billing
	case "openfga":
		return cfg.Capabilities.OpenFGA
	case "lakehouse":
		return cfg.Capabilities.Lakehouse
	case "github":
		return cfg.Capabilities.GitHub
	case "gitea":
		return cfg.Capabilities.Gitea
	case "youtube":
		return cfg.Capabilities.YouTube
	case "s3":
		return cfg.Capabilities.S3 || cfg.Capabilities.Kagent
	case "ociRegistry":
		return cfg.Capabilities.OCIRegistry || cfg.Capabilities.Kagent
	case "kagent":
		return cfg.Capabilities.Kagent
	default:
		return false
	}
}

// VarContext supplies live runtime values for typed manifest interpolation.
type VarContext struct {
	RepoDir     string
	Bindings    map[string]string
	AppPorts    AppPortTable
	Apps        map[string]AppSpec
	Secrets     map[string]map[string]string
	CallerGraph *CallerGraph
}

// ResolveString substitutes typed ${...} references in raw, failing on any
// unknown or missing value.
func (vc VarContext) ResolveString(raw string) (string, error) {
	if !strings.Contains(raw, "${") {
		return raw, nil
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] == '$' && i+1 < len(raw) && raw[i+1] == '{' {
			if strings.IndexByte(raw[i+2:], '}') < 0 {
				return "", fmt.Errorf("unclosed variable reference in %q", raw[i:])
			}
		}
	}
	var resolveErr error
	out := manifestVarRe.ReplaceAllStringFunc(raw, func(token string) string {
		if resolveErr != nil {
			return token
		}
		expr := strings.TrimSpace(token[2 : len(token)-1])
		switch {
		case expr == "repo":
			if vc.RepoDir == "" {
				resolveErr = fmt.Errorf("unresolved variable %s (empty repoDir)", token)
				return token
			}
			return filepath.Clean(vc.RepoDir)
		case strings.HasPrefix(expr, "binding."):
			key := strings.TrimPrefix(expr, "binding.")
			val, ok := vc.Bindings[key]
			if !ok || val == "" {
				resolveErr = fmt.Errorf("unresolved binding variable %s", token)
				return token
			}
			return val
		case strings.HasPrefix(expr, "secret."):
			parts := strings.SplitN(strings.TrimPrefix(expr, "secret."), ".", 2)
			if len(parts) != 2 {
				resolveErr = fmt.Errorf("invalid secret reference %s", token)
				return token
			}
			grp, ok := vc.Secrets[parts[0]]
			if !ok {
				resolveErr = fmt.Errorf("unresolved secret group in %s", token)
				return token
			}
			val, ok := grp[parts[1]]
			if !ok {
				resolveErr = fmt.Errorf("unresolved secret key in %s", token)
				return token
			}
			return val
		case strings.HasPrefix(expr, "app."):
			rest := strings.Split(strings.TrimPrefix(expr, "app."), ".")
			appName := rest[0]
			if len(rest) == 2 {
				if rest[1] == "url" {
					ports, ok := vc.AppPorts[appName]
					if !ok {
						resolveErr = fmt.Errorf("unresolved app in %s", token)
						return token
					}
					spec, hasSpec := vc.Apps[appName]
					if !hasSpec || len(spec.Ports) == 0 {
						resolveErr = fmt.Errorf("unresolved app URL %s (no ports)", token)
						return token
					}
					p := ports[spec.Ports[0].Name]
					if p <= 0 {
						resolveErr = fmt.Errorf("unresolved app URL %s (port not allocated)", token)
						return token
					}
					return "http://127.0.0.1:" + strconv.Itoa(p)
				}
				if vc.CallerGraph == nil {
					resolveErr = fmt.Errorf("unresolved app identity in %s", token)
					return token
				}
				idSpec, ok := vc.CallerGraph.Apps[appName]
				if !ok {
					resolveErr = fmt.Errorf("unresolved app in %s", token)
					return token
				}
				switch rest[1] {
				case "oidcProjectId":
					return idSpec.ProjectID
				case "oidcOrgId":
					return idSpec.OrgID
				case "oidcClientId":
					return idSpec.ClientID
				case "allowedAzp", "allowedCallers":
					if !idSpec.HasCallers {
						resolveErr = fmt.Errorf("unresolved %s (app %q has no callers)", token, appName)
						return token
					}
					return idSpec.AllowedAzp
				case "serviceClientId":
					if !idSpec.HasDependencies {
						resolveErr = fmt.Errorf("unresolved %s (app %q declares no backendDependencies)", token, appName)
						return token
					}
					return idSpec.ServiceClientID
				case "serviceClientSecret":
					if !idSpec.HasDependencies {
						resolveErr = fmt.Errorf("unresolved %s (app %q declares no backendDependencies)", token, appName)
						return token
					}
					return idSpec.ServiceClientSecret
				case "userClientId":
					if !idSpec.HasDependencies {
						resolveErr = fmt.Errorf("unresolved %s (app %q declares no backendDependencies)", token, appName)
						return token
					}
					return idSpec.UserClientID
				case "userClientSecret":
					if !idSpec.HasDependencies {
						resolveErr = fmt.Errorf("unresolved %s (app %q declares no backendDependencies)", token, appName)
						return token
					}
					return idSpec.UserClientSecret
				case "audienceScopes":
					if !idSpec.HasDependencies {
						resolveErr = fmt.Errorf("unresolved %s (app %q declares no backendDependencies)", token, appName)
						return token
					}
					return idSpec.AudienceScopes
				}
				resolveErr = fmt.Errorf("invalid app variable %s", token)
				return token
			}
			ports, ok := vc.AppPorts[appName]
			if !ok {
				resolveErr = fmt.Errorf("unresolved app in %s", token)
				return token
			}
			if len(rest) == 3 && (rest[1] == "port" || rest[1] == "url") {
				p := ports[rest[2]]
				if p <= 0 {
					resolveErr = fmt.Errorf("unresolved port in %s", token)
					return token
				}
				if rest[1] == "url" {
					return "http://127.0.0.1:" + strconv.Itoa(p)
				}
				return strconv.Itoa(p)
			}
			resolveErr = fmt.Errorf("invalid app variable %s", token)
			return token
		case strings.HasPrefix(expr, "caller."):
			rest := strings.Split(strings.TrimPrefix(expr, "caller."), ".")
			if len(rest) != 2 || vc.CallerGraph == nil {
				resolveErr = fmt.Errorf("invalid caller variable %s", token)
				return token
			}
			ci, ok := vc.CallerGraph.Callers[rest[0]]
			if !ok {
				resolveErr = fmt.Errorf("unresolved caller in %s", token)
				return token
			}
			switch rest[1] {
			case "appId":
				return ci.AppID
			case "serviceClientId":
				return ci.ServiceClientID
			case "serviceClientSecret":
				return ci.ServiceClientSecret
			case "userClientId":
				return ci.UserClientID
			case "userClientSecret":
				return ci.UserClientSecret
			case "audienceScopes":
				return ci.AudienceScopes
			default:
				resolveErr = fmt.Errorf("unknown caller field in %s", token)
				return token
			}
		default:
			resolveErr = fmt.Errorf("unknown variable %s", token)
			return token
		}
	})
	if resolveErr != nil {
		return "", resolveErr
	}
	return out, nil
}

// ResolveEnvMap resolves all values in m using vc in deterministic key order.
func (vc VarContext) ResolveEnvMap(m map[string]string) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make(map[string]string, len(m))
	for _, k := range keys {
		val, err := vc.ResolveString(m[k])
		if err != nil {
			return nil, fmt.Errorf("env %q: %w", k, err)
		}
		out[k] = val
	}
	return out, nil
}

func resolveImageTargetMap(imageMap map[string]ImageTarget, ref string) (ImageTarget, bool) {
	if t, ok := imageMap[ref]; ok && len(t.Command) > 0 {
		return t, true
	}
	if repo, _, hasDigest := strings.Cut(ref, "@"); hasDigest {
		if t, ok := imageMap[repo]; ok && len(t.Command) > 0 {
			return t, true
		}
	}
	return ImageTarget{}, false
}

// YouTubeClientBindingName returns the exported binding environment variable for
// a declared youtube.projects[] entry's OAuth client file, e.g. "studio" ->
// "KAKT_YOUTUBE_CLIENT_STUDIO_FILE".
func YouTubeClientBindingName(name string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
	return "KAKT_YOUTUBE_CLIENT_" + norm + "_FILE"
}
