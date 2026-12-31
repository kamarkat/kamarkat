package emulator

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Endpoints exposes every dynamically bound :0 endpoint of a running instance.
type Endpoints struct {
	K8sAPI               string `json:"k8sApi"`
	Control              string `json:"control"`
	OIDCIssuer           string `json:"oidcIssuer"`
	JWKS                 string `json:"jwksUrl"`
	Gateway              string `json:"gatewayUrl"`
	PreviewAppAPI        string `json:"previewAppApiUrl"`
	PreviewHost          string `json:"previewHostUrl"`
	S3                   string `json:"s3Url"`
	WorkspaceSync        string `json:"workspaceSyncUrl"`
	AgentVault           string            `json:"agentVaultUrl"`
	Databases            map[string]string `json:"databases,omitempty"`
	Credits              string            `json:"creditsUrl,omitempty"`
	Billing              string `json:"billingUrl,omitempty"`
	OpenFGA              string `json:"openfgaUrl,omitempty"`
	OTLP                 string `json:"otlpUrl,omitempty"`
	// ObservabilityQuery is the application query route (ADR-078 addendum 12 §4),
	// present when an app declares telemetry.query.
	ObservabilityQuery string `json:"observabilityQueryUrl,omitempty"`
	// Analytics (ADR-123, capabilities.analytics): Cube's REST API, the local
	// OCI registry for artefacts, and the builder-workload signing endpoint.
	AnalyticsCube     string `json:"analyticsCubeUrl,omitempty"`
	AnalyticsRegistry string `json:"analyticsRegistry,omitempty"`
	AnalyticsSigning  string `json:"analyticsSigningUrl,omitempty"`
	GitHubAPI         string            `json:"githubApiUrl,omitempty"`
	GitHubWeb         string            `json:"githubWebUrl,omitempty"`
	GitHubProxy       string            `json:"githubProxyUrl,omitempty"`
	GitHubSourceHost  string            `json:"githubSourceHost,omitempty"`
	GitHubTokenFiles  map[string]string `json:"githubTokenFiles,omitempty"`
	YouTubeAPI         string            `json:"youtubeApiUrl,omitempty"`
	YouTubeEmbed       string            `json:"youtubeEmbedUrl,omitempty"`
	YouTubeClientFiles map[string]string `json:"youtubeClientFiles,omitempty"`
	StandIns          map[string]string `json:"standIns,omitempty"`
	Gitea             string            `json:"giteaUrl,omitempty"`
	GiteaAdminFile    string            `json:"giteaAdminFile,omitempty"`
	GiteaTokenFiles   map[string]string `json:"giteaTokenFiles,omitempty"`
	OCIRegistry       string            `json:"ociRegistry,omitempty"`
	NPMRegistry       string            `json:"npmRegistryUrl,omitempty"`
	S3Region          string `json:"s3Region,omitempty"`
	S3CredentialsFile string `json:"s3CredentialsFile,omitempty"`
	KagentAPI         string `json:"kagentApiUrl,omitempty"`
	KagentGateway     string `json:"kagentGatewayUrl,omitempty"`
	KagentAteapi      string `json:"kagentAteapiUrl,omitempty"`
	KagentRouter      string `json:"kagentRouterUrl,omitempty"`
	KagentNamespace   string `json:"kagentNamespace,omitempty"`
	KagentCallerToken string `json:"kagentCallerTokenFile,omitempty"`
	KagentActorIssuer string `json:"kagentActorIssuer,omitempty"`
	KagentActorJWKS   string `json:"kagentActorJwksUrl,omitempty"`
	MCP               string `json:"mcpUrl,omitempty"`
	Lakekeeper           string `json:"lakekeeperUrl,omitempty"`
	LakekeeperCatalog    string `json:"lakekeeperCatalogUrl,omitempty"`
	Trino                string `json:"trinoUrl,omitempty"`
	OPA                  string `json:"opaUrl,omitempty"`
	LakehouseOpenFGA     string `json:"lakehouseOpenfgaUrl,omitempty"`
	LakehouseS3          string `json:"lakehouseS3Url,omitempty"`
	QueryEventsCollector string `json:"queryEventsCollectorUrl,omitempty"`
}

