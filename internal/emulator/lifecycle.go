package emulator

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

var (
	errAppNotFound     = errors.New("app not declared")
	errSandboxNotFound = errors.New("sandbox not found")
	errConfigImmutable = errors.New("immutable emulator configuration change requires down/up")
)

// ApplyConfigResult reports the incremental changes applied to a running instance.
type ApplyConfigResult struct {
	Applied       bool         `json:"applied"`
	ConfigHash    string       `json:"configHash"`
	RestartedApps []string     `json:"restartedApps,omitempty"`
	AddedApps     []string     `json:"addedApps,omitempty"`
	RemovedApps   []string     `json:"removedApps,omitempty"`
	UnchangedApps []string     `json:"unchangedApps,omitempty"`
	Apps          AppPortTable `json:"apps,omitempty"`
}

// RecycleSandboxResult reports the outcome of recycling one session sandbox.
type RecycleSandboxResult struct {
	Recycled  bool   `json:"recycled"`
	Namespace string `json:"namespace"`
	Sandbox   string `json:"sandbox"`
	PodOnly   bool   `json:"podOnly"`
}

// RestartAppResult summarizes the outcome of restarting one managed app.
type RestartAppResult struct {
	Restarted bool           `json:"restarted"`
	App       string         `json:"app"`
	Mode      string         `json:"mode"`
	PID       int            `json:"pid"`
	Ports     map[string]int `json:"ports,omitempty"`
}

func (e *Emulator) varContextLocked() VarContext {
	appsByName := make(map[string]AppSpec, len(e.Config.Apps))
	for _, a := range e.Config.Apps {
		appsByName[a.Name] = a
	}
	return VarContext{
		RepoDir:     e.Config.RepoDir,
		Bindings:    EnvMap(e.Descriptor),
		AppPorts:    e.appPorts,
		Apps:        appsByName,
		Secrets:     e.Config.Secrets,
		CallerGraph: e.callerGraph,
	}
}

func (e *Emulator) findAppLocked(name string) (AppSpec, bool) {
	for _, a := range e.Config.Apps {
		if a.Name == name {
			return a, true
		}
	}
	return AppSpec{}, false
}

func (e *Emulator) effectiveAppModeLocked(app AppSpec) string {
	return effectiveAppMode(e.Config, app, e.appModes)
}

func (e *Emulator) refreshAppStatusesLocked() {
	vc := e.varContextLocked()
	modes := make(map[string]string, len(e.Config.Apps))
	statuses := make(map[string]AppStatusSummary, len(e.Config.Apps))
	for _, app := range e.Config.Apps {
		mode := e.effectiveAppModeLocked(app)
		modes[app.Name] = mode
		podName := "app-" + app.Name
		var pid int
		var logFile string
		if e.PodRunner != nil {
			pid = e.PodRunner.ProcPID(e.Config.Namespace, podName)
			logFile = e.PodRunner.LogFile(e.Config.Namespace, podName)
		} else if e.Apps != nil {
			pid = e.Apps.ProcPID(e.Config.Namespace, podName)
			logFile = e.Apps.LogFile(e.Config.Namespace, podName)
		}
		if logFile == "" && e.stateDir != "" {
			cand := AppLogFilePath(e.stateDir, app.Name)
			if _, err := os.Stat(cand); err == nil {
				logFile = cand
			}
		}
		var portsCopy map[string]int
		if pm := e.appPorts[app.Name]; len(pm) > 0 {
			portsCopy = make(map[string]int, len(pm))
			for k, v := range pm {
				portsCopy[k] = v
			}
		}
		summary := checkAppStaleness(e.Config, vc, app, mode)
		summary.Mode = mode
		summary.PID = pid
		summary.Ports = portsCopy
		summary.LogFile = logFile
		statuses[app.Name] = summary
	}
	e.Descriptor.Mode = e.Config.EffectiveMode()
	e.Descriptor.AppModes = modes
	e.Descriptor.AppStatuses = statuses
	if e.Postgres != nil && len(e.Postgres.DatabaseURLs) > 0 {
		e.Descriptor.Endpoints.Databases = e.Postgres.DatabaseURLs
	}
}

func (e *Emulator) liveDescriptor() InstanceDescriptor {
	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()
	e.refreshAppStatusesLocked()
	desc := e.Descriptor
	if len(e.Descriptor.AppModes) > 0 {
		m := make(map[string]string, len(e.Descriptor.AppModes))
		for k, v := range e.Descriptor.AppModes {
			m[k] = v
		}
		desc.AppModes = m
	}
	if len(e.Descriptor.AppStatuses) > 0 {
		s := make(map[string]AppStatusSummary, len(e.Descriptor.AppStatuses))
		for k, v := range e.Descriptor.AppStatuses {
			s[k] = v
		}
		desc.AppStatuses = s
	}
	return desc
}

// RestartApp stops and restarts a single declared consumer app while preserving
// its allocated ports, Service/Gateway routes, identity, other running apps, and
// all platform/database/GitHub/analytics state.
func (e *Emulator) RestartApp(ctx context.Context, name string) (RestartAppResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return RestartAppResult{}, fmt.Errorf("%w: app name is required", errAppNotFound)
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	app, ok := e.findAppLocked(name)
	if !ok {
		return RestartAppResult{}, fmt.Errorf("%w: %q is not declared in kamarkat-emu.yaml", errAppNotFound, name)
	}
	mode := e.effectiveAppModeLocked(app)
	res, err := e.restartAppWithModeLocked(ctx, app, mode)
	if err != nil {
		return RestartAppResult{}, err
	}
	e.refreshAppStatusesLocked()
	if e.persistDescriptor && e.Descriptor.Name != "" {
		_ = SaveDescriptor(e.Descriptor)
	}
	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "app_restart",
			Namespace: e.Config.Namespace,
			Pod:       "app-" + app.Name,
			Target:    app.Name,
			Message:   fmt.Sprintf("restarted app %s (mode=%s pid=%d)", app.Name, mode, res.PID),
		})
	}
	return res, nil
}

