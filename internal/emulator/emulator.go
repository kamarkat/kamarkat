package emulator

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"k8s.io/apimachinery/pkg/api/meta"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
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

	"github.com/kamarkat/kamarkat/internal/platform/gitproxy"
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
	StandIns      *StandInSet          // Generic HTTP Bearer stand-ins (standIns[])
	YouTube       *YouTubeServer       // YouTube stand-in (capabilities.youtube)
	S3            *S3Supervisor        // Supervised versitygw v1.11.0 (capabilities.s3/kagent)
	Gitea         *GiteaServer         // Supervised Gitea (capabilities.gitea)
	OCIRegistry   *OCIRegistry         // Local OCI Distribution registry (capabilities.ociRegistry/kagent)
	NPMRegistry   *NPMRegistry         // Local npm registry with npmjs fallback
	Kagent        *KagentSupervisor    // Supervised kagent + substrate stack (capabilities.kagent)
	PodRunner     *PodRunner
	Apps          *AppProcessSupervisor // Supervised apps[] in substrate: k3s mode
	NetGuard      *NetworkPolicyGuard
	Webhooks      map[string]ResolvedWebhook
	nodeIP        string

	testEnv *envtest.Environment
	servers []*http.Server
	cancel  context.CancelFunc
	runCtx  context.Context

	lifecycleMu       sync.Mutex
	stateDir          string
	persistDescriptor bool
	// retainedStateLoaded is set once the state an earlier run kept is loaded: only then is this run's saved over it.
	retainedStateLoaded bool
	baseConfigHash      string
	appPorts            AppPortTable
	appModes            map[string]string
	reservedPorts       map[int]bool
	platformAddrs       []string
	callerGraph         *CallerGraph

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
	if stateDir != "" {
		if err := RecoverInterruptedRestore(stateDir); err != nil {
			return nil, err
		}
	}
	provider, err := NewSubstrateProvider(cfg)
	if err != nil {
		return nil, fmt.Errorf("selecting substrate provider: %w", err)
	}
	isK3s := provider.IsK3s()
	var (
		resolvedKagent ResolvedKagentPaths
		extraCRDs      []*apiextensionsv1.CustomResourceDefinition
		nodeIP         string
	)
	if isK3s {
		var ipErr error
		nodeIP, ipErr = detectGuestNodeIP(cfg.NodeIP)
		if ipErr != nil {
			return nil, ipErr
		}
		if cfg.Capabilities.S3 || cfg.Capabilities.Kagent {
			if _, ok := ResolveCachedVersityGW(cfg.S3); !ok {
				return nil, fmt.Errorf("capabilities.s3/kagent requires versitygw v1.11.0 in cache")
			}
		}
	} else if cfg.Capabilities.Kagent {
		var kErr error
		resolvedKagent, kErr = ResolveCachedKagentPaths(cfg.Kagent, cfg.S3)
		if kErr != nil {
			return nil, kErr
		}
		var cErr error
		extraCRDs, cErr = LoadKagentCRDs(resolvedKagent)
		if cErr != nil {
			return nil, fmt.Errorf("loading kagent CRDs: %w", cErr)
		}
	} else if cfg.Capabilities.S3 {
		if _, ok := ResolveCachedVersityGW(cfg.S3); !ok {
			return nil, fmt.Errorf("capabilities.s3 requires versitygw v1.11.0 in cache (run `kakt emu fetch s3`)")
		}
	}
	if cfg.Capabilities.Gitea {
		if _, err := ResolveCachedGitea(cfg.Gitea); err != nil {
			return nil, err
		}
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

	var (
		pkiErr   error
		extraIPs []net.IP
		extraDNS []string
	)
	if isK3s {
		if parsed := net.ParseIP(nodeIP); parsed != nil {
			extraIPs = append(extraIPs, parsed)
		}
		extraDNS = append(extraDNS,
			"*."+cfg.PlatformNamespace+".svc.cluster.local",
			"*."+cfg.Namespace+".svc.cluster.local",
		)
	}
	pki, pkiErr := GenerateLocalPKIWithSANs(filepath.Join(stateDir, "pki"), instanceID, cfg.PreviewDomain, extraDNS, extraIPs)
	if pkiErr != nil {
		return nil, pkiErr
	}
	var assetsDir string
	if !isK3s {
		assetsDir, err = ResolveEnvtestAssets()
		if err != nil {
			return nil, err
		}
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
	gw.InstanceID = instanceID
	gw.InstanceName = cfg.Name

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
		nodeIP:         nodeIP,
	}

	pgSup, err := StartPostgresSupervisorWithPort(ctx, cfg, stateDir, resolvedExternalPG, savedPorts.Postgres, usedPorts)
	if err != nil {
		return nil, err
	}
	emu.Postgres = pgSup
	if pgSup != nil && pgSup.Port > 0 {
		usedPorts[pgSup.Port] = true
	}

	// Start HTTP/HTTPS listeners. In substrate: k3s mode, platform services dual-bind loopback + nodeIP
	// while AgentGateway binds fixed HTTPS port (default 8443) for Lima static forwarding (§A1.3, §A3.2).
	bindHost := provider.BindHost(nodeIP)
	oidcURL, oidcPort, oidcSrv, err := startHTTPDualBind(oidc.Handler(), savedPorts.OIDC, usedPorts, bindHost)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[oidcPort] = true
	oidc.Issuer = oidcURL
	emu.servers = append(emu.servers, oidcSrv)

	var (
		gwURL  string
		gwPort int
		gwSrv  *http.Server
	)
	if isK3s {
		gwPort = cfg.GatewayPort
		gwURL, gwSrv, err = startHTTPSExact(gw.GatewayHandler(), pki.ServerCertPath, pki.ServerKeyPath, gwPort)
	} else {
		gwURL, gwPort, gwSrv, err = startHTTPPreferred(gw.GatewayHandler(), savedPorts.Gateway, usedPorts)
	}
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[gwPort] = true
	var (
		s3URL  string
		s3Port int
	)
	if cfg.Capabilities.S3 || cfg.Capabilities.Kagent {
		s3Cfg := cfg
		if isK3s {
			s3Cfg.S3.Buckets = append([]string(nil), cfg.S3.Buckets...)
			for _, reqB := range []string{"kakt-assets", "ate-snapshots"} {
				hasB := false
				for _, b := range s3Cfg.S3.Buckets {
					if b == reqB {
						hasB = true
						break
					}
				}
				if !hasB {
					s3Cfg.S3.Buckets = append(s3Cfg.S3.Buckets, reqB)
				}
			}
		}
		s3Sup, sErr := StartS3(ctx, s3Cfg, pki, stateDir, savedPorts.S3, usedPorts)
		if sErr != nil {
			_ = emu.Stop()
			return nil, sErr
		}
		emu.S3 = s3Sup
		s3URL = s3Sup.URL
		s3Port = s3Sup.Port
		usedPorts[s3Port] = true
	} else {
		var s3Srv *http.Server
		s3URL, s3Port, s3Srv, err = startHTTPPreferred(gw.S3Handler(), savedPorts.S3, usedPorts)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[s3Port] = true
		emu.servers = append(emu.servers, s3Srv)
	}
	if cfg.Capabilities.Gitea {
		emu.Gitea, err = StartGitea(ctx, cfg, pki, stateDir, savedPorts.Gitea, usedPorts)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
	}
	if cfg.Capabilities.OCIRegistry || cfg.Capabilities.Kagent {
		ociReg, rErr := NewOCIRegistry(stateDir)
		if rErr != nil {
			_ = emu.Stop()
			return nil, rErr
		}
		ociURL, ociPort, ociSrv, rErr := startHTTPDualBind(ociReg.Handler(), savedPorts.OCIRegistry, usedPorts, bindHost)
		if rErr != nil {
			_ = emu.Stop()
			return nil, rErr
		}
		ociReg.SetEndpoint(ociURL)
		usedPorts[ociPort] = true
		emu.OCIRegistry = ociReg
		emu.servers = append(emu.servers, ociSrv)
	}
	npmReg, nErr := NewNPMRegistry(stateDir)
	if nErr != nil {
		_ = emu.Stop()
		return nil, nErr
	}
	npmURL, npmPort, npmSrv, nErr := startHTTPDualBind(npmReg.Handler(), savedPorts.NPMRegistry, usedPorts, bindHost)
	if nErr != nil {
		_ = emu.Stop()
		return nil, nErr
	}
	npmReg.SetEndpoint(npmURL)
	usedPorts[npmPort] = true
	emu.NPMRegistry = npmReg
	emu.servers = append(emu.servers, npmSrv)
	wsURL, wsPort, wsSrv, err := startHTTPDualBind(gw.WorkspaceSyncHandler(), savedPorts.WorkspaceSync, usedPorts, bindHost)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[wsPort] = true
	vaultURL, vaultPort, vaultSrv, err := startHTTPDualBind(gw.AgentVaultHandler(), savedPorts.AgentVault, usedPorts, bindHost)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[vaultPort] = true
	otlpURL, otlpPort, otlpSrv, err := startHTTPDualBind(gw.OTLPHandler(), savedPorts.OTLP, usedPorts, bindHost)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[otlpPort] = true
	emu.servers = append(emu.servers, gwSrv, wsSrv, vaultSrv, otlpSrv)

	var creditsURL, billingURL string
	if cfg.Capabilities.Credits {
		var cs *http.Server
		var cp int
		creditsURL, cp, cs, err = startHTTPDualBind(gw.CreditsHandler(), savedPorts.Credits, usedPorts, bindHost)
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
		billingURL, bp, bs, err = startHTTPDualBind(gw.BillingHandler(), savedPorts.Billing, usedPorts, bindHost)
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
		openfgaURL, fp, fgaSrv, err = startHTTPDualBind(fga.Handler(), savedPorts.OpenFGA, usedPorts, bindHost)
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
		ghAPIURL, ghAPIPort, ghAPISrv, err := startHTTPDualBind(ghSrv.APIHandler(), savedPorts.GitHubAPI, usedPorts, bindHost)
		if err != nil {
			ghSrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ghAPIPort] = true
		ghWebURL, ghWebPort, ghWebSrv, err := startHTTPDualBind(ghSrv.WebHandler(), savedPorts.GitHubWeb, usedPorts, bindHost)
		if err != nil {
			_ = ghAPISrv.Close()
			ghSrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ghWebPort] = true
		ghSrv.APIURL = ghAPIURL
		ghSrv.WebURL = ghWebURL
		if emu.NPMRegistry != nil {
			ghSrv.npmRegistryURL = emu.NPMRegistry.URL()
		}
		emu.GitHub = ghSrv
		emu.servers = append(emu.servers, ghAPISrv, ghWebSrv)
	}
	if cfg.Capabilities.YouTube {
		ytSrv, ytErr := StartYouTubeServer(cfg, stateDir)
		if ytErr != nil {
			_ = emu.Stop()
			return nil, ytErr
		}
		ytAPIURL, ytAPIPort, ytAPISrv, err := startHTTPDualBind(ytSrv.APIHandler(), savedPorts.YouTubeAPI, usedPorts, bindHost)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ytAPIPort] = true
		ytEmbedURL, ytEmbedPort, ytEmbedSrv, err := startHTTPDualBind(ytSrv.EmbedHandler(), savedPorts.YouTubeEmbed, usedPorts, bindHost)
		if err != nil {
			_ = ytAPISrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		usedPorts[ytEmbedPort] = true
		ytSrv.APIURL = ytAPIURL
		ytSrv.EmbedURL = ytEmbedURL
		if err := ytSrv.PublishClientFiles(); err != nil {
			_ = ytAPISrv.Close()
			_ = ytEmbedSrv.Close()
			_ = emu.Stop()
			return nil, err
		}
		emu.YouTube = ytSrv
		emu.servers = append(emu.servers, ytAPISrv, ytEmbedSrv)
	}

	kubeconfigPath, testEnv, restCfg, err := provider.StartControlPlane(ctx, cfg, stateDir, assetsDir, extraCRDs)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.testEnv = testEnv
	emu.RESTConfig = restCfg

	ctrl.SetLogger(zap.New(zap.UseDevMode(false)))
	scheme := NewScheme()
	mgrOpts := ctrl.Options{
		Scheme:                 scheme,
		Controller:             ctrlconfig.Controller{SkipNameValidation: ptrBool(true)},
		Metrics:                server.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
	}
	if testEnv != nil {
		mgrOpts.WebhookServer = webhook.NewServer(webhook.Options{
			Host:    testEnv.WebhookInstallOptions.LocalServingHost,
			Port:    testEnv.WebhookInstallOptions.LocalServingPort,
			CertDir: testEnv.WebhookInstallOptions.LocalServingCertDir,
		})
	}
	mgr, err := ctrl.NewManager(restCfg, mgrOpts)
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

	// Published app exports are read from the instance's object storage, where a product's publish writes them.
	var staticObjects ejoembedded.StaticObjects
	if emu.S3 != nil {
		exports, err := newStaticExports(emu.S3, pki.CACertPEM)
		if err != nil {
			_ = emu.Stop()
			return nil, err
		}
		staticObjects = exports
	}
	// The preview host listens first: links to a preview carry the port it was given (ADR-108).
	previewMux := http.NewServeMux()
	previewMux.HandleFunc("GET /__emu/instance", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"instanceId": instanceID,
			"name":       cfg.Name,
		})
	})
	var (
		previewHostURL  string
		previewHostPort int
		previewHostSrv  *http.Server
	)
	if isK3s {
		previewHostPort = cfg.PreviewHostPort
		previewHostURL, previewHostSrv, err = startHTTPExact(previewMux, previewHostPort)
	} else {
		previewHostURL, previewHostPort, previewHostSrv, err = startHTTPPreferred(previewMux, savedPorts.PreviewHost, usedPorts)
	}
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[previewHostPort] = true
	emu.servers = append(emu.servers, previewHostSrv)

	// The application's app hosts, for its appHosts routes (ADR-108 amendment 2026-12-25): every Ready preview and
	// published record of its namespace, at the preview host's loopback origin.
	appOriginPort := previewHostPort
	gw.AppOrigins = func(ctx context.Context) ([]string, error) {
		var l computev1alpha1.PreviewAccessList
		if err := emu.Client.List(ctx, &l, client.InNamespace(cfg.Namespace)); err != nil {
			return nil, fmt.Errorf("listing the application's preview records: %w", err)
		}
		origins := make([]string, 0, len(l.Items))
		for _, rec := range l.Items {
			if rec.Status.Host != "" && meta.IsStatusConditionTrue(rec.Status.Conditions, "Ready") {
				origins = append(origins, fmt.Sprintf("http://%s:%d", rec.Status.Host, appOriginPort))
			}
		}
		return origins, nil
	}

	previewSurface, err := ejoembedded.SetupWithManager(runCtx, mgr, clientset, ejoembedded.Options{
		ProvisioningBudget: 15 * time.Second,
		NetworkPolicy:      cfg.NetworkPolicy,
		PreviewDomain:      cfg.PreviewDomain,
		// A loopback origin: browsers treat *.localhost as a secure context, so the preview cookie (Secure,
		// Partitioned, __Host-) holds over HTTP, and the person's browser needs no trust in the instance's CA.
		PreviewBase:       fmt.Sprintf("http://{host}:%d", previewHostPort),
		PlatformNamespace: cfg.PlatformNamespace,
		OIDCIssuer:        oidcURL,
		OIDCJWKSURL:       oidcURL + "/jwks.json",
		Logger:            logr.Discard(),
		// Read on each request: the kagent stack starts after the operators.
		Actors: kagentActorRoutes{emu: emu},
		// The gateway calls for the instance's application, whose namespace declares its app origin, tenant and
		// app (ADR-108 §3), not for the platform's namespace.
		Callers:       ejoembedded.StaticCallers(cfg.Namespace),
		StaticObjects: staticObjects,
	})
	if err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("setting up embedded Kamarkat operators: %w", err)
	}

	previewAppURL, previewAppPort, previewAppSrv, err := startHTTPDualBind(previewSurface.AppAPI, savedPorts.PreviewAppAPI, usedPorts, bindHost)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	usedPorts[previewAppPort] = true
	gw.PreviewAppAPI = previewSurface.AppAPI
	previewMux.Handle("/", previewSurface.Previews)
	emu.servers = append(emu.servers, previewAppSrv)

	standIns, err := StartStandIns(cfg, baseVC)
	if err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.StandIns = standIns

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
	if emu.Gitea != nil {
		emu.platformAddrs = append(emu.platformAddrs, hostPortFromURL(emu.Gitea.URL))
	}
	if emu.YouTube != nil {
		emu.platformAddrs = append(emu.platformAddrs, hostPortFromURL(emu.YouTube.APIURL), hostPortFromURL(emu.YouTube.EmbedURL))
	}
	if emu.OCIRegistry != nil {
		emu.platformAddrs = append(emu.platformAddrs, emu.OCIRegistry.Host())
	}
	if emu.NPMRegistry != nil {
		emu.platformAddrs = append(emu.platformAddrs, emu.NPMRegistry.Host())
	}
	for _, u := range emu.StandIns.URLs() {
		emu.platformAddrs = append(emu.platformAddrs, hostPortFromURL(u))
	}
	emu.reservedPorts = reservedPorts
	emu.appPorts = appPorts
	emu.callerGraph = callerGraph

	// Setup Custom #2 (Userspace Cilium Guard) & Custom #1 (Process Workload Runner) ONLY in envtest mode.
	// In substrate: k3s mode, kubelet/runsc runs Pods, Cilium enforces NetworkPolicy, and AppProcessSupervisor runs apps[].
	var guard *NetworkPolicyGuard
	var podRunner *PodRunner
	if isK3s {
		emu.Apps = NewAppProcessSupervisor(clientset, stateDir, pki.CACertPath, vaultURL, wsURL, nodeIP)
		if emu.NPMRegistry != nil {
			emu.Apps.NPMRegistryURL = emu.NPMRegistry.URL()
		}
	} else {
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
		guard = &NetworkPolicyGuard{
			Client:       directClient,
			Events:       events,
			AllowedAddrs: allowedAddrs,
			SidecarTargets: map[int]string{
				7070: hostPortFromURL(wsURL),
				7071: hostPortFromURL(wsURL),
			},
			ExtraFQDNs: cfg.AllowedEgressHosts,
		}
		podRunner = NewPodRunner(directClient, clientset, guard, events, stateDir, cfg.ImageMap, pki.CACertPath, vaultURL, wsURL)
		if emu.NPMRegistry != nil {
			podRunner.NPMRegistryURL = emu.NPMRegistry.URL()
		}
		if err := podRunner.SetupWithManager(mgr); err != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("setting up PodRunner: %w", err)
		}
		emu.NetGuard = guard
		emu.PodRunner = podRunner
	}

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
		an, aErr := StartAnalytics(runCtx, cfg, stateDir, emu.Postgres, restCfg, clientset, savedPorts.AnalyticsRegistry, usedPorts)
		if aErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting analytics (capabilities.analytics): %w", aErr)
		}
		emu.Analytics = an
		if regPort := urlPort("http://" + an.RegistryHost); regPort > 0 {
			usedPorts[regPort] = true
		}
		for _, a := range an.AllowedAddrs() {
			if guard != nil {
				guard.AllowAddr(a)
			}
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
	if emu.S3 != nil {
		ep.S3Region = emu.S3.Region
		ep.S3CredentialsFile = emu.S3.CredFilePath
	}
	if emu.OCIRegistry != nil {
		ep.OCIRegistry = emu.OCIRegistry.Host()
	}
	if emu.NPMRegistry != nil {
		ep.NPMRegistry = emu.NPMRegistry.URL()
	}
	if emu.GitHub != nil {
		ep.GitHubAPI = emu.GitHub.APIURL
		ep.GitHubWeb = emu.GitHub.WebURL
		ep.GitHubSourceHost = emu.GitHub.sourceHost
		ep.GitHubTokenFiles = emu.GitHub.TokenFiles()
	}
	if emu.Gitea != nil {
		ep.Gitea = emu.Gitea.URL
		ep.GiteaAdminFile = emu.Gitea.AdminFile
		ep.GiteaTokenFiles = emu.Gitea.TokenFiles(cfg.Gitea)
	}
	if emu.StandIns != nil {
		ep.StandIns = emu.StandIns.URLs()
	}
	if emu.YouTube != nil {
		ep.YouTubeAPI = emu.YouTube.APIURL
		ep.YouTubeEmbed = emu.YouTube.EmbedURL
		ep.YouTubeClientFiles = emu.YouTube.ClientFiles()
	}

	if err := SeedBaselineResources(runCtx, directClient, cfg, ep); err != nil {
		_ = emu.Stop()
		return nil, fmt.Errorf("seeding baseline resources: %w", err)
	}
	if emu.Gitea != nil {
		if err := emu.Gitea.Reconcile(ctx, cfg, clientset); err != nil {
			_ = emu.Stop()
			return nil, err
		}
	}
	// One git proxy for every repository host the instance runs (ADR-126 §1, §2).
	upstreams := map[string]gitproxy.Upstream{}
	if emu.GitHub != nil {
		if err := emu.GitHub.StartTokenRenewers(runCtx, clientset, cfg); err != nil {
			_ = emu.Stop()
			return nil, err
		}
		emu.GitHub.StartRepoTokenReconciler(runCtx, directClient, clientset)
		u, uErr := url.Parse(emu.GitHub.WebURL)
		if uErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("the GitHub stand-in's address %q: %w", emu.GitHub.WebURL, uErr)
		}
		upstreams[RepositoryHostGitHub] = gitproxy.Upstream{URL: u}
	}
	if emu.Gitea != nil {
		emu.Gitea.StartRepoTokenReconciler(runCtx, directClient, clientset)
		u, uErr := url.Parse(emu.Gitea.URL)
		if uErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("gitea's address %q: %w", emu.Gitea.URL, uErr)
		}
		caPool := x509.NewCertPool()
		caPool.AppendCertsFromPEM(pki.CACertPEM)
		upstreams[RepositoryHostGitea] = gitproxy.Upstream{URL: u, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: caPool, MinVersion: tls.VersionTLS12}}}
	}
	var gitProxy *gitproxy.Proxy
	if len(upstreams) > 0 {
		gitProxy = &gitproxy.Proxy{Upstreams: upstreams, K8s: directClient, Clientset: clientset}
		gpURL, gpPort, gpSrv, gpErr := startHTTPDualBind(gitProxy.Handler(), savedPorts.GitHubProxy, usedPorts, bindHost)
		if gpErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting the git proxy: %w", gpErr)
		}
		usedPorts[gpPort] = true
		emu.servers = append(emu.servers, gpSrv)
		ep.GitHubProxy = gpURL
		if hp := hostPortFromURL(gpURL); hp != "" {
			if guard != nil {
				guard.AllowAddr(hp)
			}
			emu.platformAddrs = append(emu.platformAddrs, hp)
		}
	}
	if err := emu.loadRetainedRuntimeState(runCtx); err != nil {
		_ = emu.Stop()
		return nil, err
	}
	emu.retainedStateLoaded = true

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

	if !isK3s {
		if err := deleteRetainedAppPods(runCtx, directClient, cfg.Namespace); err != nil {
			_ = emu.Stop()
			return nil, err
		}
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

	if isK3s {
		if err := publishK3sPlatformServices(runCtx, clientset, cfg, ep, nodeIP); err != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("publishing k3s platform endpoints: %w", err)
		}
		k3sRes, err := reconcileK3sKagentSecretsAndHelm(runCtx, kubeconfigPath, restCfg, clientset, cfg, emu.Postgres, emu.S3, emu.OCIRegistry, pki, ep, nodeIP, stateDir)
		if err != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("configuring k3s kagent secrets/helm: %w", err)
		}
		emu.Descriptor.Endpoints.KagentNamespace = cfg.Namespace
		if k3sRes != nil {
			emu.Descriptor.Endpoints.KagentAPI = k3sRes.APIURL
			emu.Descriptor.Endpoints.KagentGateway = k3sRes.GatewayURL
			emu.Descriptor.Endpoints.KagentCallerToken = k3sRes.CallerTokenFile
			emu.Descriptor.Endpoints.KagentActorIssuer = k3sRes.ActorIssuer
			emu.Descriptor.Endpoints.KagentActorJWKS = k3sRes.ActorJWKS
		}
		ep = emu.Descriptor.Endpoints
	} else if cfg.Capabilities.Kagent {
		kPrefs := savedPorts.KagentPorts
		if kPrefs.Controller == 0 {
			kPrefs.Controller = savedPorts.Kagent
		}
		kSup, kErr := StartKagent(runCtx, cfg, resolvedKagent, pki, emu.Postgres, emu.S3, emu.OCIRegistry, emu.NPMRegistry, events, clientset, directClient, restCfg, kubeconfigPath, stateDir, kPrefs, usedPorts)
		if kErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("starting kagent substrate stack (capabilities.kagent): %w", kErr)
		}
		emu.Kagent = kSup
		emu.Descriptor.Endpoints.KagentAPI = kSup.ControllerURL
		emu.Descriptor.Endpoints.KagentGateway = kSup.ControllerURL
		if kSup.AteAPIAddr != "" {
			emu.Descriptor.Endpoints.KagentAteapi = "https://" + kSup.AteAPIAddr
		}
		if kSup.RouterURL != "" {
			emu.Descriptor.Endpoints.KagentRouter = kSup.RouterURL
		}
		emu.Descriptor.Endpoints.KagentNamespace = kSup.Namespace
		emu.Descriptor.Endpoints.KagentCallerToken = kSup.CallerTokenFile
		emu.Descriptor.Endpoints.KagentActorIssuer = kSup.IdPIssuerURL
		emu.Descriptor.Endpoints.KagentActorJWKS = kSup.JWKSURL
		ep = emu.Descriptor.Endpoints
		for _, u := range []string{kSup.ControllerURL, kSup.ControlVirtualURL, kSup.IdPIssuerURL, kSup.RouterURL} {
			if hp := hostPortFromURL(u); hp != "" {
				if guard != nil {
					guard.AllowAddr(hp)
				}
				emu.platformAddrs = append(emu.platformAddrs, hp)
			}
		}
		if kSup.AteAPIAddr != "" {
			if guard != nil {
				guard.AllowAddr(kSup.AteAPIAddr)
			}
			emu.platformAddrs = append(emu.platformAddrs, kSup.AteAPIAddr)
		}
	}
	if gitProxy != nil && emu.Descriptor.Endpoints.KagentAPI != "" {
		gitProxy.Resolver = &gitproxy.KagentIdentityResolver{
			Endpoint: emu.Descriptor.Endpoints.KagentAPI,
			CAPEM:    pki.CACertPEM,
		}
	}
	// The git proxy verifies every caller's Actor token and asks the application's authorizer (ADR-126 §2).
	// Without capabilities.kagent or capabilities.openfga it has neither, and refuses every request.
	if gitProxy != nil && emu.Kagent != nil && emu.Kagent.IdPIssuerURL != "" {
		pool := x509.NewCertPool()
		pool.AppendCertsFromPEM(pki.CACertPEM)
		gitProxy.Actors = &gitproxy.JWKSActorVerifier{
			Issuer:   emu.Kagent.IdPIssuerURL,
			JWKSURL:  emu.Kagent.JWKSURL,
			Audience: GitProxyActorAudience,
			HTTP:     &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}},
		}
	}
	if gitProxy != nil && emu.OpenFGA != nil {
		tokenFile, tfErr := openFGATokenFile(stateDir, emu.OpenFGA.Token())
		if tfErr != nil {
			_ = emu.Stop()
			return nil, tfErr
		}
		gitProxy.Authorizer = &gitproxy.OpenFGAAuthorizer{URL: openfgaURL, TokenFile: tokenFile}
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
	if podRunner != nil {
		podRunner.SetImageMap(resolvedImageMap)
	}
	if emu.Kagent != nil {
		emu.Kagent.SetImageMap(resolvedImageMap)
	}

	for i, h := range cfg.AllowedEgressHosts {
		resH, rErr := vc.ResolveString(h)
		if rErr != nil {
			_ = emu.Stop()
			return nil, fmt.Errorf("allowedEgressHosts[%d]: %w", i, rErr)
		}
		if guard != nil {
			lh := strings.ToLower(strings.TrimSpace(resH))
			if strings.Contains(lh, ":") {
				guard.AllowAddr(lh)
			}
			guard.ExtraFQDNs = append(guard.ExtraFQDNs, resH)
		}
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

	if isK3s {
		if err := emu.Apps.StartApps(runCtx, cfg, vc, appPorts, ep, emu.Observability, emu.Analytics, emu.appModes); err != nil {
			_ = emu.Stop()
			return nil, err
		}
		_ = writeGuestInstanceDescriptor(stateDir, instanceID, cfg.Name)
	} else {
		if err := startDeclaredApps(runCtx, directClient, cfg, podRunner, guard, vc, appPorts, ep, emu.Observability, emu.Analytics, emu.appModes); err != nil {
			_ = emu.Stop()
			return nil, err
		}
	}

	if emu.Kagent != nil && emu.Kagent.bridge != nil {
		emu.Kagent.bridge.resumeGoldenWarmups()
	}

	emu.lifecycleMu.Lock()
	emu.refreshAppStatusesLocked()
	_ = savePersistedPorts(stateDir, persistedPorts{
		Control:           urlPort(ctrlURL),
		OIDC:              urlPort(oidcURL),
		Gateway:           urlPort(gwURL),
		PreviewAppAPI:     urlPort(previewAppURL),
		PreviewHost:       urlPort(previewHostURL),
		S3:                urlPort(s3URL),
		WorkspaceSync:     urlPort(wsURL),
		AgentVault:        urlPort(vaultURL),
		OTLP:              urlPort(otlpURL),
		Credits:           urlPort(creditsURL),
		Billing:           urlPort(billingURL),
		OpenFGA:           urlPort(openfgaURL),
		GitHubAPI:         urlPort(ep.GitHubAPI),
		GitHubWeb:         urlPort(ep.GitHubWeb),
		YouTubeAPI:        urlPort(ep.YouTubeAPI),
		YouTubeEmbed:      urlPort(ep.YouTubeEmbed),
		GitHubProxy:       urlPort(ep.GitHubProxy),
		Gitea:             urlPort(ep.Gitea),
		OCIRegistry:       urlPort("http://" + ep.OCIRegistry),
		NPMRegistry:       urlPort(ep.NPMRegistry),
		AnalyticsRegistry: urlPort(ep.AnalyticsSigning),
		Kagent:            urlPort(ep.KagentAPI),
		KagentPorts: func() KagentPortPrefs {
			if emu.Kagent != nil {
				return emu.Kagent.allocatedPorts
			}
			return KagentPortPrefs{}
		}(),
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
	if e.Apps != nil {
		e.Apps.StopAll()
	}
	if e.StandIns != nil {
		e.StandIns.Reset()
	}
	_ = e.persistRuntimeState(context.Background())
	if e.Kagent != nil {
		_ = e.Kagent.Stop()
	}
	e.Gitea.Stop()
	if e.S3 != nil {
		e.S3.Stop()
	}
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
	if e.StandIns != nil {
		_ = e.StandIns.Close()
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
	mux.HandleFunc("GET /__emu/logs/{ns}/{pod}", e.handlePodOrActorLogs)
	mux.HandleFunc("GET /__emu/logs/actors/{ns}/{name}", e.handleActorLogs)
	mux.HandleFunc("GET /__emu/actors/{ns}/{name}/logs", e.handleActorLogs)
	mux.HandleFunc("GET /__emu/actors", e.handleListActors)
	mux.HandleFunc("GET /__emu/logs/{name}", e.handleAppLogs)
	mux.HandleFunc("GET /__emu/apps/{name}/logs", e.handleAppLogs)
	if e.Observability != nil {
		mux.Handle("/__emu/observability/", e.Observability.InspectHandler())
	}
	if e.Analytics != nil {
		mux.Handle(AnalyticsControlPrefix, e.Analytics.ControlHandler())
	}
	mux.HandleFunc("POST /__emu/app-databases", e.handleAppDatabase)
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
	if e.YouTube != nil {
		mux.Handle(ytControlPath, e.YouTube.ControlHandler())
	}
	mux.HandleFunc("GET /__emu/standins", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"standIns": e.StandIns.List()})
	})
	mux.HandleFunc("GET /__emu/standins/{name}", func(w http.ResponseWriter, r *http.Request) {
		st, ok := e.StandIns.Snapshot(r.PathValue("name"))
		if !ok {
			http.Error(w, "stand-in not found", http.StatusNotFound)
			return
		}
		writeJSONResp(w, http.StatusOK, st)
	})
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
	mux.HandleFunc("POST /__emu/backup/export", e.handleBackupExport)
	mux.HandleFunc("POST "+backupStreamPath, e.handleBackupStream)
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
		AppPods: func() []string {
			if e.PodRunner != nil {
				return e.PodRunner.ActiveAppNames()
			}
			return e.Apps.ActiveAppNames()
		}(),
		ActiveProcs: func() int {
			if e.PodRunner != nil {
				return e.PodRunner.ActiveCount()
			}
			return e.Apps.ActiveCount()
		}(),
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
	if e.PodRunner != nil {
		e.PodRunner.StopAll()
	}
	if e.Apps != nil {
		e.Apps.StopAll()
	}
	if e.StandIns != nil {
		e.StandIns.Reset()
	}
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
