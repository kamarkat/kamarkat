package emulator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kamarkat/kamarkat/internal/platform/observability"
)

func resolveImageMapVars(m map[string]ImageTarget, vc VarContext) (map[string]ImageTarget, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]ImageTarget, len(m))
	for img, t := range m {
		cmd := make([]string, 0, len(t.Command))
		for _, a := range t.Command {
			r, err := vc.ResolveString(a)
			if err != nil {
				return nil, fmt.Errorf("imageMap[%s] command arg %q: %w", img, a, err)
			}
			cmd = append(cmd, r)
		}
		wd, err := vc.ResolveString(t.Workdir)
		if err != nil {
			return nil, fmt.Errorf("imageMap[%s] workdir: %w", img, err)
		}
		env, err := vc.ResolveEnvMap(t.Env)
		if err != nil {
			return nil, fmt.Errorf("imageMap[%s]: %w", img, err)
		}
		var mounts []HostMountSpec
		if len(t.Mounts) > 0 {
			mounts = make([]HostMountSpec, 0, len(t.Mounts))
			for i, mt := range t.Mounts {
				mp, err := vc.ResolveString(mt.Path)
				if err != nil {
					return nil, fmt.Errorf("imageMap[%s].mounts[%d].path: %w", img, i, err)
				}
				mounts = append(mounts, HostMountSpec{Path: mp, ReadOnly: mt.ReadOnly})
			}
		}
		var commands map[string]string
		if len(t.Commands) > 0 {
			commands = make(map[string]string, len(t.Commands))
			for prog, host := range t.Commands {
				r, err := vc.ResolveString(host)
				if err != nil {
					return nil, fmt.Errorf("imageMap[%s].commands[%s]: %w", img, prog, err)
				}
				commands[prog] = r
			}
		}
		out[img] = ImageTarget{
			Command:       cmd,
			Commands:      commands,
			Workdir:       wd,
			Env:           env,
			Mounts:        mounts,
			LocalPortEnvs: append([]string(nil), t.LocalPortEnvs...),
			LocalPorts:    append([]int(nil), t.LocalPorts...),
		}
	}
	return out, nil
}

func allocateAppPorts(apps []AppSpec, reserved map[int]bool) (AppPortTable, error) {
	return allocateAppPortsPreserving(apps, reserved, nil)
}

func allocateAppPortsPreserving(apps []AppSpec, reserved map[int]bool, existing AppPortTable) (AppPortTable, error) {
	table := make(AppPortTable, len(apps))
	used := make(map[int]bool, len(reserved))
	for p, v := range reserved {
		if v {
			used[p] = true
		}
	}

	// Preserve already-allocated ports for unchanged app port specs first so
	// unrelated apps keep their ports across in-place config applies.
	for _, app := range apps {
		pm := make(map[string]int, len(app.Ports))
		prev := existing[app.Name]
		for _, p := range app.Ports {
			if p.Preferred > 0 {
				if prevPort := prev[p.Name]; prevPort == p.Preferred && !used[prevPort] {
					used[prevPort] = true
					pm[p.Name] = prevPort
					continue
				}
				if used[p.Preferred] {
					return nil, fmt.Errorf("app %q port %q requested busy/duplicate port %d", app.Name, p.Name, p.Preferred)
				}
				ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p.Preferred))
				if err != nil {
					return nil, fmt.Errorf("app %q port %q cannot bind preferred port %d: %w", app.Name, p.Name, p.Preferred, err)
				}
				_ = ln.Close()
				used[p.Preferred] = true
				pm[p.Name] = p.Preferred
			} else if prevPort := prev[p.Name]; prevPort > 0 && !used[prevPort] {
				used[prevPort] = true
				pm[p.Name] = prevPort
			}
		}
		table[app.Name] = pm
	}

	for _, app := range apps {
		pm := table[app.Name]
		for _, p := range app.Ports {
			if pm[p.Name] > 0 {
				continue
			}
			alloc := 0
			for i := 0; i < 64; i++ {
				cand, err := allocFreePort()
				if err != nil {
					return nil, fmt.Errorf("allocating port for app %q.%q: %w", app.Name, p.Name, err)
				}
				if !used[cand] {
					used[cand] = true
					alloc = cand
					break
				}
			}
			if alloc <= 0 {
				return nil, fmt.Errorf("exhausted free loopback ports allocating %q.%q", app.Name, p.Name)
			}
			pm[p.Name] = alloc
		}
	}
	return table, nil
}

