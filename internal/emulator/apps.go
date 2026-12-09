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
		out[img] = ImageTarget{
			Command:       cmd,
			Workdir:       wd,
			Env:           env,
			LocalPortEnvs: append([]string(nil), t.LocalPortEnvs...),
			LocalPorts:    append([]int(nil), t.LocalPorts...),
		}
	}
	return out, nil
}

func allocateAppPorts(apps []AppSpec, reserved map[int]bool) (AppPortTable, error) {
	table := make(AppPortTable, len(apps))
	used := make(map[int]bool, len(reserved))
	for p, v := range reserved {
		if v {
			used[p] = true
		}
	}

	for _, app := range apps {
		pm := make(map[string]int, len(app.Ports))
		for _, p := range app.Ports {
			if p.Preferred > 0 {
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
		})
	}
	return out, nil
}

func startDeclaredApps(ctx context.Context, c client.Client, cfg Config, pr *PodRunner, guard *NetworkPolicyGuard, vc VarContext, appPorts AppPortTable, obs *ObservabilitySupervisor, an *AnalyticsSupervisor) error {
	if len(cfg.Apps) == 0 {
		return nil
	}
	ordered, err := TopologicalAppOrder(cfg.Apps)
	if err != nil {
		return err
	}
	mode := cfg.EffectiveMode()
	aud := cfg.EffectiveAudience()

	// Pre-register every app Service endpoint & guard policy before launching any app
	// so dependsOn apps or mutual env references resolve immediately.
	for _, app := range ordered {
		svcName := app.EffectiveServiceName()
		pm := appPorts[app.Name]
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
			} else {
				if guard != nil {
					guard.AllowAddr(addr)
				}
			}
			logicalPort := int32(hostPort)
			if p.ContainerPort > 0 {
				logicalPort = int32(p.ContainerPort)
			} else if p.Preferred > 0 {
				logicalPort = int32(p.Preferred)
			}
			pr.RegisterServiceEndpoint(cfg.Namespace, svcName, logicalPort, addr, p.Internal)
		}
	}

	for _, app := range ordered {
		target, containerPorts, localPorts, primaryPort, portEnvMap, err := resolveAppLaunchSpec(cfg, app, mode, vc, appPorts[app.Name])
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
			var svcPorts []corev1.ServicePort
			for _, p := range app.Ports {
				alloc := appPorts[app.Name][p.Name]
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
			svc := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      app.EffectiveServiceName(),
					Namespace: cfg.Namespace,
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
		if err := ensureCreate(ctx, c, pod); err != nil {
			return fmt.Errorf("creating Pod for app %q: %w", app.Name, err)
		}

		if err := waitAppReady(ctx, c, cfg.Namespace, podName, app, appPorts[app.Name], pr); err != nil {
			return err
		}
	}
	return nil
}

func resolveAppLaunchSpec(cfg Config, app AppSpec, mode string, vc VarContext, portMap map[string]int) (ImageTarget, []corev1.ContainerPort, []int, int, map[string]int, error) {
	var rawTarget ImageTarget
	switch mode {
	case ModeRelease:
		t, ok := resolveImageTargetMap(cfg.ImageMap, app.Artifact.Release)
		if !ok {
			return ImageTarget{}, nil, nil, 0, nil, fmt.Errorf("release artifact %q not found in imageMap", app.Artifact.Release)
		}
		rawTarget = t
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
