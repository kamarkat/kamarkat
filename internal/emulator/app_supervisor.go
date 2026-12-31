package emulator

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
)

// AppProcessSupervisor runs declared Waypoint apps[] processes directly in substrate: k3s mode
// (WITHOUT PodRunner, NetworkPolicyGuard, or kubelet Pod creation), mints k3s TokenRequest files,
// and publishes selectorless Services + EndpointSlices for each app so kagent Actors reach them.
type AppProcessSupervisor struct {
	Clientset     kubernetes.Interface
	WorkRoot      string
	CACertPath     string
	AgentVaultURL  string
	WorkspaceSync  string
	NPMRegistryURL string
	NodeIP         string

	mu        sync.Mutex
	procs     map[string]*k3sAppProc
	endpoints map[string]map[int32]string // "ns/svc" -> logicalPort -> "127.0.0.1:port"
}

type k3sAppProc struct {
	Name      string
	NS        string
	PodName   string
	Cmd       *exec.Cmd
	PGID      int
	LogFile   string
	Cancel    context.CancelFunc
	Done      chan struct{}
	ExitCode  int
	HasExited bool
}

func NewAppProcessSupervisor(cs kubernetes.Interface, workRoot, caCertPath, vaultURL, wsURL, nodeIP string) *AppProcessSupervisor {
	return &AppProcessSupervisor{
		Clientset:     cs,
		WorkRoot:      workRoot,
		CACertPath:    caCertPath,
		AgentVaultURL: vaultURL,
		WorkspaceSync: wsURL,
		NodeIP:        nodeIP,
		procs:         map[string]*k3sAppProc{},
		endpoints:     map[string]map[int32]string{},
	}
}

// StartApps launches all declared apps in topological order and awaits readiness.
func (s *AppProcessSupervisor) StartApps(ctx context.Context, cfg Config, vc VarContext, appPorts AppPortTable, ep Endpoints, obs *ObservabilitySupervisor, an *AnalyticsSupervisor, appModes map[string]string) error {
	if len(cfg.Apps) == 0 {
		return nil
	}
	ordered, err := TopologicalAppOrder(cfg.Apps)
	if err != nil {
		return err
	}
	for _, app := range ordered {
		s.registerEndpoints(cfg.Namespace, app, appPorts[app.Name])
	}
	for _, app := range ordered {
		mode := effectiveAppMode(cfg, app, appModes)
		if err := s.startSingleApp(ctx, cfg, app, mode, vc, appPorts[app.Name], ep, obs, an); err != nil {
			return err
		}
	}
	return nil
}

func (s *AppProcessSupervisor) registerEndpoints(ns string, app AppSpec, pm map[string]int) {
	svcKey := ns + "/" + app.EffectiveServiceName()
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.endpoints[svcKey]
	if m == nil {
		m = map[int32]string{}
		s.endpoints[svcKey] = m
	}
	for _, p := range app.Ports {
		hostPort := pm[p.Name]
		addr := fmt.Sprintf("127.0.0.1:%d", hostPort)
		logicalPort := int32(hostPort)
		if p.ContainerPort > 0 {
			logicalPort = int32(p.ContainerPort)
		} else if p.Preferred > 0 {
			logicalPort = int32(p.Preferred)
		}
		m[logicalPort] = addr
		m[int32(hostPort)] = addr
	}
}