func buildCompiledRoutes(cfg Config, appPorts AppPortTable) ([]CompiledRoute, error) {
	byName := make(map[string]AppSpec, len(cfg.Apps))
	for _, a := range cfg.Apps {
		byName[a.Name] = a
	}
	out := make([]CompiledRoute, 0, len(cfg.Routes))
	for _, r := range cfg.Routes {
		app, ok := byName[r.Target.App]
		if !ok {
			return nil, fmt.Errorf("route %q targets unknown app %q", r.Path, r.Target.App)
		}
		portName := r.Target.Port
		if portName == "" && len(app.Ports) > 0 {
			portName = app.Ports[0].Name
		}
		hostPort := appPorts[app.Name][portName]
		if hostPort <= 0 {
			return nil, fmt.Errorf("route %q target app %q port %q has no allocated host port", r.Path, app.Name, portName)
		}
		out = append(out, CompiledRoute{
			Path:           r.Path,
			TargetURL:      fmt.Sprintf("http://127.0.0.1:%d", hostPort),
			StripPrefix:    r.StripPrefix,
			Auth:           strings.ToLower(strings.TrimSpace(r.Auth)),
			SkipAuthPaths:  append([]string(nil), r.SkipAuthPaths...),
			AllowAuthPaths: append([]string(nil), r.AllowAuthPaths...),
			Audience:       r.Audience,
			AppHosts:       r.AppHosts,
		})
	}
	return out, nil
}

func registerAppEndpoints(ns string, app AppSpec, pm map[string]int, pr *PodRunner, guard *NetworkPolicyGuard) {
	svcName := app.EffectiveServiceName()
	for _, p := range app.Ports {
		hostPort := pm[p.Name]
		addr := fmt.Sprintf("127.0.0.1:%d", hostPort)
		if p.Internal {
			if guard != nil {
				guard.DenyPort(hostPort)
				if p.ContainerPort > 0 {
					guard.DenyPort(p.ContainerPort)
				}
			}
		} else if guard != nil {
			guard.AllowAddr(addr)
		}
		logicalPort := int32(hostPort)
		if p.ContainerPort > 0 {
			logicalPort = int32(p.ContainerPort)
		} else if p.Preferred > 0 {
			logicalPort = int32(p.Preferred)
		}
		pr.RegisterServiceEndpoint(ns, svcName, logicalPort, addr, p.Internal)
	}
}

func effectiveAppMode(cfg Config, app AppSpec, appModes map[string]string) string {
	if appModes != nil {
		if m := strings.ToLower(strings.TrimSpace(appModes[app.Name])); m != "" {
			return m
		}
		if m := strings.ToLower(strings.TrimSpace(appModes["*"])); m != "" {
			return app.EffectiveMode(m)
		}
	}
	return app.EffectiveMode(cfg.EffectiveMode())
}

func startDeclaredApps(ctx context.Context, c client.Client, cfg Config, pr *PodRunner, guard *NetworkPolicyGuard, vc VarContext, appPorts AppPortTable, endpoints Endpoints, obs *ObservabilitySupervisor, an *AnalyticsSupervisor, appModes map[string]string) error {
	if len(cfg.Apps) == 0 {
		return nil
	}
	ordered, err := TopologicalAppOrder(cfg.Apps)
	if err != nil {
		return err
	}

	// Pre-register every app Service endpoint & guard policy before launching any app
	// so dependsOn apps or mutual env references resolve immediately.
	for _, app := range ordered {
		registerAppEndpoints(cfg.Namespace, app, appPorts[app.Name], pr, guard)
	}

	for _, app := range ordered {
		mode := effectiveAppMode(cfg, app, appModes)
		if err := launchSingleDeclaredApp(ctx, c, cfg, app, mode, vc, appPorts[app.Name], endpoints, pr, obs, an); err != nil {
			return err
		}
	}
	return nil
}