// AppStatusSummary captures live per-app runtime mode, process ID, log path,
// and release artifact staleness diagnostics surfaced by kakt emu status.
type AppStatusSummary struct {
	Mode              string         `json:"mode"`
	PID               int            `json:"pid,omitempty"`
	Ports             map[string]int `json:"ports,omitempty"`
	LogFile           string         `json:"logFile,omitempty"`
	Stale             bool           `json:"stale,omitempty"`
	ArtifactPath      string         `json:"artifactPath,omitempty"`
	ArtifactMtime     string         `json:"artifactMtime,omitempty"`
	LatestSourceMtime string         `json:"latestSourceMtime,omitempty"`
	NewerSourceFile   string         `json:"newerSourceFile,omitempty"`
	StaleReason       string         `json:"staleReason,omitempty"`
}

// InstanceDescriptor is persisted to instance.json so any AI agent or test
// suite can attach to an existing warm kakt emu process.
type InstanceDescriptor struct {
	ID                      string                    `json:"id"`
	Name                    string                    `json:"name"`
	Mode                    string                    `json:"mode,omitempty"`
	PID                     int                       `json:"pid"`
	PGID                    int                       `json:"pgid"`
	ConfigHash              string                    `json:"configHash"`
	ConfigFile              string                    `json:"configFile,omitempty"`
	Namespace               string                    `json:"namespace"`
	TenantID                string                    `json:"tenantId"`
	AppID                   string                    `json:"appId"`
	IDTokenAudience         string                    `json:"idTokenAudience,omitempty"`
	StateDir                string                    `json:"stateDir"`
	KubeconfigPath          string                    `json:"kubeconfigPath"`
	CACertPath              string                    `json:"caCertPath"`
	StartedAt               time.Time                 `json:"startedAt"`
	Endpoints               Endpoints                 `json:"endpoints"`
	OpenFGAToken            string                    `json:"openfgaToken,omitempty"`
	LakehouseOpenFGAToken   string                    `json:"lakehouseOpenfgaToken,omitempty"`
	LakehouseCatalogs       []string                  `json:"lakehouseCatalogs,omitempty"`
	ReconcilerCredFile      string                    `json:"reconcilerCredFile,omitempty"`
	ExecutorCredFile        string                    `json:"executorCredFile,omitempty"`
	TrinoTruststorePath     string                    `json:"trinoTruststorePath,omitempty"`
	TrinoTruststorePassword string                    `json:"trinoTruststorePassword,omitempty"`
	Ports                   map[string]int                    `json:"ports,omitempty"`
	Apps                    map[string]map[string]int         `json:"apps,omitempty"`
	AppModes                map[string]string                 `json:"appModes,omitempty"`
	AppStatuses             map[string]AppStatusSummary       `json:"appStatuses,omitempty"`
	AppIdentities           map[string]AppIdentityDescriptor  `json:"appIdentities,omitempty"`
	Callers                 map[string]CallerDescriptor       `json:"callers,omitempty"`
}

// BaseStateDir returns the root directory holding instance descriptors and state.
func BaseStateDir() (string, error) {
	if env := os.Getenv("KAKT_EMU_STATE_DIR"); env != "" {
		return env, os.MkdirAll(env, 0o755)
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		cache = os.TempDir()
	}
	dir := filepath.Join(cache, "kakt-emu")
	return dir, os.MkdirAll(filepath.Join(dir, "instances"), 0o755)
}

// DescriptorPath returns the path to a named instance's JSON descriptor.
func DescriptorPath(name string) (string, error) {
	base, err := BaseStateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "instances", name+".json"), nil
}