func (e *Emulator) restartAppWithModeLocked(ctx context.Context, app AppSpec, mode string) (RestartAppResult, error) {
	vc := e.varContextLocked()
	pm := e.appPorts[app.Name]

	target, _, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(e.Config, app, mode, vc, pm, e.Descriptor.Endpoints)
	if err != nil {
		return RestartAppResult{}, fmt.Errorf("resolving app %q launch spec: %w", app.Name, err)
	}
	podName := "app-" + app.Name
	if err := applyTelemetry(app, podName, &target, e.Observability); err != nil {
		return RestartAppResult{}, err
	}
	if e.Analytics != nil {
		if err := e.Analytics.ApplyToApp(app, podName, &target); err != nil {
			return RestartAppResult{}, err
		}
	}

	baseCtx := ctx
	if baseCtx == nil {
		baseCtx = e.runCtx
	}
	if e.PodRunner == nil {
		return RestartAppResult{}, fmt.Errorf("app hot-restart is not supported in substrate: k3s mode without VM restart")
	}
	pid, err := e.PodRunner.RestartAppPod(baseCtx, e.Config.Namespace, podName, target, primaryPort, localPorts, portEnvMap)
	if err != nil {
		return RestartAppResult{}, fmt.Errorf("restarting app %q: %w", app.Name, err)
	}
	if err := waitAppReady(baseCtx, e.Client, e.Config.Namespace, podName, app, pm, e.PodRunner); err != nil {
		return RestartAppResult{}, err
	}
	portsCopy := make(map[string]int, len(pm))
	for k, v := range pm {
		portsCopy[k] = v
	}
	return RestartAppResult{
		Restarted: true,
		App:       app.Name,
		Mode:      mode,
		PID:       pid,
		Ports:     portsCopy,
	}, nil
}

func (e *Emulator) handleRestartApp(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	res, err := e.RestartApp(r.Context(), name)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errAppNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

// RecycleSandbox stops one session sandbox (or only its pod when podOnly=true)
// without touching other sandboxes, running apps, or durable workspaces.
func (e *Emulator) RecycleSandbox(ctx context.Context, ns, name string, podOnly bool) (RecycleSandboxResult, error) {
	ns = strings.TrimSpace(ns)
	if ns == "" {
		ns = e.Config.Namespace
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return RecycleSandboxResult{}, fmt.Errorf("%w: sandbox name is required", errSandboxNotFound)
	}
	if ctx == nil {
		ctx = e.runCtx
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	var ej computev1alpha1.EphemeralJob
	resolvedName := name
	err := e.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: resolvedName}, &ej)
	if apierrors.IsNotFound(err) && !strings.HasPrefix(name, "sandbox-") {
		alt := "sandbox-" + name
		if altErr := e.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: alt}, &ej); altErr == nil {
			resolvedName = alt
			err = nil
		}
	}
	if err != nil {
		if apierrors.IsNotFound(err) {
			return RecycleSandboxResult{}, fmt.Errorf("%w: %s/%s", errSandboxNotFound, ns, name)
		}
		return RecycleSandboxResult{}, err
	}

	if podOnly {
		var pods corev1.PodList
		if err := e.Client.List(ctx, &pods, client.InNamespace(ns)); err != nil {
			return RecycleSandboxResult{}, err
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			if p.Labels["compute.nutgraf.in/ephemeraljob-name"] == resolvedName || isOwnedByEphemeralJob(p.OwnerReferences, resolvedName) {
				if e.PodRunner != nil {
					e.PodRunner.StopProcAndWait(ns+"/"+p.Name, 2*time.Second)
				}
				if dErr := e.Client.Delete(ctx, p); dErr != nil && !apierrors.IsNotFound(dErr) {
					return RecycleSandboxResult{}, dErr
				}
			}
		}
	} else {
		// Delete EphemeralJob first so ephemeraljob_controller stops spawning
		// replacement Pods before we reap existing dependent processes and objects.
		if err := e.Client.Delete(ctx, &ej, &client.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return RecycleSandboxResult{}, err
		}
		if e.PodRunner != nil {
			if err := e.PodRunner.cleanupEphemeralJobDependents(ctx, ns, resolvedName); err != nil {
				return RecycleSandboxResult{}, err
			}
		}
		// Wait briefly for the EphemeralJob and all dependent pods to disappear
		// from envtest so an immediate subsequent recreate does not race AlreadyExists
		// or pick up an orphaned pod.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			var cur computev1alpha1.EphemeralJob
			gErr := e.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: resolvedName}, &cur)
			if apierrors.IsNotFound(gErr) {
				var pods corev1.PodList
				_ = e.Client.List(ctx, &pods, client.InNamespace(ns))
				hasLeftoverPod := false
				for i := range pods.Items {
					p := &pods.Items[i]
					if p.Labels["compute.nutgraf.in/ephemeraljob-name"] == resolvedName || isOwnedByEphemeralJob(p.OwnerReferences, resolvedName) {
						hasLeftoverPod = true
						if e.PodRunner != nil {
							_ = e.PodRunner.cleanupEphemeralJobDependents(ctx, ns, resolvedName)
						}
						break
					}
				}
				if !hasLeftoverPod {
					break
				}
			} else if gErr == nil && !cur.DeletionTimestamp.IsZero() {
				if e.PodRunner != nil {
					_ = e.PodRunner.cleanupEphemeralJobDependents(ctx, ns, resolvedName)
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "sandbox_recycle",
			Namespace: ns,
			Target:    resolvedName,
			Message:   fmt.Sprintf("recycled sandbox %s/%s (podOnly=%v)", ns, resolvedName, podOnly),
		})
	}
	return RecycleSandboxResult{
		Recycled:  true,
		Namespace: ns,
		Sandbox:   resolvedName,
		PodOnly:   podOnly,
	}, nil
}

func (e *Emulator) handleRecycleSandbox(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.PathValue("ns"))
	if ns == "" {
		ns = strings.TrimSpace(r.URL.Query().Get("namespace"))
	}
	name := strings.TrimSpace(r.PathValue("name"))
	podOnly := strings.EqualFold(r.URL.Query().Get("podOnly"), "true") || r.URL.Query().Get("podOnly") == "1"
	res, err := e.RecycleSandbox(r.Context(), ns, name, podOnly)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errSandboxNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