func launchSingleDeclaredApp(ctx context.Context, c client.Client, cfg Config, app AppSpec, mode string, vc VarContext, pm map[string]int, endpoints Endpoints, pr *PodRunner, obs *ObservabilitySupervisor, an *AnalyticsSupervisor) error {
	if mode == "" {
		mode = app.EffectiveMode(cfg.EffectiveMode())
	}
	aud := cfg.EffectiveAudience()
	target, containerPorts, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(cfg, app, mode, vc, pm, endpoints)
	if err != nil {
		return fmt.Errorf("preparing app %q: %w", app.Name, err)
	}

	saName := strings.TrimSpace(app.Identity)
	if saName == "" {
		saName = "default"
	}
	if err := ensureCreate(ctx, c, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: cfg.Namespace},
	}); err != nil {
		return fmt.Errorf("ensuring ServiceAccount %q for app %q: %w", saName, app.Name, err)
	}

	podName := "app-" + app.Name
	if err := applyTelemetry(app, podName, &target, obs); err != nil {
		return err
	}
	if an != nil {
		if err := an.ApplyToApp(app, podName, &target); err != nil {
			return err
		}
	}
	pr.RegisterAppPod(cfg.Namespace, podName, target, primaryPort, localPorts, portEnvMap)

	labels := map[string]string{
		"app.kubernetes.io/name": app.Name,
		"kakt.io/managed-app":    "true",
	}
	if len(app.Ports) > 0 {
		if err := upsertAppService(ctx, c, cfg.Namespace, app, pm, labels); err != nil {
			return err
		}
	}

	exp := int64(3600)
	nonRoot := true
	runUID := int64(1000)
	privEsc := false
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: cfg.Namespace,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			ServiceAccountName: saName,
			RestartPolicy:      corev1.RestartPolicyNever,
			SecurityContext: &corev1.PodSecurityContext{
				RunAsNonRoot: &nonRoot,
				RunAsUser:    &runUID,
				SeccompProfile: &corev1.SeccompProfile{
					Type: corev1.SeccompProfileTypeRuntimeDefault,
				},
			},
			Containers: []corev1.Container{{
				Name:  "workload",
				Image: app.Artifact.Release,
				Ports: containerPorts,
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &privEsc,
					Capabilities: &corev1.Capabilities{
						Drop: []corev1.Capability{"ALL"},
					},
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "kakt-identity",
					MountPath: "/var/run/secrets/kakt/identity",
					ReadOnly:  true,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "kakt-identity",
				VolumeSource: corev1.VolumeSource{
					Projected: &corev1.ProjectedVolumeSource{
						Sources: []corev1.VolumeProjection{{
							ServiceAccountToken: &corev1.ServiceAccountTokenProjection{
								Audience:          aud,
								ExpirationSeconds: &exp,
								Path:              "token",
							},
						}},
					},
				},
			}},
		},
	}
	// Delete any stale Pod left in retained etcd from a prior emulator run so PodRunner
	// launches a fresh process for this run.
	var stale corev1.Pod
	if err := c.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: podName}, &stale); err == nil {
		zero := int64(0)
		_ = c.Delete(ctx, &stale, &client.DeleteOptions{GracePeriodSeconds: &zero})
		for i := 0; i < 40; i++ {
			if gErr := c.Get(ctx, client.ObjectKey{Namespace: cfg.Namespace, Name: podName}, &stale); apierrors.IsNotFound(gErr) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	if err := ensureCreate(ctx, c, pod); err != nil {
		return fmt.Errorf("creating Pod for app %q: %w", app.Name, err)
	}

	return waitAppReady(ctx, c, cfg.Namespace, podName, app, pm, pr)
}

// deleteRetainedAppPods removes the app Pods kept in etcd before the pod controller
// starts. After a crash or a restored live backup they still read Running, and the
// controller would launch them from their image without the app's settings.
func deleteRetainedAppPods(ctx context.Context, c client.Client, ns string) error {
	if err := c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns),
		client.MatchingLabels{"kakt.io/managed-app": "true"}, client.GracePeriodSeconds(0)); err != nil {
		return fmt.Errorf("deleting app pods retained from a previous run: %w", err)
	}
	return nil
}