// SaveDescriptor writes desc atomically to instances/<name>.json.
func SaveDescriptor(desc InstanceDescriptor) error {
	p, err := DescriptorPath(desc.Name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(desc, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// LoadDescriptor reads a named instance descriptor.
func LoadDescriptor(name string) (InstanceDescriptor, error) {
	p, err := DescriptorPath(name)
	if err != nil {
		return InstanceDescriptor{}, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return InstanceDescriptor{}, err
	}
	var desc InstanceDescriptor
	if err := json.Unmarshal(data, &desc); err != nil {
		return InstanceDescriptor{}, err
	}
	return desc, nil
}

// ListDescriptors returns all stored instance descriptors sorted by name.
func ListDescriptors() ([]InstanceDescriptor, error) {
	base, err := BaseStateDir()
	if err != nil {
		return nil, err
	}
	matches, err := filepath.Glob(filepath.Join(base, "instances", "*.json"))
	if err != nil {
		return nil, err
	}
	sort.Strings(matches)
	var out []InstanceDescriptor
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		var desc InstanceDescriptor
		if json.Unmarshal(data, &desc) == nil {
			out = append(out, desc)
		}
	}
	return out, nil
}

// RemoveDescriptor deletes a named instance descriptor.
func RemoveDescriptor(name string) error {
	p, err := DescriptorPath(name)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// IsAlive verifies both OS process liveness and /__emu/health HTTP readiness.
func IsAlive(ctx context.Context, desc InstanceDescriptor) bool {
	if desc.PID <= 0 || desc.Endpoints.Control == "" {
		return false
	}
	proc, err := os.FindProcess(desc.PID)
	if err != nil {
		return false
	}
	if err := proc.Signal(syscall.Signal(0)); err != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, desc.Endpoints.Control+"/__emu/health", nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// StopProcess terminates an existing instance cleanly, waiting for graceful
// emulator teardown (including lakehouse Postgres database cleanup) before
// falling back to SIGKILL on the process group.
func StopProcess(desc InstanceDescriptor) error {
	if desc.PID <= 0 {
		return RemoveDescriptor(desc.Name)
	}
	// Signal the emulator daemon process directly so its Stop() handler can tear
	// down child services and drop per-instance databases in clean order.
	_ = syscall.Kill(desc.PID, syscall.SIGTERM)
	waitTimeout := 10 * time.Second
	if desc.Endpoints.Trino != "" || desc.Endpoints.Lakekeeper != "" || desc.Endpoints.KagentAPI != "" {
		waitTimeout = 30 * time.Second
	}
	deadline := time.Now().Add(waitTimeout)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(desc.PID, 0); err != nil {
			if desc.PGID > 0 && desc.PGID != syscall.Getpgrp() {
				_ = syscall.Kill(-desc.PGID, syscall.SIGKILL)
			}
			_ = RemoveDescriptor(desc.Name)
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	target := desc.PID
	if desc.PGID > 0 && desc.PGID != syscall.Getpgrp() {
		target = -desc.PGID
	}
	_ = syscall.Kill(target, syscall.SIGKILL)
	_ = RemoveDescriptor(desc.Name)
	return nil
}

// DiscoverServeProcesses inspects running OS processes for `kakt emu serve` daemons
// that may not have a saved descriptor (e.g. mid-startup or left behind by a failed up).
func DiscoverServeProcesses() []InstanceDescriptor {
	out, err := exec.Command("ps", "-eo", "pid=,pgid=,args=").Output()
	if err != nil {
		return nil
	}
	var res []InstanceDescriptor
	selfPID := os.Getpid()
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		pid, pErr := strconv.Atoi(fields[0])
		pgid, gErr := strconv.Atoi(fields[1])
		if pErr != nil || gErr != nil || pid <= 0 || pid == selfPID {
			continue
		}
		args := fields[2:]
		hasEmu, hasServe := false, false
		var name, stateDir, mode, cfgFile string
		for i := 0; i < len(args); i++ {
			if i+1 < len(args) && args[i] == "emu" && args[i+1] == "serve" {
				hasEmu, hasServe = true, true
			}
			switch args[i] {
			case "--name":
				if i+1 < len(args) {
					name = args[i+1]
					i++
				}
			case "--state-dir":
				if i+1 < len(args) {
					stateDir = args[i+1]
					i++
				}
			case "--mode":
				if i+1 < len(args) {
					mode = args[i+1]
					i++
				}
			case "--config":
				if i+1 < len(args) {
					cfgFile = args[i+1]
					i++
				}
			}
		}
		if !hasEmu || !hasServe || name == "" {
			continue
		}
		res = append(res, InstanceDescriptor{
			Name:       name,
			PID:        pid,
			PGID:       pgid,
			StateDir:   stateDir,
			Mode:       mode,
			ConfigFile: cfgFile,
		})
	}
	return res
}

// ListDescriptorsIncludingOrphans returns all saved descriptors plus any running
// `kakt emu serve` processes that do not currently have a descriptor file.
func ListDescriptorsIncludingOrphans() ([]InstanceDescriptor, error) {
	list, err := ListDescriptors()
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(list))
	for _, d := range list {
		seen[d.Name] = true
	}
	for _, orphan := range DiscoverServeProcesses() {
		if !seen[orphan.Name] {
			list = append(list, orphan)
			seen[orphan.Name] = true
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Name < list[j].Name })
	return list, nil
}

// LoadDescriptorOrOrphan loads the saved descriptor for name, or falls back to
// a running `kakt emu serve --name <name>` process if no descriptor exists.
func LoadDescriptorOrOrphan(name string) (InstanceDescriptor, error) {
	desc, err := LoadDescriptor(name)
	if err == nil {
		return desc, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return InstanceDescriptor{}, err
	}
	for _, orphan := range DiscoverServeProcesses() {
		if orphan.Name == name {
			return orphan, nil
		}
	}
	return InstanceDescriptor{}, err
}

// EnvMap produces platform-named bindings (KAKT_*) plus universal runtime bindings
// (KUBECONFIG, NODE_EXTRA_CA_CERTS, SSL_CERT_FILE) for desc. Zero consumer-specific
// names are emitted; consumers map these into app variables via kamarkat-emu.yaml.
func EnvMap(desc InstanceDescriptor) map[string]string {
	sslCertFile := desc.CACertPath
	if candidate := filepath.Join(filepath.Dir(desc.CACertPath), "ca-bundle.crt"); candidate != "" {
		if _, err := os.Stat(candidate); err == nil {
			sslCertFile = candidate
		}
	}
	appPrefix := strings.ToLower(strings.TrimSpace(desc.AppID))
	if appPrefix == "" {
		appPrefix = "app"
	}
	mode := desc.Mode
	if mode == "" {
		mode = ModeRelease
	}
	aud := desc.IDTokenAudience
	if aud == "" {
		aud = "kakt-gateway"
	}
	env := map[string]string{
		"KAKT_ENV":                               "emulated",
		"KAKT_IN_CLUSTER":                        "false",
		"KAKT_K8S_NODE_HOST":                     "127.0.0.1",
		"KAKT_K8S_API_URL":                       desc.Endpoints.K8sAPI,
		"KAKT_KUBECONFIG":                        desc.KubeconfigPath,
		"KUBECONFIG":                             desc.KubeconfigPath,
		"KAKT_K8S_NAMESPACE":                     desc.Namespace,
		"KAKT_EMU_URL":                           desc.Endpoints.Control,
		"KAKT_EMU_INSTANCE":                      desc.Name,
		"KAKT_EMU_MODE":                          mode,
		"KAKT_OIDC_ISSUER_URL":                   desc.Endpoints.OIDCIssuer,
		"KAKT_OIDC_JWKS_URL":                     desc.Endpoints.JWKS,
		"KAKT_OIDC_ORG_ID":                       desc.TenantID,
		"KAKT_OIDC_CLIENT_ID":                    appPrefix + "-sdk",
		"KAKT_OIDC_CLIENT_SECRET":                "kakt-emu-service-secret",
		"KAKT_ID_TOKEN_AUDIENCE":                 aud,
		"KAKT_OIDC_BACKEND_PROJECT_ID_CREDITS":   "credits",
		"KAKT_OIDC_BACKEND_PROJECT_ID_BILLING":   "billing",
		"KAKT_GATEWAY_URL":                       desc.Endpoints.Gateway,
		"KAKT_CALLBACK_PUBLIC_BASE_URL":          desc.Endpoints.Gateway,
		"KAKT_PREVIEW_ACCESS_URL":                desc.Endpoints.PreviewAppAPI,
		"KAKT_PREVIEW_HOST_URL":                  desc.Endpoints.PreviewHost,
		"KAKT_S3_ENDPOINT":                       desc.Endpoints.S3,
		"KAKT_WORKSPACE_SYNC_URL":                desc.Endpoints.WorkspaceSync,
		"KAKT_AGENT_VAULT_URL":                   desc.Endpoints.AgentVault,
		"KAKT_CA_CERT":                           desc.CACertPath,
		"KAKT_CA_BUNDLE":                         sslCertFile,
		"KAKT_SSL_CERT_FILE":                     sslCertFile,
		"NODE_EXTRA_CA_CERTS":                    desc.CACertPath,
		"SSL_CERT_FILE":                          sslCertFile,
		"KAKT_OTEL_EXPORTER_OTLP_ENDPOINT":       desc.Endpoints.OTLP,
		"KAKT_MCP_URL":                           desc.Endpoints.MCP,
		"KAKT_SANDBOX_CPU_REQUEST":               "150m",
		"KAKT_SANDBOX_MEMORY_REQUEST":            "384Mi",
		"KAKT_SANDBOX_EPHEMERAL_STORAGE_REQUEST": "512Mi",
		"KAKT_AGENT_VAULT_SECRET_NAME":           appPrefix + "-agent-vault-secrets",
		"KAKT_K8S_AGENT_VAULT_IMAGE":             "infisical/agent-vault:0.38.0@sha256:fc6543c6eba800ba29365ed7813fc14ed9cf5bef5c4dba67aa63b761d4893c54",
	}
	for k, u := range desc.Endpoints.Databases {
		env[PostgresBindingName(k)] = u
	}
	if desc.Endpoints.GitHubAPI != "" {
		env["KAKT_GITHUB_API_URL"] = desc.Endpoints.GitHubAPI
		env["KAKT_GITHUB_WEB_URL"] = desc.Endpoints.GitHubWeb
		env["KAKT_GITHUB_SOURCE_HOST"] = desc.Endpoints.GitHubSourceHost
	}
	if desc.Endpoints.GitHubProxy != "" {
		env["KAKT_GITHUB_PROXY_URL"] = desc.Endpoints.GitHubProxy
		env["GITHUB_PROXY_URL"] = desc.Endpoints.GitHubProxy
	}
	for k, p := range desc.Endpoints.GitHubTokenFiles {
		env[GitHubTokenBindingName(k)] = p
	}
	if desc.Endpoints.Gitea != "" {
		env["KAKT_GITEA_URL"] = desc.Endpoints.Gitea
		env["KAKT_GITEA_ADMIN_FILE"] = desc.Endpoints.GiteaAdminFile
	}
	for k, p := range desc.Endpoints.GiteaTokenFiles {
		env[GiteaTokenBindingName(k)] = p
	}
	if desc.Endpoints.YouTubeAPI != "" {
		env["KAKT_YOUTUBE_API_URL"] = desc.Endpoints.YouTubeAPI
		env["KAKT_YOUTUBE_EMBED_URL"] = desc.Endpoints.YouTubeEmbed
	}
	for k, p := range desc.Endpoints.YouTubeClientFiles {
		env[YouTubeClientBindingName(k)] = p
	}
	for k, u := range desc.Endpoints.StandIns {
		env[StandInBindingName(k)] = u
	}
	if desc.Endpoints.OCIRegistry != "" {
		env["KAKT_OCI_REGISTRY"] = desc.Endpoints.OCIRegistry
	}
	if desc.Endpoints.NPMRegistry != "" {
		env["KAKT_NPM_REGISTRY"] = desc.Endpoints.NPMRegistry
		env["npm_config_registry"] = desc.Endpoints.NPMRegistry
		env["NPM_CONFIG_REGISTRY"] = desc.Endpoints.NPMRegistry
		// pnpm 11 reads its settings from pnpm_config_* only, never npm_config_*: each package manager is told of the registry.
		env["pnpm_config_registry"] = desc.Endpoints.NPMRegistry
	}
	if desc.Endpoints.S3CredentialsFile != "" {
		env["KAKT_S3_CREDENTIALS_FILE"] = desc.Endpoints.S3CredentialsFile
		env["AWS_SHARED_CREDENTIALS_FILE"] = desc.Endpoints.S3CredentialsFile
		env["KAKT_S3_FORCE_PATH_STYLE"] = "true"
		if desc.Endpoints.S3Region != "" {
			env["KAKT_S3_REGION"] = desc.Endpoints.S3Region
			env["AWS_DEFAULT_REGION"] = desc.Endpoints.S3Region
		}
	}
	if desc.Endpoints.KagentAPI != "" {
		env["KAKT_KAGENT_API_URL"] = desc.Endpoints.KagentAPI
		env["KAKT_KAGENT_GATEWAY_URL"] = desc.Endpoints.KagentGateway
		env["KAKT_KAGENT_AGENT_NAMESPACE"] = desc.Endpoints.KagentNamespace
		env["KAKT_KAGENT_CALLER_TOKEN_FILE"] = desc.Endpoints.KagentCallerToken
		env["KAKT_KAGENT_ACTOR_ISSUER"] = desc.Endpoints.KagentActorIssuer
		env["KAKT_KAGENT_ACTOR_JWKS_URL"] = desc.Endpoints.KagentActorJWKS
		env["KAGENT_API_URL"] = desc.Endpoints.KagentAPI
		env["KAGENT_GATEWAY_URL"] = desc.Endpoints.KagentGateway
		env["KAGENT_AGENT_NAMESPACE"] = desc.Endpoints.KagentNamespace
		env["KAGENT_CALLER_TOKEN_FILE"] = desc.Endpoints.KagentCallerToken
		env["KAGENT_ACTOR_ISSUER"] = desc.Endpoints.KagentActorIssuer
		env["KAGENT_ACTOR_JWKS_URL"] = desc.Endpoints.KagentActorJWKS
	}
	if desc.Endpoints.KagentAteapi != "" {
		env["KAKT_KAGENT_ATEAPI_URL"] = desc.Endpoints.KagentAteapi
		env["KAGENT_ATEAPI_URL"] = desc.Endpoints.KagentAteapi
	}
	if desc.Endpoints.KagentRouter != "" {
		env["KAKT_KAGENT_ROUTER_URL"] = desc.Endpoints.KagentRouter
		env["KAGENT_ROUTER_URL"] = desc.Endpoints.KagentRouter
	}
	if desc.Endpoints.Credits != "" {
		env["KAKT_CREDITS_URL"] = desc.Endpoints.Credits
		env["CREDITS_URL"] = desc.Endpoints.Credits
	}
	if desc.Endpoints.Billing != "" {
		env["KAKT_BILLING_URL"] = desc.Endpoints.Billing
		env["PROVIDER_BILLING_BASE_URL"] = desc.Endpoints.Billing
	}
	if desc.Endpoints.OpenFGA != "" {
		env["KAKT_OPENFGA_API_URL"] = desc.Endpoints.OpenFGA
		env["OPENFGA_API_URL"] = desc.Endpoints.OpenFGA
		env["FGA_API_URL"] = desc.Endpoints.OpenFGA
		env["KAKT_OPENFGA_MAX_TUPLES_PER_WRITE"] = "100"
		env["OPENFGA_MAX_TUPLES_PER_WRITE"] = "100"
		if desc.OpenFGAToken != "" {
			env["KAKT_OPENFGA_API_TOKEN"] = desc.OpenFGAToken
			env["OPENFGA_API_TOKEN"] = desc.OpenFGAToken
			env["FGA_API_TOKEN"] = desc.OpenFGAToken
		}
	}
	if desc.Endpoints.Trino != "" {
		env["KAKT_TRINO_URL"] = desc.Endpoints.Trino
		env["KAKT_TRINO_CA_BUNDLE"] = sslCertFile
		env["TRINO_URL"] = desc.Endpoints.Trino
		env["TRINO_CA_BUNDLE"] = sslCertFile
		if desc.TrinoTruststorePath != "" {
			env["KAKT_TRINO_TRUSTSTORE_PATH"] = desc.TrinoTruststorePath
			env["KAKT_TRINO_TRUSTSTORE_PASSWORD"] = desc.TrinoTruststorePassword
			env["TRINO_TRUSTSTORE_PATH"] = desc.TrinoTruststorePath
			env["TRINO_TRUSTSTORE_PASSWORD"] = desc.TrinoTruststorePassword
		}
		if desc.Endpoints.Lakekeeper != "" {
			env["KAKT_LAKEKEEPER_URL"] = desc.Endpoints.Lakekeeper
			env["LAKEKEEPER_URL"] = desc.Endpoints.Lakekeeper
		}
		if desc.Endpoints.LakekeeperCatalog != "" {
			env["KAKT_LAKEKEEPER_CATALOG_URL"] = desc.Endpoints.LakekeeperCatalog
			env["LAKEKEEPER_CATALOG_URL"] = desc.Endpoints.LakekeeperCatalog
		}
		if desc.Endpoints.OPA != "" {
			env["KAKT_OPA_URL"] = desc.Endpoints.OPA
			env["OPA_URL"] = desc.Endpoints.OPA
		}
		if desc.Endpoints.QueryEventsCollector != "" {
			env["KAKT_TRINO_QUERY_EVENTS_URL"] = desc.Endpoints.QueryEventsCollector
			env["TRINO_QUERY_EVENTS_URL"] = desc.Endpoints.QueryEventsCollector
		}
		if desc.ReconcilerCredFile != "" {
			env["KAKT_RECONCILER_CREDENTIALS_FILE"] = desc.ReconcilerCredFile
			env["RECONCILER_CREDENTIALS_FILE"] = desc.ReconcilerCredFile
		}
		if desc.ExecutorCredFile != "" {
			env["KAKT_EXECUTOR_CREDENTIALS_FILE"] = desc.ExecutorCredFile
			env["EXECUTOR_CREDENTIALS_FILE"] = desc.ExecutorCredFile
		}
		if len(desc.LakehouseCatalogs) > 0 {
			env["KAKT_LAKEHOUSE_CATALOG"] = desc.LakehouseCatalogs[0]
			env["LAKEHOUSE_CATALOG"] = desc.LakehouseCatalogs[0]
		}
	}
	for k, v := range desc.Ports {
		if k != "" && v > 0 {
			env[k] = strconv.Itoa(v)
		}
	}
	return env
}