func appTargetDigest(mode string, app AppSpec, target ImageTarget, primaryPort int, localPorts []int, portEnvs map[string]int) string {
	type payload struct {
		Mode        string            `json:"mode"`
		Identity    string            `json:"identity"`
		Service     string            `json:"service"`
		PrimaryPort int               `json:"primaryPort"`
		LocalPorts  []int             `json:"localPorts"`
		PortEnvs    map[string]int    `json:"portEnvs"`
		Ports       []AppPortSpec     `json:"ports"`
		Target      ImageTarget       `json:"target"`
		Readiness   *AppReadinessSpec `json:"readiness,omitempty"`
		Env         map[string]string `json:"env"`
	}
	raw, _ := json.Marshal(payload{
		Mode:        mode,
		Identity:    app.Identity,
		Service:     app.EffectiveServiceName(),
		PrimaryPort: primaryPort,
		LocalPorts:  localPorts,
		PortEnvs:    portEnvs,
		Ports:       app.Ports,
		Target:      target,
		Readiness:   app.Readiness,
		Env:         target.Env,
	})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func computeAppDigests(cfg Config, vc VarContext, appPorts AppPortTable, endpoints Endpoints, obs *ObservabilitySupervisor, an *AnalyticsSupervisor, appModes map[string]string) (map[string]string, error) {
	out := make(map[string]string, len(cfg.Apps))
	for _, app := range cfg.Apps {
		mode := effectiveAppMode(cfg, app, appModes)
		pm := appPorts[app.Name]
		target, _, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(cfg, app, mode, vc, pm, endpoints)
		if err != nil {
			return nil, fmt.Errorf("resolving app %q: %w", app.Name, err)
		}
		podName := "app-" + app.Name
		if err := applyTelemetry(app, podName, &target, obs); err != nil {
			return nil, err
		}
		if an != nil {
			if err := an.ApplyToApp(app, podName, &target); err != nil {
				return nil, err
			}
		}
		out[app.Name] = appTargetDigest(mode, app, target, primaryPort, localPorts, portEnvMap)
	}
	return out, nil
}

func capabilitiesEqual(a, b Config) bool {
	pgEnabled := func(c Config) bool {
		if c.Capabilities.Postgres != nil {
			return *c.Capabilities.Postgres
		}
		return len(c.Databases) > 0
	}
	return a.Capabilities.Credits == b.Capabilities.Credits &&
		a.Capabilities.Billing == b.Capabilities.Billing &&
		a.Capabilities.OpenFGA == b.Capabilities.OpenFGA &&
		a.Capabilities.Observability == b.Capabilities.Observability &&
		a.Capabilities.PlatformMCP == b.Capabilities.PlatformMCP &&
		pgEnabled(a) == pgEnabled(b) &&
		a.Capabilities.Lakehouse == b.Capabilities.Lakehouse &&
		a.Capabilities.GitHub == b.Capabilities.GitHub &&
		a.Capabilities.Gitea == b.Capabilities.Gitea &&
		a.Capabilities.Analytics == b.Capabilities.Analytics
}

// ApplyConfig reconciles a modified Config into a running Emulator without losing
// database, GitHub stand-in, analytics, S3, or sandbox workspace state, restarting
// only apps whose compiled target/env actually changed.
func (e *Emulator) ApplyConfig(ctx context.Context, newCfg Config) (ApplyConfigResult, error) {
	if strings.TrimSpace(newCfg.RepoDir) == "" {
		newCfg.RepoDir = e.Config.RepoDir
	}
	if err := ValidateConfig(newCfg); err != nil {
		return ApplyConfigResult{}, fmt.Errorf("invalid emulator config: %w", err)
	}
	if ctx == nil {
		ctx = e.runCtx
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	oldCfg := e.Config
	// Reject immutable structural changes upfront with 409 Conflict.
	if newCfg.Namespace != oldCfg.Namespace {
		return ApplyConfigResult{}, fmt.Errorf("%w: namespace changed (%q -> %q)", errConfigImmutable, oldCfg.Namespace, newCfg.Namespace)
	}
	if newCfg.TenantID != oldCfg.TenantID {
		return ApplyConfigResult{}, fmt.Errorf("%w: tenantId changed (%q -> %q)", errConfigImmutable, oldCfg.TenantID, newCfg.TenantID)
	}
	if newCfg.AppID != oldCfg.AppID {
		return ApplyConfigResult{}, fmt.Errorf("%w: appId changed (%q -> %q)", errConfigImmutable, oldCfg.AppID, newCfg.AppID)
	}
	if newCfg.PlatformNamespace != oldCfg.PlatformNamespace {
		return ApplyConfigResult{}, fmt.Errorf("%w: platformNamespace changed (%q -> %q)", errConfigImmutable, oldCfg.PlatformNamespace, newCfg.PlatformNamespace)
	}
	if !capabilitiesEqual(oldCfg, newCfg) {
		return ApplyConfigResult{}, fmt.Errorf("%w: capabilities toggles cannot change in-place", errConfigImmutable)
	}
	if strings.TrimSpace(newCfg.PostgresURL) != strings.TrimSpace(oldCfg.PostgresURL) {
		return ApplyConfigResult{}, fmt.Errorf("%w: postgresUrl cannot change in-place", errConfigImmutable)
	}
	newDBSet := make(map[string]bool, len(newCfg.Databases))
	newDBKeys := make([]string, 0, len(newCfg.Databases))
	for _, d := range newCfg.Databases {
		newDBSet[d.Key] = true
		newDBKeys = append(newDBKeys, d.Key)
	}
	for _, oldDB := range oldCfg.Databases {
		if !newDBSet[oldDB.Key] {
			return ApplyConfigResult{}, fmt.Errorf("%w: removing database %q is not permitted on live apply", errConfigImmutable, oldDB.Key)
		}
	}

	rawHash := newCfg.CanonicalHash()

	oldVC := e.varContextLocked()
	oldDigests, err := computeAppDigests(oldCfg, oldVC, e.appPorts, e.Descriptor.Endpoints, e.Observability, e.Analytics, e.appModes)
	if err != nil {
		return ApplyConfigResult{}, fmt.Errorf("computing baseline app targets: %w", err)
	}

	// Provision any newly added logical databases on the live Postgres instance.
	if e.Postgres != nil && len(newDBKeys) > 0 {
		if err := e.Postgres.EnsureDatabases(ctx, newCfg.TenantID, newCfg.AppID, newDBKeys); err != nil {
			return ApplyConfigResult{}, err
		}
	}

	newAppPorts, err := allocateAppPortsPreserving(newCfg.Apps, e.reservedPorts, e.appPorts)
	if err != nil {
		return ApplyConfigResult{}, err
	}
	newCallerGraph := BuildCallerGraph(newCfg)
	if err := validateBackendDependencies(newCfg, func() map[string]AppSpec {
		m := make(map[string]AppSpec, len(newCfg.Apps))
		for _, a := range newCfg.Apps {
			m[a.Name] = a
		}
		return m
	}()); err != nil {
		return ApplyConfigResult{}, err
	}

	appsByName := make(map[string]AppSpec, len(newCfg.Apps))
	for _, a := range newCfg.Apps {
		appsByName[a.Name] = a
	}

	newEndpoints := e.Descriptor.Endpoints
	if e.Postgres != nil && len(e.Postgres.DatabaseURLs) > 0 {
		newEndpoints.Databases = e.Postgres.DatabaseURLs
	}
	if e.GitHub != nil {
		newEndpoints.GitHubTokenFiles = e.GitHub.DeclaredTokenFiles(newCfg)
	} else {
		newEndpoints.GitHubTokenFiles = nil
	}
	if e.Gitea != nil {
		newEndpoints.GiteaTokenFiles = e.Gitea.TokenFiles(newCfg.Gitea)
	}
	if e.StandIns != nil {
		newEndpoints.StandIns = e.StandIns.URLs()
	}

	appIdentityDescs, callerDescs := newCallerGraph.Descriptors(newCfg)
	newDesc := e.Descriptor
	newDesc.Mode = newCfg.EffectiveMode()
	newDesc.ConfigHash = rawHash
	newDesc.IDTokenAudience = newCfg.EffectiveAudience()
	newDesc.Endpoints = newEndpoints
	newDesc.Apps = newAppPorts
	newDesc.AppIdentities = appIdentityDescs
	newDesc.Callers = callerDescs

	newVC := VarContext{
		RepoDir:     newCfg.RepoDir,
		Bindings:    EnvMap(newDesc),
		AppPorts:    newAppPorts,
		Apps:        appsByName,
		Secrets:     newCfg.Secrets,
		CallerGraph: newCallerGraph,
	}
	resolvedOrigin, err := newVC.ResolveString(newCfg.AppOrigin)
	if err != nil {
		return ApplyConfigResult{}, fmt.Errorf("resolving appOrigin: %w", err)
	}
	newCfg.AppOrigin = resolvedOrigin

	resolvedImageMap, err := resolveImageMapVars(newCfg.ImageMap, newVC)
	if err != nil {
		return ApplyConfigResult{}, fmt.Errorf("resolving imageMap variables: %w", err)
	}
	newCfg.ImageMap = resolvedImageMap

	resolvedHooks, err := resolveWebhookSources(newCfg.Webhooks, newVC)
	if err != nil {
		return ApplyConfigResult{}, err
	}
	compiledRoutes, err := buildCompiledRoutes(newCfg, newAppPorts)
	if err != nil {
		return ApplyConfigResult{}, err
	}

	allowedAddrs := append([]string{}, e.platformAddrs...)
	var extraFQDNs []string
	for i, h := range newCfg.AllowedEgressHosts {
		resH, rErr := newVC.ResolveString(h)
		if rErr != nil {
			return ApplyConfigResult{}, fmt.Errorf("allowedEgressHosts[%d]: %w", i, rErr)
		}
		lh := strings.ToLower(strings.TrimSpace(resH))
		if strings.Contains(lh, ":") {
			allowedAddrs = append(allowedAddrs, lh)
		}
		extraFQDNs = append(extraFQDNs, resH)
	}
	var deniedPorts []int
	for _, app := range newCfg.Apps {
		pm := newAppPorts[app.Name]
		for _, p := range app.Ports {
			hostPort := pm[p.Name]
			if p.Internal {
				deniedPorts = append(deniedPorts, hostPort)
				if p.ContainerPort > 0 {
					deniedPorts = append(deniedPorts, p.ContainerPort)
				}
			} else {
				allowedAddrs = append(allowedAddrs, fmt.Sprintf("127.0.0.1:%d", hostPort))
			}
		}
	}

	oldAppsByName := make(map[string]AppSpec, len(oldCfg.Apps))
	for _, a := range oldCfg.Apps {
		oldAppsByName[a.Name] = a
	}
	nextModes := make(map[string]string, len(newCfg.Apps))
	for _, app := range newCfg.Apps {
		mode := app.EffectiveMode(newCfg.EffectiveMode())
		if oldApp, existed := oldAppsByName[app.Name]; existed && oldCfg.EffectiveMode() == newCfg.EffectiveMode() && oldApp.Mode == app.Mode {
			if curMode, ok := e.appModes[app.Name]; ok && curMode != "" {
				mode = curMode
			}
		}
		nextModes[app.Name] = mode
	}

	newDigests, err := computeAppDigests(newCfg, newVC, newAppPorts, newEndpoints, e.Observability, e.Analytics, nextModes)
	if err != nil {
		return ApplyConfigResult{}, err
	}

	// Commit control-plane updates in-place (OIDC callers, Gateway routes, Secrets, Webhooks, GitHub, ImageMap, NetGuard).
	if e.OIDC != nil {
		e.OIDC.ConfigureCallers(newCfg.TenantID, newCallerGraph)
	}
	if e.Gateway != nil {
		e.Gateway.IDTokenAudience = newCfg.EffectiveAudience()
		if err := e.Gateway.SetRoutes(compiledRoutes); err != nil {
			return ApplyConfigResult{}, err
		}
	}
	e.Webhooks = resolvedHooks
	if e.GitHub != nil {
		if err := e.GitHub.ApplyConfig(newCfg, newVC, newEndpoints.Gateway, resolvedHooks); err != nil {
			return ApplyConfigResult{}, err
		}
		if err := e.GitHub.StartTokenRenewers(e.runCtx, e.Clientset, newCfg); err != nil {
			return ApplyConfigResult{}, err
		}
		newEndpoints.GitHubTokenFiles = e.GitHub.TokenFiles()
		newDesc.Endpoints.GitHubTokenFiles = newEndpoints.GitHubTokenFiles
	}
	if e.Gitea != nil {
		if err := e.Gitea.Reconcile(ctx, newCfg, e.Clientset); err != nil {
			return ApplyConfigResult{}, err
		}
	}
	if e.StandIns != nil {
		if err := e.StandIns.ApplyConfig(newCfg, newVC); err != nil {
			return ApplyConfigResult{}, err
		}
		newEndpoints.StandIns = e.StandIns.URLs()
		newDesc.Endpoints.StandIns = newEndpoints.StandIns
		for _, u := range newEndpoints.StandIns {
			allowedAddrs = append(allowedAddrs, hostPortFromURL(u))
		}
	}
	for secName, kv := range newCfg.Secrets {
		if err := upsertSecret(ctx, e.Client, newCfg.Namespace, secName, kv); err != nil {
			return ApplyConfigResult{}, err
		}
	}
	e.PodRunner.SetImageMap(resolvedImageMap)
	if e.Kagent != nil {
		e.Kagent.SetImageMap(resolvedImageMap)
	}
	if e.NetGuard != nil {
		e.NetGuard.SetDynamicRules(allowedAddrs, deniedPorts, extraFQDNs)
	}

	// Remove apps no longer declared.
	var removedApps []string
	for _, oldApp := range oldCfg.Apps {
		if _, exists := appsByName[oldApp.Name]; !exists {
			if err := e.PodRunner.RemoveAppPod(ctx, newCfg.Namespace, oldApp.Name, oldApp.EffectiveServiceName()); err != nil {
				return ApplyConfigResult{}, fmt.Errorf("removing app %q: %w", oldApp.Name, err)
			}
			removedApps = append(removedApps, oldApp.Name)
		}
	}
	sort.Strings(removedApps)

	// Re-register active Service endpoints before launching/restarting apps.
	for _, app := range newCfg.Apps {
		registerAppEndpoints(newCfg.Namespace, app, newAppPorts[app.Name], e.PodRunner, e.NetGuard)
	}

	ordered, err := TopologicalAppOrder(newCfg.Apps)
	if err != nil {
		return ApplyConfigResult{}, err
	}
	var restartedApps, addedApps, unchangedApps []string
	for _, app := range ordered {
		appMode := nextModes[app.Name]
		oldDigest, existed := oldDigests[app.Name]
		if !existed {
			if err := launchSingleDeclaredApp(ctx, e.Client, newCfg, app, appMode, newVC, newAppPorts[app.Name], newEndpoints, e.PodRunner, e.Observability, e.Analytics); err != nil {
				return ApplyConfigResult{}, err
			}
			addedApps = append(addedApps, app.Name)
			continue
		}
		if oldDigest == newDigests[app.Name] {
			unchangedApps = append(unchangedApps, app.Name)
			continue
		}
		pm := newAppPorts[app.Name]
		if len(app.Ports) > 0 {
			if err := upsertAppService(ctx, e.Client, newCfg.Namespace, app, pm, map[string]string{
				"app.kubernetes.io/name": app.Name,
				"kakt.io/managed-app":    "true",
			}); err != nil {
				return ApplyConfigResult{}, err
			}
		}
		target, _, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(newCfg, app, appMode, newVC, pm, newEndpoints)
		if err != nil {
			return ApplyConfigResult{}, err
		}
		podName := "app-" + app.Name
		if err := applyTelemetry(app, podName, &target, e.Observability); err != nil {
			return ApplyConfigResult{}, err
		}
		if e.Analytics != nil {
			if err := e.Analytics.ApplyToApp(app, podName, &target); err != nil {
				return ApplyConfigResult{}, err
			}
		}
		if _, err := e.PodRunner.RestartAppPod(ctx, newCfg.Namespace, podName, target, primaryPort, localPorts, portEnvMap); err != nil {
			return ApplyConfigResult{}, fmt.Errorf("restarting app %q: %w", app.Name, err)
		}
		if err := waitAppReady(ctx, e.Client, newCfg.Namespace, podName, app, pm, e.PodRunner); err != nil {
			return ApplyConfigResult{}, err
		}
		restartedApps = append(restartedApps, app.Name)
	}

	e.Config = newCfg
	e.baseConfigHash = rawHash
	e.appPorts = newAppPorts
	e.appModes = nextModes
	e.callerGraph = newCallerGraph
	e.Descriptor = newDesc
	e.refreshAppStatusesLocked()
	_ = savePersistedModes(e.stateDir, persistedModes{
		ConfigHash:     newCfg.CanonicalHash(),
		BaseConfigHash: e.baseConfigHash,
		Apps:           nextModes,
	})
	if e.persistDescriptor && e.Descriptor.Name != "" {
		if err := SaveDescriptor(e.Descriptor); err != nil {
			return ApplyConfigResult{}, fmt.Errorf("updating instance descriptor: %w", err)
		}
	}
	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "config_apply",
			Namespace: newCfg.Namespace,
			Message:   fmt.Sprintf("applied config hash=%s restarted=%v added=%v removed=%v", rawHash, restartedApps, addedApps, removedApps),
		})
	}
	return ApplyConfigResult{
		Applied:       true,
		ConfigHash:    rawHash,
		RestartedApps: restartedApps,
		AddedApps:     addedApps,
		RemovedApps:   removedApps,
		UnchangedApps: unchangedApps,
		Apps:          newAppPorts,
	}, nil
}