func (s *AppProcessSupervisor) startSingleApp(ctx context.Context, cfg Config, app AppSpec, mode string, vc VarContext, pm map[string]int, ep Endpoints, obs *ObservabilitySupervisor, an *AnalyticsSupervisor) error {
	target, _, _, primaryPort, portEnvMap, err := resolveAppLaunchSpec(cfg, app, mode, vc, pm, ep)
	if err != nil {
		return fmt.Errorf("preparing app %q: %w", app.Name, err)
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

	saName := strings.TrimSpace(app.Identity)
	if saName == "" {
		saName = "default"
	}
	if s.Clientset != nil {
		if _, gErr := s.Clientset.CoreV1().ServiceAccounts(cfg.Namespace).Get(ctx, saName, metav1.GetOptions{}); apierrors.IsNotFound(gErr) {
			_, _ = s.Clientset.CoreV1().ServiceAccounts(cfg.Namespace).Create(ctx, &corev1.ServiceAccount{
				ObjectMeta: metav1.ObjectMeta{Name: saName, Namespace: cfg.Namespace},
			}, metav1.CreateOptions{})
		}
		if len(app.Ports) > 0 && s.NodeIP != "" {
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
			if pErr := publishClusterServiceEndpoint(ctx, s.Clientset, cfg.Namespace, app.EffectiveServiceName(), s.NodeIP, svcPorts); pErr != nil {
				return fmt.Errorf("publishing k3s Service/EndpointSlice for app %q: %w", app.Name, pErr)
			}
		}
	}

	// Mint projected ServiceAccount TokenRequest token for this app process.
	tokenFile := ""
	if s.Clientset != nil {
		tf := filepath.Join(s.WorkRoot, "apps", cfg.Namespace, app.Name, "identity", "token")
		if mErr := os.MkdirAll(filepath.Dir(tf), 0o700); mErr == nil {
			aud := cfg.EffectiveAudience()
			exp := int64(3600)
			req := &authenticationv1.TokenRequest{
				Spec: authenticationv1.TokenRequestSpec{
					Audiences:         []string{aud},
					ExpirationSeconds: &exp,
				},
			}
			if resp, tErr := s.Clientset.CoreV1().ServiceAccounts(cfg.Namespace).CreateToken(ctx, saName, req, metav1.CreateOptions{}); tErr == nil {
				if wErr := os.WriteFile(tf, []byte(resp.Status.Token), 0o600); wErr == nil {
					tokenFile = tf
				}
			}
		}
	}

	wsDir := filepath.Join(s.WorkRoot, "apps", cfg.Namespace, app.Name, "work")
	logDir := filepath.Join(s.WorkRoot, "logs")
	_ = os.MkdirAll(wsDir, 0o755)
	_ = os.MkdirAll(logDir, 0o755)
	logFile := filepath.Join(logDir, app.Name+".log")
	lf, lErr := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if lErr != nil {
		return lErr
	}

	pctx, pcancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, target.Command[0], target.Command[1:]...)
	if target.Workdir != "" {
		cmd.Dir = target.Workdir
	} else {
		cmd.Dir = wsDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = lf
	cmd.Stderr = lf

	sslCert := s.CACertPath
	if cand := filepath.Join(filepath.Dir(s.CACertPath), "ca-bundle.crt"); cand != "" {
		if _, err := os.Stat(cand); err == nil {
			sslCert = cand
		}
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + wsDir,
		"WORKSPACE_DIR=" + wsDir,
		"POD_NAME=" + podName,
		"POD_NAMESPACE=" + cfg.Namespace,
		"AGENT_VAULT_URL=" + s.AgentVaultURL,
		"WORKSPACE_SYNC_URL=" + s.WorkspaceSync,
		"NODE_EXTRA_CA_CERTS=" + s.CACertPath,
		"SSL_CERT_FILE=" + sslCert,
	}
	if s.NPMRegistryURL != "" {
		env = append(env,
			"KAKT_NPM_REGISTRY="+s.NPMRegistryURL,
			"npm_config_registry="+s.NPMRegistryURL,
			"NPM_CONFIG_REGISTRY="+s.NPMRegistryURL,
			// pnpm 11 reads its settings from pnpm_config_* only, never npm_config_*: each package manager is told of the registry.
			"pnpm_config_registry="+s.NPMRegistryURL,
		)
	}
	if tokenFile != "" {
		env = append(env, "KAKT_IDENTITY_TOKEN_FILE="+tokenFile)
	}
	for k, v := range target.Env {
		if k == "PORT" && primaryPort > 0 {
			continue
		}
		if _, overridden := portEnvMap[k]; overridden {
			continue
		}
		env = append(env, k+"="+s.rewriteClusterLocal(cfg.Namespace, v))
	}
	if primaryPort > 0 {
		env = append(env, "PORT="+strconv.Itoa(primaryPort))
	}
	for k, v := range portEnvMap {
		if k == "PORT" {
			continue
		}
		env = append(env, k+"="+strconv.Itoa(v))
	}
	cmd.Env = env

	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		pcancel()
		return fmt.Errorf("starting app %q: %w", app.Name, err)
	}

	pgid := 0
	if cmd.Process != nil {
		if p, pErr := syscall.Getpgid(cmd.Process.Pid); pErr == nil {
			pgid = p
		}
	}
	key := cfg.Namespace + "/" + podName
	proc := &k3sAppProc{
		Name:    app.Name,
		NS:      cfg.Namespace,
		PodName: podName,
		Cmd:     cmd,
		PGID:    pgid,
		LogFile: logFile,
		Cancel:  pcancel,
		Done:    make(chan struct{}),
	}
	s.mu.Lock()
	s.procs[key] = proc
	s.mu.Unlock()

	go func() {
		wErr := cmd.Wait()
		_ = lf.Close()
		s.mu.Lock()
		proc.HasExited = true
		if wErr != nil {
			if ee, ok := wErr.(*exec.ExitError); ok {
				proc.ExitCode = ee.ExitCode()
			} else {
				proc.ExitCode = 1
			}
		}
		s.mu.Unlock()
		close(proc.Done)
	}()

	return s.waitReady(ctx, cfg.Namespace, podName, app, pm)
}

