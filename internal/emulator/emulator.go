package emulator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
	ejoembedded "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/pkg/embedded"
)

// Emulator is a running Agent Sandbox Mode instance of Kamarkat.
type Emulator struct {
	Config     Config
	Descriptor InstanceDescriptor
	RESTConfig *rest.Config
	Client     client.Client
	Clientset  kubernetes.Interface
	Events     *EventLog
	Gateway    *GatewayServer
	OIDC       *OIDCServer
	OpenFGA    *OpenFGAEngine
	Postgres   *PostgresSupervisor
	Lakehouse  *LakehouseSupervisor
	// Observability runs application telemetry (ADR-078 addendum 12) when an
	// app declares telemetry; nil otherwise.
	Observability *ObservabilitySupervisor
	Analytics     *AnalyticsSupervisor // ADR-123 capabilities.analytics; nil unless selected
	GitHub        *GitHubServer        // Local GitHub stand-in (capabilities.github)
	PodRunner     *PodRunner
	NetGuard      *NetworkPolicyGuard
	Webhooks      map[string]ResolvedWebhook

	testEnv *envtest.Environment
	servers []*http.Server
	cancel  context.CancelFunc
	runCtx  context.Context

	lifecycleMu       sync.Mutex
	stateDir          string
	persistDescriptor bool
	baseConfigHash    string
	appPorts          AppPortTable
	appModes          map[string]string
	reservedPorts     map[int]bool
	platformAddrs     []string
	callerGraph       *CallerGraph

	snapMu    sync.Mutex
	snapshots map[string]snapshotState
}

// SetPersistDescriptor controls whether live mutations (apply, mode changes)
// write InstanceDescriptor updates to ~/.cache/kakt-emu/instances. Only
// `kakt emu serve` enables this so in-process Go tests do not pollute the
// developer instance registry.
func (e *Emulator) SetPersistDescriptor(v bool) {
	if e == nil {
		return
	}
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	e.persistDescriptor = v
}

type snapshotState struct {
	CreatedAt        time.Time
	S3Keys           map[string][]byte
	OpenFGA          OpenFGASnapshot
	LakehouseOpenFGA OpenFGASnapshot
}