func (e *Emulator) handleApplyConfig(w http.ResponseWriter, r *http.Request) {
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	trimmed := bytes.TrimSpace(bodyBytes)

	var cfg Config
	var pathReq struct {
		ConfigPath string `json:"configPath"`
	}
	if len(trimmed) == 0 {
		if strings.TrimSpace(e.Descriptor.ConfigFile) == "" {
			http.Error(w, "request body or running descriptor configFile is required", http.StatusBadRequest)
			return
		}
		loaded, lErr := LoadConfig(e.Descriptor.ConfigFile)
		if lErr != nil {
			http.Error(w, lErr.Error(), http.StatusBadRequest)
			return
		}
		cfg = loaded
	} else if err := json.Unmarshal(trimmed, &pathReq); err == nil && strings.TrimSpace(pathReq.ConfigPath) != "" {
		loaded, lErr := LoadConfig(pathReq.ConfigPath)
		if lErr != nil {
			http.Error(w, lErr.Error(), http.StatusBadRequest)
			return
		}
		cfg = loaded
	} else if err := yaml.Unmarshal(trimmed, &cfg); err != nil {
		http.Error(w, fmt.Sprintf("invalid config payload: %v", err), http.StatusBadRequest)
		return
	}

	res, err := e.ApplyConfig(r.Context(), cfg)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errConfigImmutable) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