func (s *AppProcessSupervisor) waitReady(ctx context.Context, ns, podName string, app AppSpec, portMap map[string]int) error {
	timeout := 45 * time.Second
	if app.Readiness != nil && app.Readiness.TimeoutSeconds > 0 {
		timeout = time.Duration(app.Readiness.TimeoutSeconds) * time.Second
	}
	deadline := time.Now().Add(timeout)
	httpClient := &http.Client{Timeout: time.Second}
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

	key := ns + "/" + podName
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.mu.Lock()
		proc := s.procs[key]
		exited := proc != nil && proc.HasExited
		code := 0
		if proc != nil {
			code = proc.ExitCode
		}
		s.mu.Unlock()
		if exited {
			return fmt.Errorf("app %q exited prematurely (code=%d); logs:\n%s", app.Name, code, s.Logs(ns, podName))
		}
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
		time.Sleep(150 * time.Millisecond)
	}
	return fmt.Errorf("app %q failed readiness within %s; logs:\n%s", app.Name, timeout, s.Logs(ns, podName))
}

func (s *AppProcessSupervisor) rewriteClusterLocal(defaultNS, v string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := v
	for svcKey, portMap := range s.endpoints {
		parts := strings.SplitN(svcKey, "/", 2)
		if len(parts) != 2 {
			continue
		}
		ns, svc := parts[0], parts[1]
		hosts := []string{
			svc + "." + ns + ".svc.cluster.local",
			svc + "." + ns + ".svc",
		}
		if ns == defaultNS {
			hosts = append(hosts, svc)
		}
		for portNum, addr := range portMap {
			for _, h := range hosts {
				out = strings.ReplaceAll(out, fmt.Sprintf("http://%s:%d", h, portNum), "http://"+addr)
				out = strings.ReplaceAll(out, fmt.Sprintf("https://%s:%d", h, portNum), "http://"+addr)
			}
		}
	}
	return out
}

func (s *AppProcessSupervisor) StopAll() {
	s.mu.Lock()
	list := make([]*k3sAppProc, 0, len(s.procs))
	for _, p := range s.procs {
		list = append(list, p)
	}
	s.procs = map[string]*k3sAppProc{}
	s.mu.Unlock()

	for _, p := range list {
		if p.PGID > 0 {
			_ = syscall.Kill(-p.PGID, syscall.SIGTERM)
		} else if p.Cmd != nil && p.Cmd.Process != nil {
			_ = p.Cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case <-p.Done:
		case <-time.After(3 * time.Second):
			if p.PGID > 0 {
				_ = syscall.Kill(-p.PGID, syscall.SIGKILL)
			}
			p.Cancel()
		}
	}
}

func (s *AppProcessSupervisor) ActiveCount() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.procs {
		if !p.HasExited {
			n++
		}
	}
	return n
}

func (s *AppProcessSupervisor) ActiveAppNames() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, p := range s.procs {
		if !p.HasExited {
			out = append(out, p.PodName)
		}
	}
	return out
}

func (s *AppProcessSupervisor) ProcPID(ns, podName string) int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.procs[ns+"/"+podName]
	if p == nil || p.HasExited || p.Cmd == nil || p.Cmd.Process == nil {
		return 0
	}
	return p.Cmd.Process.Pid
}

func (s *AppProcessSupervisor) LogFile(ns, podName string) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.procs[ns+"/"+podName]
	if p == nil {
		return ""
	}
	return p.LogFile
}

func (s *AppProcessSupervisor) Logs(ns, podName string) string {
	lp := s.LogFile(ns, podName)
	if lp == "" {
		return ""
	}
	b, err := os.ReadFile(lp)
	if err != nil {
		return ""
	}
	if len(b) > maxInMemLogBytes {
		b = b[len(b)-maxInMemLogBytes:]
	}
	return string(b)
}