// Start boots a complete isolated Kamarkat Emulator instance.
func Start(ctx context.Context, cfg Config, stateDir string) (*Emulator, error) {
	if err := ValidateConfig(cfg); err != nil {
		return nil, fmt.Errorf("invalid emulator config: %w", err)
	}
	if stateDir == "" {
		var err error
		stateDir, err = os.MkdirTemp("", "kakt-emu-*")
		if err != nil {
			return nil, fmt.Errorf("creating temp state dir: %w", err)
		}
	} else if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("creating state dir: %w", err)
	}

	resolvedPorts, err := ResolveNamedPorts(cfg.Ports, os.Stderr)
	if err != nil {
		return nil, err
	}
	savedPorts := loadPersistedPorts(stateDir)
	savedModes := loadPersistedModes(stateDir)

	reservedPorts := map[int]bool{}
	for _, p := range resolvedPorts {
		reservedPorts[p] = true
	}
	reservedForApps := map[int]bool{}
	for p, v := range reservedPorts {
		if v {
			reservedForApps[p] = true
		}
	}
	for p, v := range savedPorts.servicePortSet() {
		if v {
			reservedForApps[p] = true
		}
	}
	for _, app := range cfg.Apps {
		for _, p := range app.Ports {
			if p.Preferred > 0 {
				delete(reservedForApps, p.Preferred)
			}
		}
	}
	availSavedApps := filterAvailableAppPorts(savedPorts.Apps, reservedForApps)
	appPorts, err := allocateAppPortsPreserving(cfg.Apps, reservedForApps, availSavedApps)
	if err != nil {
		return nil, err
	}
	usedPorts := map[int]bool{}
	for p, v := range reservedPorts {
		if v {
			usedPorts[p] = true
		}
	}
	for _, pm := range appPorts {
		for _, port := range pm {
			if port > 0 {
				usedPorts[port] = true
			}
		}
	}

	appsByName := make(map[string]AppSpec, len(cfg.Apps))
	for _, a := range cfg.Apps {
		appsByName[a.Name] = a
	}
	baseVC := VarContext{
		RepoDir:  cfg.RepoDir,
		AppPorts: appPorts,
		Apps:     appsByName,
		Secrets:  cfg.Secrets,
	}
	resolvedExternalPG, err := baseVC.ResolveString(cfg.PostgresURL)
	if err != nil {
		return nil, fmt.Errorf("resolving postgresUrl: %w", err)
	}
	resolvedOrigin, err := baseVC.ResolveString(cfg.AppOrigin)
	if err != nil {
		return nil, fmt.Errorf("resolving appOrigin: %w", err)
	}
	cfg.AppOrigin = resolvedOrigin

	idBytes := make([]byte, 6)
	_, _ = rand.Read(idBytes)
	instanceID := hex.EncodeToString(idBytes)

	pki, err := GenerateLocalPKI(filepath.Join(stateDir, "pki"), instanceID, cfg.PreviewDomain)
	if err != nil {
		return nil, err
	}
	assetsDir, err := ResolveEnvtestAssets()
	if err != nil {
		return nil, err
	}

	events := NewEventLog(500)
	oidc, err := NewOIDCServer(events)
	if err != nil {
		return nil, err
	}
	callerGraph := BuildCallerGraph(cfg)
	oidc.ConfigureCallers(cfg.TenantID, callerGraph)
	gw, err := NewGatewayServer(oidc, events, pki.CACertPEM, cfg.Capabilities, cfg.TenantID, cfg.EffectiveAudience())
	if err != nil {
		return nil, err
	}

	baseHash := cfg.CanonicalHash()
	appModes := make(map[string]string, len(cfg.Apps))
	modesMatch := savedModes.ConfigHash == baseHash || savedModes.BaseConfigHash == baseHash
	for _, app := range cfg.Apps {
		m := app.EffectiveMode(cfg.EffectiveMode())
		if baseHash != "" && modesMatch {
			if override, ok := savedModes.Apps[app.Name]; ok && (override == ModeRelease || override == ModeSource) {
				m = override
			}
		}
		appModes[app.Name] = m
	}

	emu := &Emulator{
		Config:         cfg,
		Events:         events,
		Gateway:        gw,
		OIDC:           oidc,
		stateDir:       stateDir,
		baseConfigHash: baseHash,
		appPorts:       appPorts,
		appModes:       appModes,
		callerGraph:    callerGraph,
		snapshots:      map[string]snapshotState{},
	}

	pgSup, err := StartPostgresSupervisorWithPort(ctx, cfg, stateDir, resolvedExternalPG, savedPorts.Postgres, usedPorts)
	if err != nil {
		return nil, err
	}
	emu.Postgres = pgSup
	if pgSup != nil && pgSup.Port > 0 {
		usedPorts[pgSup.Port] = true
	}

	// Start HTTP listeners, preferring saved ports on resume when free so
	// developer-facing URLs stay stable across restarts.
	oidcURL, oidcPort, oidcSrv, err := startHTTPPreferred(oidc.Handler(), savedPorts.OIDC, usedPorts)
	if err != nil {
		return nil, err
	}
	usedPorts[oidcPort] = true
	oidc.Issuer = oidcURL
	emu.servers = append(emu.servers, oidcSrv)

	gwURL, gwPort, gwSrv, err := startHTTPPreferred(gw.GatewayHandler(), savedPorts.Gateway, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[gwPort] = true
	s3URL, s3Port, s3Srv, err := startHTTPPreferred(gw.S3Handler(), savedPorts.S3, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[s3Port] = true
	wsURL, wsPort, wsSrv, err := startHTTPPreferred(gw.WorkspaceSyncHandler(), savedPorts.WorkspaceSync, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[wsPort] = true
	vaultURL, vaultPort, vaultSrv, err := startHTTPPreferred(gw.AgentVaultHandler(), savedPorts.AgentVault, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[vaultPort] = true
	otlpURL, otlpPort, otlpSrv, err := startHTTPPreferred(gw.OTLPHandler(), savedPorts.OTLP, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[otlpPort] = true
	emu.servers = append(emu.servers, gwSrv, s3Srv, wsSrv, vaultSrv, otlpSrv)

	var creditsURL, billingURL string
	if cfg.Capabilities.Credits {
		var cs *http.Server
		var cp int
		creditsURL, cp, cs, err = startHTTPPreferred(gw.CreditsHandler(), savedPorts.Credits, usedPorts)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[cp] = true
		emu.servers = append(emu.servers, cs)
	}
	if cfg.Capabilities.Billing {
		var bs *http.Server
		var bp int
		billingURL, bp, bs, err = startHTTPPreferred(gw.BillingHandler(), savedPorts.Billing, usedPorts)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[bp] = true
		emu.servers = append(emu.servers, bs)
	}
	var openfgaURL, openfgaToken string
	if cfg.Capabilities.OpenFGA {
		fga, fErr := NewOpenFGAEngine(loadPersistedOpenFGAToken(stateDir), events)
		if fErr != nil {
			_ = emu.Stop()
			return nil, fErr
		}
		savePersistedOpenFGAToken(stateDir, fga.Token())
		var fgaSrv *http.Server
		var fp int
		openfgaURL, fp, fgaSrv, err = startHTTPPreferred(fga.Handler(), savedPorts.OpenFGA, usedPorts)
		if err != nil {
			fga.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[fp] = true
		emu.OpenFGA = fga
		openfgaToken = fga.Token()
		emu.servers = append(emu.servers, fgaSrv)
	}
	if cfg.Capabilities.GitHub {
		ghSrv, ghErr := StartGitHubServer(ctx, cfg, stateDir, baseVC, events)
		if ghErr != nil {
			_ = emu.Stop()
			return nil, ghErr
		}
		ghAPIURL, ghAPIPort, ghAPISrv, err := startHTTPPreferred(ghSrv.APIHandler(), savedPorts.GitHubAPI, usedPorts)
		if err != nil {
			ghSrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ghAPIPort] = true
		ghWebURL, ghWebPort, ghWebSrv, err := startHTTPPreferred(ghSrv.WebHandler(), savedPorts.GitHubWeb, usedPorts)
		if err != nil {
			_ = ghAPISrv.Close()
			ghSrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ghWebPort] = true
		ghSrv.APIURL = ghAPIURL
		ghSrv.WebURL = ghWebURL
		emu.GitHub = ghSrv
		emu.servers = append(emu.servers, ghAPISrv, ghWebSrv)
	}

	// Boot real kube-apiserver + etcd (envtest)
	kubeconfigPath := filepath.Join(stateDir, "kubeconfig")
	testEnv, restCfg, err := StartEnvtest(assetsDir, kubeconfigPath)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.testEnv = testEnv
	emu.RESTConfig = restCfg

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	scheme := NewScheme()
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                 scheme,
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptrBool(true)},
		Metrics:                server.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		WebhookServer: webhook.NewServer(webhook.Options{
			Host:    testEnv.WebhookInstallOptions.LocalServingHost,
			Port:    testEnv.WebhookInstallOptions.LocalServingPort,
			CertDir: testEnv.WebhookInstallOptions.LocalServingCertDir,
		}),
	})
	if err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("creating controller manager: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	directClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.Client = directClient
	emu.Clientset = clientset

	// Register real EphemeralJob + PreviewAccess operators
	runCtx, runCancel := context.WithCancel(ctx)
	emu.cancel = runCancel
	emu.runCtx = runCtx

	previewSurface, err := ejoembedded.SetupWithManager(runCtx, mgr, clientset, ejoembedded.Options{
		ProvisioningBudget: 15 * time.Second,
		NetworkPolicy:      cfg.NetworkPolicy,
		PreviewDomain:      cfg.PreviewDomain,
		PlatformNamespace:  cfg.PlatformNamespace,
		OIDCIssuer:         oidcURL,
		OIDCJWKSURL:        oidcURL + "/jwks.json",
		Logger:             logr.Discard(),
	})
	if err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("setting up embedded Kamarkat operators: %w", err)
	}

	previewAppURL, previewAppPort, previewAppSrv, err := startHTTPPreferred(previewSurface.AppAPI, savedPorts.PreviewAppAPI, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[previewAppPort] = true
	gw.PreviewAppAPI = previewSurface.AppAPI
	previewHostURL, previewHostPort, previewHostSrv, err := startHTTPSPreferred(previewSurface.Previews, pki.ServerCertPath, pki.ServerKeyPath, savedPorts.PreviewHost, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[previewHostPort] = true
	emu.servers = append(emu.servers, previewAppSrv, previewHostSrv)

	emu.platformAddrs = []string{
		hostPortFromURL(oidcURL),
		hostPortFromURL(gwURL),
		hostPortFromURL(s3URL),
		hostPortFromURL(wsURL),
		hostPortFromURL(vaultURL),
		hostPortFromURL(otlpURL),
		hostPortFromURL(previewAppURL),
		hostPortFromURL(previewHostURL),
	}
	if emu.GitHub != nil {
		emu.platformAddrs = append(emu.platformAddrs, hostPortFromURL(emu.GitHub.APIURL), hostPortFromURL(emu.GitHub.WebURL))
	}
	emu.reservedPorts = reservedPorts
	emu.appPorts = appPorts
	emu.callerGraph = callerGraph

	// Setup Custom #2 (Userspace Cilium Guard) & Custom #1 (Process Workload Runner)
	allowedAddrs := map[string]bool{}
	for _, a := range emu.platformAddrs {
		if a != "" {
			allowedAddrs[a] = true
		}
	}
	for _, h := range cfg.AllowedEgressHosts {
		lh := strings.ToLower(strings.TrimSpace(h))
		if strings.Contains(lh, ":") {
			allowedAddrs[lh] = true
		}
	}
	guard := &NetworkPolicyGuard{
		Client:       directClient,
		Events:       events,
		AllowedAddrs: allowedAddrs,
		SidecarTargets: map[int]string{
			7070: hostPortFromURL(wsURL),
			7071: hostPortFromURL(wsURL),
		},
		ExtraFQDNs: cfg.AllowedEgressHosts,
	}
	podRunner := NewPodRunner(directClient, clientset, guard, events, stateDir, cfg.ImageMap, pki.CACertPath, vaultURL, wsURL)
	if err := podRunner.SetupWithManager(mgr); err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("setting up PodRunner: %w", err)
	}
	emu.NetGuard = guard
	emu.PodRunner = podRunner

	if cfg.Capabilities.Lakehouse {
		rep := CheckLakehousePrerequisites(runCtx, cfg)
		if !rep.OK {
			_ = emu.Stop()
			return nil, rep.Error()
		}
		sup, lErr := NewLakehouseSupervisor(runCtx, cfg, rep.Resolved, pki, oidc, oidcURL, "", events, directClient, instanceID, stateDir)
		if lErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("initializing lakehouse supervisor: %w", lErr)
		}
		if sErr := sup.SetupWithManager(mgr); sErr != nil {
			_ = sup.Stop(context.Background())
			_ = emu.Stop()
			return nil, fmt.Errorf("setting up CNPG replication controllers: %w", sErr)
		}
		emu.Lakehouse = sup
	}

	if cfg.Capabilities.Observability && cfg.DeclaresTelemetry() {
		obs, oErr := StartObservability(runCtx, cfg, stateDir)
		if oErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting application telemetry (capabilities.observability): %w", oErr)
		}
		emu.Observability = obs
	}

	if cfg.Capabilities.Analytics {
		an, aErr := StartAnalytics(runCtx, cfg, stateDir, emu.Postgres, restCfg, clientset)
		if aErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting analytics (capabilities.analytics): %w", aErr)
		}
		emu.Analytics = an
		for _, a := range an.AllowedAddrs() {
			guard.AllowAddr(a)
			emu.platformAddrs = append(emu.platformAddrs, a)
		}
	}

	// Control plane /__emu/* + MCP HTTP endpoint
	ctrlURL, ctrlPort, ctrlSrv, err := startHTTPPreferred(emu.controlHandler(), savedPorts.Control, usedPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[ctrlPort] = true
	emu.servers = append(emu.servers, ctrlSrv)
	if emu.Lakehouse != nil {
		emu.Lakehouse.SetControlURL(ctrlURL)
	}

	ep := Endpoints{
		K8sAPI:        restCfg.Host,
		Control:       ctrlURL,
		OIDCIssuer:    oidcURL,
		JWKS:          oidcURL + "/jwks.json",
		Gateway:       gwURL,
		PreviewAppAPI: previewAppURL,
		PreviewHost:   previewHostURL,
		S3:            s3URL,
		WorkspaceSync: wsURL,
		AgentVault:    vaultURL,
		Credits:       creditsURL,
		Billing:       billingURL,
		OpenFGA:       openfgaURL,
		OTLP:          otlpURL,
		MCP:           ctrlURL + "/__emu/mcp",
	}
	if emu.Postgres != nil && len(emu.Postgres.DatabaseURLs) > 0 {
		ep.Databases = emu.Postgres.DatabaseURLs
	}
	if emu.Observability != nil {
		ep.ObservabilityQuery = emu.Observability.QueryURL
	}
	if emu.Analytics != nil {
		ep.AnalyticsCube = emu.Analytics.CubeURL
		ep.AnalyticsRegistry = emu.Analytics.RegistryHost
		ep.AnalyticsSigning = emu.Analytics.SigningURL
	}
	if emu.GitHub != nil {
		ep.GitHubAPI = emu.GitHub.APIURL
		ep.GitHubWeb = emu.GitHub.WebURL
		ep.GitHubSourceHost = emu.GitHub.sourceHost
	}

	if err := SeedBaselineResources(runCtx, directClient, cfg, ep); err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("seeding baseline resources: %w", err)
	}
	if err := emu.loadRetainedRuntimeState(runCtx); err != nil {
		_ = emu.Stop()
		return nil, err
	}

	appIdentityDescs, callerDescs := callerGraph.Descriptors(cfg)
	pgid, _ := syscall.Getpgid(os.Getpid())
	emu.Descriptor = InstanceDescriptor{
		ID:              instanceID,
		Name:            cfg.Name,
		Mode:            cfg.EffectiveMode(),
		PID:             os.Getpid(),
		PGID:            pgid,
		ConfigHash:      cfg.CanonicalHash(),
		Namespace:       cfg.Namespace,
		TenantID:        cfg.TenantID,
		AppID:           cfg.AppID,
		IDTokenAudience: cfg.EffectiveAudience(),
		StateDir:        stateDir,
		KubeconfigPath:  kubeconfigPath,
		CACertPath:      pki.CACertPath,
		StartedAt:       time.Now().UTC(),
		Endpoints:       ep,
		OpenFGAToken:    openfgaToken,
		Ports:           resolvedPorts,
		Apps:            appPorts,
		AppIdentities:   appIdentityDescs,
		Callers:         callerDescs,
	}

	go func() {
		_ = mgr.Start(runCtx)
	}()

	// Wait briefly for webhook server and manager cache sync
	if !mgr.GetCache().WaitForCacheSync(runCtx) {
		_ = emu.Stop()
		return nil, fmt.Errorf("controller-runtime cache failed to sync")
	}

	if emu.Lakehouse != nil {
		if err := emu.Lakehouse.Start(runCtx); err != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting lakehouse platform services: %w", err)
		}
		emu.Descriptor.Endpoints.Lakekeeper = emu.Lakehouse.LakekeeperURL
		emu.Descriptor.Endpoints.LakekeeperCatalog = emu.Lakehouse.LakekeeperURL + "/catalog"
		emu.Descriptor.Endpoints.Trino = emu.Lakehouse.TrinoURL
		emu.Descriptor.Endpoints.OPA = emu.Lakehouse.OPAURL
		emu.Descriptor.Endpoints.LakehouseOpenFGA = emu.Lakehouse.OpenFGAURL
		emu.Descriptor.Endpoints.LakehouseS3 = emu.Lakehouse.S3URL
		emu.Descriptor.Endpoints.QueryEventsCollector = ctrlURL + "/__emu/lakehouse/query-events"
		emu.Descriptor.LakehouseOpenFGAToken = emu.Lakehouse.OpenFGAToken
		emu.Descriptor.LakehouseCatalogs = emu.Lakehouse.Catalogs
		emu.Descriptor.ReconcilerCredFile = emu.Lakehouse.ReconcilerCredFile
		emu.Descriptor.ExecutorCredFile = emu.Lakehouse.ExecutorCredFile
		emu.Descriptor.TrinoTruststorePath = emu.Lakehouse.trust.Path
		emu.Descriptor.TrinoTruststorePassword = emu.Lakehouse.trust.Password
	}

	vc := VarContext{
		RepoDir:     cfg.RepoDir,
		Bindings:    EnvMap(emu.Descriptor),
		AppPorts:    appPorts,
		Apps:        appsByName,
		Secrets:     cfg.Secrets,
		CallerGraph: callerGraph,
	}
	resolvedImageMap, err := resolveImageMapVars(cfg.ImageMap, vc)
	if err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("resolving imageMap variables: %w", err)
	}
	cfg.ImageMap = resolvedImageMap
	podRunner.SetImageMap(resolvedImageMap)

	for i, h := range cfg.AllowedEgressHosts {
		resH, rErr := vc.ResolveString(h)
		if rErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("allowedEgressHosts[%d]: %w", i, rErr)
		}
		lh := strings.ToLower(strings.TrimSpace(resH))
		if strings.Contains(lh, ":") {
			guard.AllowAddr(lh)
		}
		guard.ExtraFQDNs = append(guard.ExtraFQDNs, resH)
	}

	compiledRoutes, err := buildCompiledRoutes(cfg, appPorts)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	if err := gw.SetRoutes(compiledRoutes); err != nil {
		_ = emu.Stop()
		return nil, err
	}

	resolvedHooks, err := resolveWebhookSources(cfg.Webhooks, vc)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.Webhooks = resolvedHooks
	if emu.GitHub != nil {
		if err := emu.GitHub.ConfigureRuntime(cfg, vc, gwURL, resolvedHooks); err != nil {
			_ = emu.Stop()
			return nil, err
		}
	}

	if err := startDeclaredApps(runCtx, directClient, cfg, podRunner, guard, vc, appPorts, ep, emu.Observability, emu.Analytics, emu.appModes); err != nil {
		_ = emu.Stop()
		return nil, err
	}

	emu.lifecycleMu.Lock()
	emu.refreshAppStatusesLocked()
	_ = savePersistedPorts(stateDir, persistedPorts{
		Control:       urlPort(ctrlURL),
		OIDC:          urlPort(oidcURL),
		Gateway:       urlPort(gwURL),
		PreviewAppAPI: urlPort(previewAppURL),
		PreviewHost:   urlPort(previewHostURL),
		S3:            urlPort(s3URL),
		WorkspaceSync: urlPort(wsURL),
		AgentVault:    urlPort(vaultURL),
		OTLP:          urlPort(otlpURL),
		Credits:       urlPort(creditsURL),
		Billing:       urlPort(billingURL),
		OpenFGA:       urlPort(openfgaURL),
		GitHubAPI:     urlPort(ep.GitHubAPI),
		GitHubWeb:     urlPort(ep.GitHubWeb),
		Postgres: func() int {
			if emu.Postgres != nil {
				return emu.Postgres.Port
			}
			return 0
		}(),
		Apps: appPorts,
	})
	emu.lifecycleMu.Unlock()

	return emu, nil
}