// SetAppMode moves one declared app between "release" and "source" in-place
// without restarting any other app, changing ports, or losing state.
func (e *Emulator) SetAppMode(ctx context.Context, name, rawMode string) (RestartAppResult, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return RestartAppResult{}, fmt.Errorf("%w: app name is required", errAppNotFound)
	}
	mode := strings.ToLower(strings.TrimSpace(rawMode))
	if mode != ModeRelease && mode != ModeSource {
		return RestartAppResult{}, fmt.Errorf("invalid mode %q: expected %q or %q", rawMode, ModeRelease, ModeSource)
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	app, ok := e.findAppLocked(name)
	if !ok {
		return RestartAppResult{}, fmt.Errorf("%w: %q is not declared in kamarkat-emu.yaml", errAppNotFound, name)
	}
	res, err := e.restartAppWithModeLocked(ctx, app, mode)
	if err != nil {
		return RestartAppResult{}, err
	}
	if e.appModes == nil {
		e.appModes = map[string]string{}
	}
	e.appModes[app.Name] = mode
	e.refreshAppStatusesLocked()
	_ = savePersistedModes(e.stateDir, persistedModes{
		ConfigHash:     e.Config.CanonicalHash(),
		BaseConfigHash: e.baseConfigHash,
		Apps:           e.appModes,
	})
	if e.persistDescriptor && e.Descriptor.Name != "" {
		_ = SaveDescriptor(e.Descriptor)
	}
	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "app_mode",
			Namespace: e.Config.Namespace,
			Pod:       "app-" + app.Name,
			Target:    app.Name,
			Message:   fmt.Sprintf("switched app %s to mode=%s (pid=%d)", app.Name, mode, res.PID),
		})
	}
	return res, nil
}