func upsertAppService(ctx context.Context, c client.Client, ns string, app AppSpec, pm map[string]int, labels map[string]string) error {
	var svcPorts []corev1.ServicePort
	for _, p := range app.Ports {
		alloc := pm[p.Name]
		logical := int32(alloc)
		if p.ContainerPort > 0 {
			logical = int32(p.ContainerPort)
		} else if p.Preferred > 0 {
			logical = int32(p.Preferred)
		}
		svcPorts = append(svcPorts, corev1.ServicePort{
			Name:       p.Name,
			Port:       logical,
			TargetPort: intstr.FromInt(alloc),
			Protocol:   corev1.ProtocolTCP,
		})
	}
	svcName := app.EffectiveServiceName()
	var existing corev1.Service
	err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: svcName}, &existing)
	if err == nil {
		existing.Labels = labels
		existing.Spec.Selector = map[string]string{"app.kubernetes.io/name": app.Name}
		existing.Spec.Ports = svcPorts
		if uErr := c.Update(ctx, &existing); uErr != nil {
			return fmt.Errorf("updating Service for app %q: %w", app.Name, uErr)
		}
		return nil
	}
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app.kubernetes.io/name": app.Name},
			Ports:    svcPorts,
		},
	}
	if err := ensureCreate(ctx, c, svc); err != nil {
		return fmt.Errorf("creating Service for app %q: %w", app.Name, err)
	}
	return nil
}

func resolveAppLaunchSpec(cfg Config, app AppSpec, mode string, vc VarContext, portMap map[string]int, endpoints Endpoints) (ImageTarget, []corev1.ContainerPort, []int, int, map[string]int, error) {
	var rawTarget ImageTarget
	switch mode {
	case ModeRelease:
		if cfg.EffectiveSubstrate() == SubstrateK3s && app.Artifact.Exec != nil && len(app.Artifact.Exec.Command) > 0 {
			rawTarget = ImageTarget{
				Command: append([]string(nil), app.Artifact.Exec.Command...),
				Workdir: app.Artifact.Exec.Workdir,
				Env:     app.Artifact.Exec.Env,
			}
		} else {
			t, ok := resolveImageTargetMap(cfg.ImageMap, app.Artifact.Release)
			if !ok {
				return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("release artifact %q not found in imageMap", app.Artifact.Release)
			}
			rawTarget = t
		}
	case ModeSource:
		if app.Artifact.Source == nil || len(app.Artifact.Source.Command) == 0 {
			return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("source command missing")
		}
		rawTarget = ImageTarget{
			Command: append([]string(nil), app.Artifact.Source.Command...),
			Workdir: app.Artifact.Source.Workdir,
			Env:     app.Artifact.Source.Env,
		}
		if rawTarget.Workdir == "" {
			rawTarget.Workdir = vc.RepoDir
		}
	default:
		return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("unsupported mode %q", mode)
	}

	resolvedCmd := make([]string, 0, len(rawTarget.Command))
	for _, arg := range rawTarget.Command {
		res, err := vc.ResolveString(arg)
		if err != nil {
			return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("command arg %q: %w", arg, err)
		}
		resolvedCmd = append(resolvedCmd, res)
	}
	resolvedWorkdir, err := vc.ResolveString(rawTarget.Workdir)
	if err != nil {
		return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("workdir %q: %w", rawTarget.Workdir, err)
	}

	mergedEnv := map[string]string{}
	baseEnv, err := vc.ResolveEnvMap(rawTarget.Env)
	if err != nil {
		return ImageTarget{}, nil, nil, 0, nil, err
	}
	for k, v := range baseEnv {
		mergedEnv[k] = v
	}
	appEnv, err := vc.ResolveEnvMap(app.Env)
	if err != nil {
		return ImageTarget{}, nil, nil, 0, nil, err
	}
	for k, v := range appEnv {
		mergedEnv[k] = v
	}
	injectAppIdentityEnv(mergedEnv, vc.CallerGraph, endpoints, app)

	primaryPort := 0
	var containerPorts []corev1.ContainerPort
	var localPorts []int
	portEnvMap := map[string]int{}
	for i, p := range app.Ports {
		alloc := portMap[p.Name]
		localPorts = append(localPorts, alloc)
		if i == 0 {
			primaryPort = alloc
			if _, explicitPort := mergedEnv["PORT"]; !explicitPort {
				portEnvMap["PORT"] = alloc
			}
		}
		if p.Env != "" {
			portEnvMap[p.Env] = alloc
			mergedEnv[p.Env] = strconv.Itoa(alloc)
		}
		cport := int32(alloc)
		if p.ContainerPort > 0 {
			cport = int32(p.ContainerPort)
		}
		containerPorts = append(containerPorts, corev1.ContainerPort{
			Name:          p.Name,
			ContainerPort: cport,
		})
	}

	target := ImageTarget{
		Command:       resolvedCmd,
		Workdir:       resolvedWorkdir,
		Env:           mergedEnv,
		LocalPortEnvs: rawTarget.LocalPortEnvs,
		LocalPorts:    rawTarget.LocalPorts,
	}
	return target, containerPorts, localPorts, primaryPort, portEnvMap, nil
}