// Stop shuts down child workload processes, HTTP servers, controller manager, and envtest
// after persisting retained platform state to stateDir/state/.
func (e *Emulator) Stop() error {
	if e.PodRunner != nil {
		e.PodRunner.StopAll()
	}
	_ = e.persistRuntimeState(context.Background())
	if e.Lakehouse != nil {
		_ = e.Lakehouse.Stop(context.Background())
	}
	if e.Observability != nil {
		e.Observability.Stop()
	}
	if e.Analytics != nil {
		e.Analytics.Stop()
	}
	if e.Postgres != nil {
		e.Postgres.Stop()
	}
	if e.GitHub != nil {
		e.GitHub.Close()
	}
	if e.cancel != nil {
		e.cancel()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, s := range e.servers {
		if s != nil {
			_ = s.Shutdown(sctx)
		}
	}
	if e.OpenFGA != nil {
		e.OpenFGA.Close()
	}
	if e.testEnv != nil {
		return e.testEnv.Stop()
	}
	return nil
}

func (e *Emulator) controlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__emu/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"status": "ok", "id": e.Descriptor.ID, "name": e.Descriptor.Name})
	})
	mux.HandleFunc("GET /__emu/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, e.liveDescriptor())
	})
	mux.HandleFunc("GET /__emu/urls", e.handleURLs)
	mux.HandleFunc("GET /__emu/events", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		writeJSONResp(w, http.StatusOK, map[string]any{"events": e.Events.List(kind)})
	})
	mux.HandleFunc("GET /__emu/logs/{ns}/{pod}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte(e.PodRunner.Logs(r.PathValue("ns"), r.PathValue("pod"))))
	})
	mux.HandleFunc("GET /__emu/logs/{name}", e.handleAppLogs)
	mux.HandleFunc("GET /__emu/apps/{name}/logs", e.handleAppLogs)
	if e.Observability != nil {
		mux.Handle("/__emu/observability/", e.Observability.InspectHandler())
	}
	if e.Analytics != nil {
		mux.Handle(AnalyticsControlPrefix, e.Analytics.ControlHandler())
	}
	mux.HandleFunc("POST /__emu/apps/{name}/restart", e.handleRestartApp)
	mux.HandleFunc("POST /__emu/apps/{name}/mode", e.handleSetAppMode)
	mux.HandleFunc("POST /__emu/mode", e.handleSetInstanceMode)
	mux.HandleFunc("GET /__emu/github/access", e.handleGitHubAccess)
	mux.HandleFunc("POST /__emu/github/access/grant", e.handleGitHubAccessGrant)
	mux.HandleFunc("POST /__emu/github/access/revoke", e.handleGitHubAccessRevoke)
	mux.HandleFunc("GET /__emu/github/status", e.handleGitHubStatus)
	mux.HandleFunc("POST /__emu/github/repos/{owner}/{repo}/sync", e.handleGitHubSyncRepo)
	mux.HandleFunc("POST /__emu/sandboxes/{name}/recycle", e.handleRecycleSandbox)
	mux.HandleFunc("POST /__emu/sandboxes/{ns}/{name}/recycle", e.handleRecycleSandbox)
	mux.HandleFunc("POST /__emu/apply", e.handleApplyConfig)
	mux.HandleFunc("POST /__emu/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := e.resetState(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"reset": true})
	})
	if e.Lakehouse != nil && e.Lakehouse.QueryEvents != nil {
		e.Lakehouse.QueryEvents.RegisterRoutes(mux)
		mux.HandleFunc("GET /__emu/lakehouse/status", func(w http.ResponseWriter, _ *http.Request) {
			writeJSONResp(w, http.StatusOK, e.Lakehouse.Status())
		})
		mux.HandleFunc("POST /__emu/lakehouse/reconcile", func(w http.ResponseWriter, r *http.Request) {
			if e.Lakehouse.Reconciler == nil {
				http.Error(w, "reconciler not active", http.StatusServiceUnavailable)
				return
			}
			holder := r.URL.Query().Get("holder")
			res, rErr := e.Lakehouse.Reconciler.Reconcile(r.Context(), holder)
			if rErr != nil {
				http.Error(w, rErr.Error(), http.StatusInternalServerError)
				return
			}
			writeJSONResp(w, http.StatusOK, res)
		})
		mux.HandleFunc("POST /__emu/lakehouse/restart-trino", func(w http.ResponseWriter, r *http.Request) {
			if rErr := e.Lakehouse.RestartTrino(r.Context()); rErr != nil {
				http.Error(w, rErr.Error(), http.StatusInternalServerError)
				return
			}
			e.Descriptor.Endpoints.Trino = e.Lakehouse.TrinoURL
			writeJSONResp(w, http.StatusOK, map[string]any{"restarted": true, "trinoUrl": e.Lakehouse.TrinoURL})
		})
	}
	mux.HandleFunc("POST /__emu/snapshot", e.handleSaveSnapshot)
	mux.HandleFunc("GET /__emu/snapshot", e.handleListSnapshots)
	mux.HandleFunc("POST /__emu/restore", e.handleRestoreSnapshot)
	mux.HandleFunc("POST /__emu/faults", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Namespace string `json:"namespace"`
			Pod       string `json:"pod"`
			Reason    string `json:"reason"` // NotTriggerScaleUp | TriggeredScaleUp
			Message   string `json:"message"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.Namespace == "" {
			req.Namespace = e.Config.Namespace
		}
		if req.Reason == "" {
			req.Reason = "NotTriggerScaleUp"
		}
		if req.Message == "" {
			req.Message = "injected fault via /__emu/faults"
		}
		ev := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "emu-fault-",
				Namespace:    req.Namespace,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:      "Pod",
				Namespace: req.Namespace,
				Name:      req.Pod,
			},
			Reason:  req.Reason,
			Message: req.Message,
			Type:    corev1.EventTypeWarning,
			Source:  corev1.EventSource{Component: "cluster-autoscaler"},
		}
		if err := e.Client.Create(r.Context(), ev); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		e.Events.Record(EventRecord{Kind: "fault", Namespace: req.Namespace, Pod: req.Pod, Target: req.Reason, Message: req.Message})
		writeJSONResp(w, http.StatusCreated, map[string]any{"injected": req.Reason, "event": ev.Name})
	})
	mux.HandleFunc("GET /__emu/census", func(w http.ResponseWriter, r *http.Request) {
		report, err := e.Census(r.Context())
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, report)
	})
	// Forward OIDC mint convenience
	mux.HandleFunc("POST /__emu/auth/token", func(w http.ResponseWriter, r *http.Request) {
		e.OIDC.Handler().ServeHTTP(w, r)
	})
	mux.HandleFunc("POST /__emu/webhooks/{name}", e.handleSignedWebhookDispatch)
	return mux
}

func (e *Emulator) handleSignedWebhookDispatch(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	wh, ok := e.Webhooks[name]
	if !ok {
		http.Error(w, fmt.Sprintf("webhook source %q is not declared in kamarkat-emu.yaml", name), http.StatusNotFound)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	event := r.URL.Query().Get("event")
	deliveryID := r.URL.Query().Get("deliveryId")
	var payloadBytes []byte
	var extraHeaders map[string]string
	var envelope struct {
		Event      string            `json:"event"`
		DeliveryID string            `json:"deliveryId"`
		Headers    map[string]string `json:"headers"`
		Payload    json.RawMessage   `json:"payload"`
	}
	if len(bytes.TrimSpace(raw)) > 0 && json.Unmarshal(raw, &envelope) == nil && len(envelope.Payload) > 0 {
		if envelope.Event != "" {
			event = envelope.Event
		}
		if envelope.DeliveryID != "" {
			deliveryID = envelope.DeliveryID
		}
		extraHeaders = envelope.Headers
		payloadBytes = envelope.Payload
	} else {
		payloadBytes = raw
		if len(bytes.TrimSpace(payloadBytes)) == 0 {
			payloadBytes = []byte(`{}`)
		}
	}
	status, respBody, err := DeliverSignedWebhook(r.Context(), e.Descriptor.Endpoints.Gateway, wh, event, deliveryID, payloadBytes, extraHeaders)
	if err != nil {
		http.Error(w, fmt.Sprintf("delivering webhook %q: %v", name, err), http.StatusBadGateway)
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"delivered": true,
		"webhook":   name,
		"path":      wh.Path,
		"status":    status,
		"body":      string(respBody),
	})
}

// CensusReport detects leaked resources across tests.
type CensusReport struct {
	Clean          bool     `json:"clean"`
	EphemeralJobs  []string `json:"ephemeralJobs,omitempty"`
	PreviewAccess  []string `json:"previewAccesses,omitempty"`
	AppPods        []string `json:"appPods,omitempty"`
	ActiveProcs    int      `json:"activeProcs"`
	S3ObjectCount  int      `json:"s3ObjectCount"`
	NetworkDenials int      `json:"networkDenials"`
}

func (e *Emulator) Census(ctx context.Context) (CensusReport, error) {
	var jobs computev1alpha1.EphemeralJobList
	if err := e.Client.List(ctx, &jobs, client.InNamespace(e.Config.Namespace)); err != nil {
		return CensusReport{}, err
	}
	var previews computev1alpha1.PreviewAccessList
	if err := e.Client.List(ctx, &previews, client.InNamespace(e.Config.Namespace)); err != nil {
		return CensusReport{}, err
	}
	rep := CensusReport{
		AppPods:        e.PodRunner.ActiveAppNames(),
		ActiveProcs:    e.PodRunner.ActiveCount(),
		S3ObjectCount:  len(e.Gateway.S3.Keys()),
		NetworkDenials: len(e.Events.List("network_denied")),
	}
	for _, j := range jobs.Items {
		rep.EphemeralJobs = append(rep.EphemeralJobs, j.Name)
	}
	for _, p := range previews.Items {
		rep.PreviewAccess = append(rep.PreviewAccess, p.Name)
	}
	rep.Clean = len(rep.EphemeralJobs) == 0 && len(rep.PreviewAccess) == 0 && rep.ActiveProcs == 0
	return rep, nil
}

func (e *Emulator) resetState(ctx context.Context) error {
	e.PodRunner.StopAll()
	var previews computev1alpha1.PreviewAccessList
	if err := e.Client.List(ctx, &previews, client.InNamespace(e.Config.Namespace)); err == nil {
		for i := range previews.Items {
			_ = e.Client.Delete(ctx, &previews.Items[i])
		}
	}
	var jobs computev1alpha1.EphemeralJobList
	if err := e.Client.List(ctx, &jobs, client.InNamespace(e.Config.Namespace)); err == nil {
		for i := range jobs.Items {
			_ = e.Client.Delete(ctx, &jobs.Items[i])
		}
	}
	e.Gateway.S3.Reset()
	e.Gateway.Credits.Reset()
	e.Gateway.Billing.Reset()
	e.Gateway.OTLP.Reset()
	e.Gateway.Vault.Reset()
	if e.Observability != nil {
		if err := e.Observability.Reset(ctx); err != nil {
			return err
		}
	}
	if e.Postgres != nil {
		if err := e.Postgres.Reset(ctx); err != nil {
			return err
		}
	}
	if e.OpenFGA != nil {
		if err := e.OpenFGA.Reset(); err != nil {
			return err
		}
	}
	if e.Lakehouse != nil {
		for _, gvk := range []schema.GroupVersionKind{cnpgSubscriptionGVK, cnpgPublicationGVK} {
			var list unstructured.UnstructuredList
			list.SetGroupVersionKind(gvk)
			if err := e.Client.List(ctx, &list, client.InNamespace(e.Config.Namespace)); err == nil {
				for i := range list.Items {
					_ = e.Client.Delete(ctx, &list.Items[i])
				}
			}
		}
		if err := e.Lakehouse.Reset(ctx); err != nil {
			return err
		}
		e.Descriptor.Endpoints.LakehouseS3 = e.Lakehouse.S3URL
		e.Descriptor.Endpoints.Lakekeeper = e.Lakehouse.LakekeeperURL
		e.Descriptor.Endpoints.LakekeeperCatalog = e.Lakehouse.LakekeeperURL + "/catalog"
		e.Descriptor.Endpoints.LakehouseOpenFGA = e.Lakehouse.OpenFGAURL
		e.Descriptor.Endpoints.OPA = e.Lakehouse.OPAURL
		e.Descriptor.Endpoints.Trino = e.Lakehouse.TrinoURL
	}
	e.Events.Reset()
	return nil
}

func startHTTP(h http.Handler) (string, *http.Server, error) {
	u, _, srv, err := startHTTPPreferred(h, 0, nil)
	return u, srv, err
}

func startHTTPPreferred(h http.Handler, preferred int, reserved map[int]bool) (string, int, *http.Server, error) {
	var (
		ln   net.Listener
		port int
		err  error
	)
	if preferred > 0 {
		ln, port, err = ListenAvailablePort("127.0.0.1", preferred, reserved, io.Discard)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			port = ln.Addr().(*net.TCPAddr).Port
		}
	}
	if err != nil {
		return "", 0, nil, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), port, srv, nil
}

func startHTTPS(h http.Handler, certPath, keyPath string) (string, *http.Server, error) {
	u, _, srv, err := startHTTPSPreferred(h, certPath, keyPath, 0, nil)
	return u, srv, err
}

func startHTTPSPreferred(h http.Handler, certPath, keyPath string, preferred int, reserved map[int]bool) (string, int, *http.Server, error) {
	cert, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		return "", 0, nil, err
	}
	var (
		ln   net.Listener
		port int
	)
	if preferred > 0 {
		ln, port, err = ListenAvailablePort("127.0.0.1", preferred, reserved, io.Discard)
	} else {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err == nil {
			port = ln.Addr().(*net.TCPAddr).Port
		}
	}
	if err != nil {
		return "", 0, nil, err
	}
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{cert}})
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(tlsLn) }()
	return "https://" + ln.Addr().String(), port, srv, nil
}

func urlPort(raw string) int {
	if raw == "" {
		return 0
	}
	hp := hostPortFromURL(raw)
	_, portStr, err := net.SplitHostPort(hp)
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil {
		return 0
	}
	return p
}

func filterAvailableAppPorts(saved AppPortTable, reserved map[int]bool) AppPortTable {
	if len(saved) == 0 {
		return nil
	}
	out := make(AppPortTable, len(saved))
	for appName, pm := range saved {
		kept := map[string]int{}
		for portName, p := range pm {
			if p <= 0 || reserved[p] {
				continue
			}
			ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
			if err != nil {
				continue
			}
			_ = ln.Close()
			kept[portName] = p
		}
		if len(kept) > 0 {
			out[appName] = kept
		}
	}
	return out
}

func hostPortFromURL(raw string) string {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://")
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		return trimmed
	}
	_ = host
	return trimmed
}