// InstanceModeResult summarizes the result of switching the whole instance
// between "release" and "source" without shutting down platform services.
type InstanceModeResult struct {
	Mode          string                      `json:"mode"`
	SwitchedApps  []string                    `json:"switchedApps,omitempty"`
	UnchangedApps []string                    `json:"unchangedApps,omitempty"`
	AppModes      map[string]string           `json:"appModes,omitempty"`
	AppStatuses   map[string]AppStatusSummary `json:"appStatuses,omitempty"`
}

// SetInstanceMode switches all declared apps (and the instance default mode) to
// "release" or "source" without stopping platform services, Postgres, GitHub,
// analytics, or changing any ports.
func (e *Emulator) SetInstanceMode(ctx context.Context, rawMode string) (InstanceModeResult, error) {
	mode := strings.ToLower(strings.TrimSpace(rawMode))
	if mode != ModeRelease && mode != ModeSource {
		return InstanceModeResult{}, fmt.Errorf("invalid mode %q: expected %q or %q", rawMode, ModeRelease, ModeSource)
	}

	e.lifecycleMu.Lock()
	defer e.lifecycleMu.Unlock()

	ordered, err := TopologicalAppOrder(e.Config.Apps)
	if err != nil {
		return InstanceModeResult{}, err
	}
	// Pre-validate every app can launch in target mode before stopping anything.
	vc := e.varContextLocked()
	for _, app := range ordered {
		if _, _, _, _, _, rErr := resolveAppLaunchSpec(e.Config, app, mode, vc, e.appPorts[app.Name], e.Descriptor.Endpoints); rErr != nil {
			return InstanceModeResult{}, fmt.Errorf("cannot switch app %q to mode %q: %w", app.Name, mode, rErr)
		}
	}

	if e.appModes == nil {
		e.appModes = map[string]string{}
	}
	var switched, unchanged []string
	for _, app := range ordered {
		cur := e.effectiveAppModeLocked(app)
		if cur == mode {
			e.appModes[app.Name] = mode
			unchanged = append(unchanged, app.Name)
			continue
		}
		if _, rErr := e.restartAppWithModeLocked(ctx, app, mode); rErr != nil {
			return InstanceModeResult{}, rErr
		}
		e.appModes[app.Name] = mode
		switched = append(switched, app.Name)
	}
	e.Config.Mode = mode
	e.refreshAppStatusesLocked()
	_ = savePersistedModes(e.stateDir, persistedModes{
		ConfigHash:     e.Config.CanonicalHash(),
		BaseConfigHash: e.baseConfigHash,
		Apps:           e.appModes,
	})
	if e.persistDescriptor && e.Descriptor.Name != "" {
		_ = SaveDescriptor(e.Descriptor)
	}
	if e.Events != nil {
		e.Events.Record(EventRecord{
			Kind:      "instance_mode",
			Namespace: e.Config.Namespace,
			Message:   fmt.Sprintf("switched instance mode=%s switched=%v unchanged=%v", mode, switched, unchanged),
		})
	}
	return InstanceModeResult{
		Mode:          mode,
		SwitchedApps:  switched,
		UnchangedApps: unchanged,
		AppModes:      e.Descriptor.AppModes,
		AppStatuses:   e.Descriptor.AppStatuses,
	}, nil
}

func (e *Emulator) handleSetAppMode(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if mode == "" {
		var req struct {
			Mode string `json:"mode"`
		}
		if body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10)); err == nil && len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &req)
			mode = strings.TrimSpace(req.Mode)
		}
	}
	res, err := e.SetAppMode(r.Context(), name, mode)
	if err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errAppNotFound) {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

func (e *Emulator) handleSetInstanceMode(w http.ResponseWriter, r *http.Request) {
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if mode == "" {
		var req struct {
			Mode string `json:"mode"`
		}
		if body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10)); err == nil && len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &req)
			mode = strings.TrimSpace(req.Mode)
		}
	}
	res, err := e.SetInstanceMode(r.Context(), mode)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSONResp(w, http.StatusOK, res)
}

func (e *Emulator) handleURLs(w http.ResponseWriter, _ *http.Request) {
	desc := e.liveDescriptor()
	appURLs := make(map[string]map[string]string, len(desc.Apps))
	for appName, ports := range desc.Apps {
		urls := make(map[string]string, len(ports))
		for portName, p := range ports {
			if p > 0 {
				urls[portName] = fmt.Sprintf("http://127.0.0.1:%d", p)
			}
		}
		if len(urls) > 0 {
			appURLs[appName] = urls
		}
	}
	writeJSONResp(w, http.StatusOK, map[string]any{
		"name":      desc.Name,
		"mode":      desc.Mode,
		"endpoints": desc.Endpoints,
		"apps":      desc.Apps,
		"appUrls":   appURLs,
		"appModes":  desc.AppModes,
	})
}