func waitAppReady(ctx context.Context, c client.Client, ns, podName string, app AppSpec, portMap map[string]int, pr *PodRunner) error {
	timeout := 30 * time.Second
	if app.Readiness != nil && app.Readiness.TimeoutSeconds > 0 {
		timeout = time.Duration(app.Readiness.TimeoutSeconds) * time.Second
	}
	deadline := time.Now().Add(timeout)

	httpClient := &http.Client{Timeout: 800 * time.Millisecond}
	var probeHTTPURL, probeTCPAddr string
	if app.Readiness != nil {
		if app.Readiness.HTTP != nil {
			p := portMap[app.Readiness.HTTP.Port]
			path := app.Readiness.HTTP.Path
			if path == "" {
				path = "/"
			} else if !strings.HasPrefix(path, "/") {
				path = "/" + path
			}
			probeHTTPURL = fmt.Sprintf("http://127.0.0.1:%d%s", p, path)
		} else if app.Readiness.TCP != nil {
			p := portMap[app.Readiness.TCP.Port]
			probeTCPAddr = fmt.Sprintf("127.0.0.1:%d", p)
		}
	} else if len(app.Ports) > 0 {
		p := portMap[app.Ports[0].Name]
		probeTCPAddr = fmt.Sprintf("127.0.0.1:%d", p)
	}

	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return fmt.Errorf("app %q readiness cancelled: %w", app.Name, ctx.Err())
		}
		if code, exited := pr.ExitCode(ns, podName); exited {
			return fmt.Errorf("app %q exited prematurely (code=%d); logs:\n%s", app.Name, code, strings.TrimSpace(pr.Logs(ns, podName)))
		}
		var pod corev1.Pod
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: podName}, &pod); err == nil {
			if pod.Status.Phase == corev1.PodFailed {
				return fmt.Errorf("app %q failed (%s: %s); logs:\n%s", app.Name, pod.Status.Reason, pod.Status.Message, strings.TrimSpace(pr.Logs(ns, podName)))
			}
			if pod.Status.Phase == corev1.PodRunning {
				switch {
				case probeHTTPURL != "":
					resp, err := httpClient.Get(probeHTTPURL)
					if err == nil {
						_ = resp.Body.Close()
						if resp.StatusCode >= 200 && resp.StatusCode < 400 {
							return nil
						}
					}
				case probeTCPAddr != "":
					conn, err := net.DialTimeout("tcp", probeTCPAddr, 500*time.Millisecond)
					if err == nil {
						_ = conn.Close()
						return nil
					}
				default:
					return nil
				}
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("app %q failed readiness within %s; logs:\n%s", app.Name, timeout, strings.TrimSpace(pr.Logs(ns, podName)))
}

// applyTelemetry gives a declaring workload what the platform-workload chart
// gives it on a cluster (ADR-078 addendum 12): its own OTLP receiver, whose
// address is its identity, and the application query route with its token.
func applyTelemetry(app AppSpec, podName string, target *ImageTarget, obs *ObservabilitySupervisor) error {
	if app.Telemetry == nil || (!app.Telemetry.OTLP && !app.Telemetry.Query) {
		return nil
	}
	if obs == nil {
		return fmt.Errorf("app %q declares telemetry but the observability capability is not running", app.Name)
	}
	if target.Env == nil {
		target.Env = map[string]string{}
	}
	if app.Telemetry.OTLP {
		endpoint, err := obs.RegisterSender(podName, app.Name)
		if err != nil {
			return fmt.Errorf("app %q: %w", app.Name, err)
		}
		target.Env[observability.EnvOTLPEndpoint] = endpoint
		target.Env[observability.EnvOTLPProtocol] = observability.OTLPProtocolValue
		target.Env[observability.EnvTracesExporter] = observability.TracesExporterValue
	}
	if app.Telemetry.Query {
		target.Env[observability.EnvQueryURL] = obs.QueryURL
		target.Env[observability.EnvQueryToken] = obs.QueryToken
	}
	return nil
}