func parseTailQuery(r *http.Request) int {
	tailLines := 200
	if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" {
		if strings.EqualFold(rawTail, "all") {
			return 0
		}
		if n, err := strconv.Atoi(rawTail); err == nil {
			return n
		}
	}
	return tailLines
}

func (e *Emulator) handlePodOrActorLogs(w http.ResponseWriter, r *http.Request) {
	ns := strings.TrimSpace(r.PathValue("ns"))
	pod := strings.TrimSpace(r.PathValue("pod"))
	if e.PodRunner != nil {
		if out := e.PodRunner.Logs(ns, pod); out != "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if lp := e.PodRunner.LogFile(ns, pod); lp != "" {
				w.Header().Set("X-Kakt-Log-File", lp)
			}
			_, _ = w.Write([]byte(out))
			return
		}
	} else if e.Apps != nil {
		if out := e.Apps.Logs(ns, pod); out != "" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if lp := e.Apps.LogFile(ns, pod); lp != "" {
				w.Header().Set("X-Kakt-Log-File", lp)
			}
			_, _ = w.Write([]byte(out))
			return
		}
	}
	if e.Kagent != nil {
		if lp := e.Kagent.ActorLogFile(ns, pod); lp != "" || e.Kagent.ActorLogs(ns, pod) != "" {
			serveLogStream(w, r, lp, parseTailQuery(r),
				func() string { return e.Kagent.ActorLogs(ns, pod) },
				func(tail int) string { return e.Kagent.TailActorLogs(ns, pod, tail) },
			)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if e.PodRunner != nil {
		if lp := e.PodRunner.LogFile(ns, pod); lp != "" {
			w.Header().Set("X-Kakt-Log-File", lp)
		}
		_, _ = w.Write([]byte(e.PodRunner.Logs(ns, pod)))
	}
}

func (e *Emulator) handleActorLogs(w http.ResponseWriter, r *http.Request) {
	if e.Kagent == nil {
		http.Error(w, "capabilities.kagent is not enabled", http.StatusNotFound)
		return
	}
	ns := strings.TrimSpace(r.PathValue("ns"))
	name := strings.TrimSpace(r.PathValue("name"))
	logPath := e.Kagent.ActorLogFile(ns, name)
	if logPath == "" && e.Kagent.ActorLogs(ns, name) == "" {
		http.Error(w, fmt.Sprintf("no logs found for actor %s/%s", ns, name), http.StatusNotFound)
		return
	}
	serveLogStream(w, r, logPath, parseTailQuery(r),
		func() string { return e.Kagent.ActorLogs(ns, name) },
		func(tail int) string { return e.Kagent.TailActorLogs(ns, name, tail) },
	)
}

func (e *Emulator) handleListActors(w http.ResponseWriter, _ *http.Request) {
	if e.Kagent == nil {
		writeJSONResp(w, http.StatusOK, map[string]any{"actors": []ActorSummary{}})
		return
	}
	writeJSONResp(w, http.StatusOK, map[string]any{"actors": e.Kagent.ListActorSummaries()})
}

func (e *Emulator) handleAppLogs(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	e.lifecycleMu.Lock()
	_, ok := e.findAppLocked(name)
	ns := e.Config.Namespace
	stateDir := e.stateDir
	e.lifecycleMu.Unlock()
	if !ok {
		http.Error(w, fmt.Sprintf("%s: %q is not declared in kamarkat-emu.yaml", errAppNotFound, name), http.StatusNotFound)
		return
	}

	podName := "app-" + name
	logPath := ""
	if e.PodRunner != nil {
		logPath = e.PodRunner.LogFile(ns, podName)
	} else if e.Apps != nil {
		logPath = e.Apps.LogFile(ns, podName)
	}
	if logPath == "" && stateDir != "" {
		logPath = AppLogFilePath(stateDir, name)
	}

	serveLogStream(w, r, logPath, parseTailQuery(r),
		func() string {
			if e.PodRunner != nil {
				return e.PodRunner.Logs(ns, podName)
			}
			return e.Apps.Logs(ns, podName)
		},
		func(tail int) string {
			if e.PodRunner != nil {
				return e.PodRunner.TailLogs(ns, podName, logPath, tail)
			}
			b, err := os.ReadFile(logPath)
			if err != nil {
				return ""
			}
			lines := strings.Split(string(b), "\n")
			if tail > 0 && len(lines) > tail {
				lines = lines[len(lines)-tail:]
			}
			return strings.Join(lines, "\n")
		},
	)
}

func serveLogStream(
	w http.ResponseWriter,
	r *http.Request,
	logPath string,
	tailLines int,
	readInMem func() string,
	readTail func(int) string,
) {
	follow := strings.EqualFold(r.URL.Query().Get("follow"), "true") || r.URL.Query().Get("follow") == "1"

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if logPath != "" {
		w.Header().Set("X-Kakt-Log-File", logPath)
	}
	initial := readTail(tailLines)
	_, _ = w.Write([]byte(initial))
	if !follow {
		return
	}
	flusher, canFlush := w.(http.Flusher)
	if canFlush {
		flusher.Flush()
	}

	var fileOffset int64
	if logPath != "" {
		if st, err := os.Stat(logPath); err == nil {
			fileOffset = st.Size()
		}
	}
	inMemOffset := len(readInMem())

	ticker := time.NewTicker(120 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			var chunk []byte
			if logPath != "" {
				if st, err := os.Stat(logPath); err == nil && st.Size() > fileOffset {
					if f, err := os.Open(logPath); err == nil {
						if _, err := f.Seek(fileOffset, io.SeekStart); err == nil {
							chunk, _ = io.ReadAll(f)
							fileOffset += int64(len(chunk))
						}
						_ = f.Close()
					}
				}
			}
			if len(chunk) == 0 && logPath == "" {
				cur := readInMem()
				if len(cur) > inMemOffset {
					chunk = []byte(cur[inMemOffset:])
					inMemOffset = len(cur)
				}
			}
			if len(chunk) > 0 {
				if _, wErr := w.Write(chunk); wErr != nil {
					return
				}
				if canFlush {
					flusher.Flush()
				}
			}
		}
	}
}

var sourceSkipDirs = map[string]bool{
	".git":         true,
	".emu":         true,
	".next":        true,
	".turbo":       true,
	".venv":        true,
	"__pycache__":  true,
	"build":        true,
	"coverage":     true,
	"dist":         true,
	"node_modules": true,
	"out":          true,
	"target":       true,
	"tmp":          true,
}

func checkAppStaleness(cfg Config, vc VarContext, app AppSpec, mode string) AppStatusSummary {
	summary := AppStatusSummary{Mode: mode}
	if mode != ModeRelease {
		return summary
	}

	target, _ := cfg.ImageMap[app.Artifact.Release]
	artifactPaths := resolveConfiguredPaths(app.Artifact.ArtifactPaths, vc, target.Workdir, cfg.RepoDir)
	if len(artifactPaths) == 0 {
		artifactPaths = inferArtifactPaths(target, vc)
	}
	if len(artifactPaths) == 0 {
		return summary
	}

	artifactSet := make(map[string]bool, len(artifactPaths))
	var newestArtifact time.Time
	var artifactDisplay string
	for _, ap := range artifactPaths {
		abs, _ := filepath.Abs(ap)
		artifactSet[abs] = true
		mt, _, found := newestFileInPath(abs, nil)
		if found && mt.After(newestArtifact) {
			newestArtifact = mt
			artifactDisplay = displayPath(cfg.RepoDir, abs)
		}
	}
	if !newestArtifact.IsZero() {
		summary.ArtifactPath = artifactDisplay
		summary.ArtifactMtime = newestArtifact.UTC().Format(time.RFC3339)
	}
	if newestArtifact.IsZero() {
		return summary
	}

	sourcePaths := resolveConfiguredPaths(app.Artifact.SourcePaths, vc, target.Workdir, cfg.RepoDir)
	if len(sourcePaths) == 0 {
		sourcePaths = inferSourcePaths(app, target, vc)
	}
	if len(sourcePaths) == 0 {
		return summary
	}

	var newestSource time.Time
	var newestSourcePath string
	for _, sp := range sourcePaths {
		abs, _ := filepath.Abs(sp)
		mt, fp, found := newestFileInPath(abs, artifactSet)
		if found && mt.After(newestSource) {
			newestSource = mt
			newestSourcePath = fp
		}
	}
	if newestSource.IsZero() {
		return summary
	}

	summary.LatestSourceMtime = newestSource.UTC().Format(time.RFC3339)
	// Require >1ms margin so filesystem writes stamped synchronously don't flap.
	if newestSource.After(newestArtifact.Add(time.Millisecond)) {
		newerRel := displayPath(cfg.RepoDir, newestSourcePath)
		summary.Stale = true
		summary.NewerSourceFile = newerRel
		summary.StaleReason = fmt.Sprintf(
			"source %s (%s) is newer than release artifact %s (%s)",
			newerRel,
			newestSource.UTC().Format(time.RFC3339),
			artifactDisplay,
			newestArtifact.UTC().Format(time.RFC3339),
		)
	}
	return summary
}

func resolveConfiguredPaths(rawPaths []string, vc VarContext, baseWorkdir, repoDir string) []string {
	var out []string
	base := baseWorkdir
	if resolved, err := vc.ResolveString(base); err == nil && resolved != "" {
		base = resolved
	}
	if base == "" {
		base = repoDir
	}
	for _, p := range rawPaths {
		rp := strings.TrimSpace(p)
		if rp == "" {
			continue
		}
		if res, err := vc.ResolveString(rp); err == nil {
			rp = res
		}
		if !filepath.IsAbs(rp) && base != "" {
			rp = filepath.Join(base, rp)
		}
		out = append(out, filepath.Clean(rp))
	}
	return out
}

func inferArtifactPaths(target ImageTarget, vc VarContext) []string {
	wd := target.Workdir
	if res, err := vc.ResolveString(wd); err == nil && res != "" {
		wd = res
	}
	if wd == "" {
		return nil
	}
	var out []string
	for _, arg := range target.Command {
		a := strings.TrimSpace(arg)
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		if res, err := vc.ResolveString(a); err == nil {
			a = res
		}
		if !strings.ContainsAny(a, `/\.`) {
			continue
		}
		cand := a
		if !filepath.IsAbs(cand) {
			cand = filepath.Join(wd, cand)
		}
		if _, err := os.Stat(cand); err == nil {
			out = append(out, filepath.Clean(cand))
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, dirName := range []string{"dist", "build", ".next", "out"} {
		cand := filepath.Join(wd, dirName)
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			out = append(out, cand)
		}
	}
	return out
}

func inferSourcePaths(app AppSpec, target ImageTarget, vc VarContext) []string {
	var wd string
	if app.Artifact.Source != nil {
		wd = app.Artifact.Source.Workdir
	}
	if wd == "" {
		wd = target.Workdir
	}
	if res, err := vc.ResolveString(wd); err == nil && res != "" {
		wd = res
	}
	if wd == "" {
		return nil
	}
	srcSub := filepath.Join(wd, "src")
	if info, err := os.Stat(srcSub); err == nil && info.IsDir() {
		return []string{srcSub}
	}
	if info, err := os.Stat(wd); err == nil && info.IsDir() {
		return []string{wd}
	}
	return nil
}

func newestFileInPath(root string, excludeAbs map[string]bool) (time.Time, string, bool) {
	info, err := os.Stat(root)
	if err != nil {
		return time.Time{}, "", false
	}
	if !info.IsDir() {
		if excludeAbs != nil && excludeAbs[root] {
			return time.Time{}, "", false
		}
		return info.ModTime(), root, true
	}
	var newest time.Time
	var newestPath string
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && sourceSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			if excludeAbs != nil && excludeAbs[path] {
				return filepath.SkipDir
			}
			return nil
		}
		if excludeAbs != nil && excludeAbs[path] {
			return nil
		}
		st, sErr := d.Info()
		if sErr != nil {
			return nil
		}
		if st.ModTime().After(newest) {
			newest = st.ModTime()
			newestPath = path
		}
		return nil
	})
	return newest, newestPath, !newest.IsZero()
}

func displayPath(repoDir, absPath string) string {
	if repoDir != "" {
		if rel, err := filepath.Rel(repoDir, absPath); err == nil && !strings.HasPrefix(rel, "..") {
			return rel
		}
	}
	return absPath
}
