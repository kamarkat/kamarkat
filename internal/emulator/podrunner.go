package emulator

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// PodRunner (Custom #1) implements Agent Sandbox Mode workload execution for
// envtest by watching batch/v1 Jobs and core/v1 Pods, driving Job->Pod creation,
// minting real kube-apiserver TokenRequest files, wrapping processes with
// NetworkPolicyGuard proxies, and reporting Pod/Job/Service status & logs.
type PodRunner struct {
	Client        client.Client
	Clientset     kubernetes.Interface
	NetGuard      *NetworkPolicyGuard
	Events        *EventLog
	WorkRoot      string
	ImageMap      map[string]ImageTarget
	CACertPath    string
	AgentVaultURL string
	WorkspaceSync string

	mu               sync.Mutex
	procs            map[string]*runningProc
	logs             map[string]*bytes.Buffer
	forwards         map[string]*nodePortForward
	appTargets       map[string]ImageTarget
	appPrimaryPorts  map[string]int
	appLocalPortList map[string][]int
	appPortEnvMap    map[string]map[string]int
	svcEndpoints     map[string]map[int32]serviceEndpoint
	exited           map[string]int
}

type serviceEndpoint struct {
	TargetAddr string
	Internal   bool
}

type runningProc struct {
	cmd        *exec.Cmd
	pgid       int
	proxy      *PodProxy
	workspace  string
	port       int
	localPorts []int
	ejName     string
	isApp      bool
	labels     map[string]string
	cancel     context.CancelFunc
}

type nodePortForward struct {
	nodePort int32
	target   string
	ln       net.Listener
}

func NewPodRunner(c client.Client, cs kubernetes.Interface, guard *NetworkPolicyGuard, events *EventLog, workRoot string, imageMap map[string]ImageTarget, caPath, vaultURL, syncURL string) *PodRunner {
	return &PodRunner{
		Client:           c,
		Clientset:        cs,
		NetGuard:         guard,
		Events:           events,
		WorkRoot:         workRoot,
		ImageMap:         imageMap,
		CACertPath:       caPath,
		AgentVaultURL:    vaultURL,
		WorkspaceSync:    syncURL,
		procs:            map[string]*runningProc{},
		logs:             map[string]*bytes.Buffer{},
		forwards:         map[string]*nodePortForward{},
		appTargets:       map[string]ImageTarget{},
		appPrimaryPorts:  map[string]int{},
		appLocalPortList: map[string][]int{},
		appPortEnvMap:    map[string]map[string]int{},
		svcEndpoints:     map[string]map[int32]serviceEndpoint{},
		exited:           map[string]int{},
	}
}

// SetupWithManager registers Job, Pod, and Service watchers on mgr.
func (r *PodRunner) SetupWithManager(mgr ctrl.Manager) error {
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&batchv1.Job{}).
		Named("emu-job-runner").
		Complete(reconcile.Func(r.reconcileJob)); err != nil {
		return err
	}
	if err := ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Service{}).
		Named("emu-svc-forwarder").
		Complete(reconcile.Func(r.reconcileService)); err != nil {
		return err
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1.Pod{}).
		Named("emu-pod-runner").
		Complete(reconcile.Func(r.reconcilePod))
}

func (r *PodRunner) reconcileJob(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var job batchv1.Job
	if err := r.Client.Get(ctx, req.NamespacedName, &job); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !job.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}
	var pods corev1.PodList
	if err := r.Client.List(ctx, &pods, client.InNamespace(job.Namespace), client.MatchingLabels{"job-name": job.Name}); err != nil {
		return ctrl.Result{}, err
	}
	if len(pods.Items) == 0 {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:        job.Name + "-pod",
				Namespace:   job.Namespace,
				Labels:      copyMap(job.Spec.Template.Labels),
				Annotations: copyMap(job.Spec.Template.Annotations),
			},
			Spec: *job.Spec.Template.Spec.DeepCopy(),
		}
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels["job-name"] = job.Name
		pod.Labels["batch.kubernetes.io/job-name"] = job.Name
		if pod.Spec.ServiceAccountName == "" {
			pod.Spec.ServiceAccountName = "default"
		}
		if pod.Spec.NodeName == "" {
			if pod.Spec.NodeSelector["workload-location"] == "hetzner" {
				pod.Spec.NodeName = "kakt-emu-burst"
			} else {
				pod.Spec.NodeName = "kakt-emu-home"
			}
		}
		if err := controllerutil.SetControllerReference(&job, pod, r.Client.Scheme()); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
	}

	p := pods.Items[0]
	now := metav1.Now()
	switch p.Status.Phase {
	case corev1.PodSucceeded:
		job.Status.Succeeded = 1
		job.Status.Active = 0
		if job.Status.StartTime == nil {
			job.Status.StartTime = &now
		}
		job.Status.CompletionTime = &now
		setJobCondition(&job, batchv1.JobSuccessCriteriaMet, corev1.ConditionTrue, "CompletionsReached", "reached completions")
		setJobCondition(&job, batchv1.JobComplete, corev1.ConditionTrue, "Completed", "process exited 0")
		_ = r.Client.Status().Update(ctx, &job)
	case corev1.PodFailed:
		job.Status.Failed = 1
		job.Status.Active = 0
		setJobCondition(&job, batchv1.JobFailed, corev1.ConditionTrue, "Failed", "process exited non-zero")
		_ = r.Client.Status().Update(ctx, &job)
	case corev1.PodRunning:
		if job.Status.Active != 1 {
			job.Status.Active = 1
			if job.Status.StartTime == nil {
				job.Status.StartTime = &now
			}
			_ = r.Client.Status().Update(ctx, &job)
		}
		return ctrl.Result{RequeueAfter: 300 * time.Millisecond}, nil
	default:
		return ctrl.Result{RequeueAfter: 200 * time.Millisecond}, nil
	}
	return ctrl.Result{}, nil
}

func (r *PodRunner) reconcilePod(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	key := req.Namespace + "/" + req.Name
	var pod corev1.Pod
	if err := r.Client.Get(ctx, req.NamespacedName, &pod); err != nil {
		if apierrors.IsNotFound(err) {
			r.stopProc(key)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !pod.DeletionTimestamp.IsZero() {
		r.stopProc(key)
		return ctrl.Result{}, nil
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		r.stopProc(key)
		return ctrl.Result{}, nil
	}

	r.mu.Lock()
	_, alreadyRunning := r.procs[key]
	r.mu.Unlock()
	if alreadyRunning {
		return ctrl.Result{}, nil
	}

	if err := r.launchPodProcess(ctx, key, &pod); err != nil {
		return ctrl.Result{RequeueAfter: 500 * time.Millisecond}, err
	}
	return ctrl.Result{}, nil
}

func (r *PodRunner) launchPodProcess(ctx context.Context, key string, pod *corev1.Pod) error {
	workload := selectWorkloadContainer(pod)
	if workload == nil {
		return r.failPod(ctx, pod, "NoWorkloadContainer", "pod has no containers")
	}
	r.mu.Lock()
	target, isApp := r.appTargets[key]
	r.mu.Unlock()
	if !isApp {
		var ok bool
		target, ok = r.resolveImage(workload.Image)
		if !ok {
			return r.failPod(ctx, pod, "ErrImageNeverPull", fmt.Sprintf("image %q is not mapped in kamarkat-emu.yaml imageMap", workload.Image))
		}
	}

	wsDir := filepath.Join(r.WorkRoot, "pods", pod.Namespace, pod.Name, "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		return err
	}

	// Mint real kube-apiserver projected ServiceAccount token bound to this Pod
	tokenFile := ""
	saName := pod.Spec.ServiceAccountName
	if saName == "" {
		saName = "default"
	}
	if r.Clientset != nil {
		exp := int64(3600)
		aud := extractProjectedTokenAudience(pod)
		tr, err := r.Clientset.CoreV1().ServiceAccounts(pod.Namespace).CreateToken(ctx, saName, &authenticationv1.TokenRequest{
			Spec: authenticationv1.TokenRequestSpec{
				Audiences:         []string{aud},
				ExpirationSeconds: &exp,
				BoundObjectRef: &authenticationv1.BoundObjectReference{
					Kind:       "Pod",
					APIVersion: "v1",
					Name:       pod.Name,
					UID:        pod.UID,
				},
			},
		}, metav1.CreateOptions{})
		if err == nil && tr.Status.Token != "" {
			idDir := filepath.Join(r.WorkRoot, "pods", pod.Namespace, pod.Name, "identity")
			_ = os.MkdirAll(idDir, 0o755)
			tokenFile = filepath.Join(idDir, "token")
			_ = os.WriteFile(tokenFile, []byte(tr.Status.Token), 0o600)
		}
	}

	childPort, allocEnvPorts, proxyLocalPorts := r.allocatePodLocalPorts(pod, workload, target)

	var proxy *PodProxy
	if r.NetGuard != nil {
		var err error
		proxy, err = r.NetGuard.StartPodProxy(pod.Namespace, pod.Name, proxyLocalPorts...)
		if err != nil {
			return err
		}
	}

	pctx, pcancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(pctx, target.Command[0], target.Command[1:]...)
	if target.Workdir != "" {
		cmd.Dir = target.Workdir
	} else {
		cmd.Dir = wsDir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	sslCertFile := r.CACertPath
	if candidate := filepath.Join(filepath.Dir(r.CACertPath), "ca-bundle.crt"); candidate != "" {
		if _, err := os.Stat(candidate); err == nil {
			sslCertFile = candidate
		}
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + wsDir,
		"WORKSPACE_DIR=" + wsDir,
		"POD_NAME=" + pod.Name,
		"POD_NAMESPACE=" + pod.Namespace,
		"AGENT_VAULT_URL=" + r.AgentVaultURL,
		"WORKSPACE_SYNC_URL=" + r.WorkspaceSync,
		"NODE_EXTRA_CA_CERTS=" + r.CACertPath,
		"SSL_CERT_FILE=" + sslCertFile,
	}
	if tokenFile != "" {
		env = append(env, "KAKT_IDENTITY_TOKEN_FILE="+tokenFile)
	}
	if proxy != nil {
		env = append(env, "HTTP_PROXY="+proxy.Addr, "HTTPS_PROXY="+proxy.Addr, "ALL_PROXY="+proxy.Addr)
	}
	for _, ev := range workload.Env {
		if ev.Value != "" {
			if childPort > 0 && ev.Name == "PORT" {
				continue
			}
			if _, overridden := allocEnvPorts[ev.Name]; overridden {
				continue
			}
			val := r.rewriteClusterLocal(pod.Namespace, ev.Value)
			env = append(env, ev.Name+"="+val)
		}
	}
	for k, v := range target.Env {
		if childPort > 0 && k == "PORT" {
			continue
		}
		if _, overridden := allocEnvPorts[k]; overridden {
			continue
		}
		env = append(env, k+"="+r.rewriteClusterLocal(pod.Namespace, v))
	}
	if childPort > 0 {
		// Force allocated host PORT last so NodePort forwarding always reaches childPort.
		env = append(env, "PORT="+strconv.Itoa(childPort))
	}
	if len(allocEnvPorts) > 0 {
		keys := make([]string, 0, len(allocEnvPorts))
		for k := range allocEnvPorts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			env = append(env, k+"="+strconv.Itoa(allocEnvPorts[k]))
		}
	}
	cmd.Env = env

	buf := &bytes.Buffer{}
	cmd.Stdout = buf
	cmd.Stderr = buf

	if err := cmd.Start(); err != nil {
		pcancel()
		_ = proxy.Close()
		return r.failPod(ctx, pod, "StartError", err.Error())
	}
	pgid, _ := syscall.Getpgid(cmd.Process.Pid)
	ejName := pod.Labels["compute.nutgraf.in/ephemeraljob-name"]

	r.mu.Lock()
	podLabels := copyMap(pod.Labels)
	delete(r.exited, key)
	r.procs[key] = &runningProc{cmd: cmd, pgid: pgid, proxy: proxy, workspace: wsDir, port: childPort, localPorts: proxyLocalPorts, ejName: ejName, isApp: isApp, labels: podLabels, cancel: pcancel}
	r.logs[key] = buf
	r.mu.Unlock()

	if childPort > 0 {
		r.syncMatchingServices(ctx, pod.Namespace, podLabels, childPort)
	}

	if childPort > 0 && !isApp {
		probePath := ""
		if workload.ReadinessProbe != nil && workload.ReadinessProbe.HTTPGet != nil {
			probePath = workload.ReadinessProbe.HTTPGet.Path
		}
		waitChildReady(ctx, childPort, probePath, 20*time.Second)
	}

	// Update Pod status -> Running & Ready
	now := metav1.Now()
	pod.Status.Phase = corev1.PodRunning
	pod.Status.PodIP = "127.0.0.1"
	pod.Status.HostIP = "127.0.0.1"
	pod.Status.StartTime = &now
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: corev1.PodReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
		{Type: corev1.ContainersReady, Status: corev1.ConditionTrue, LastTransitionTime: now},
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:    workload.Name,
		Ready:   true,
		Started: ptrBool(true),
		State:   corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}},
	}}
	if err := r.Client.Status().Update(ctx, pod); err != nil {
		return client.IgnoreNotFound(err)
	}

	if r.Events != nil {
		r.Events.Record(EventRecord{
			Kind:      "workload",
			Namespace: pod.Namespace,
			Pod:       pod.Name,
			Message:   fmt.Sprintf("started process pid=%d for image=%s", cmd.Process.Pid, workload.Image),
		})
	}

	go r.waitProcess(key, pod.Namespace, pod.Name, workload.Name, cmd)
	return nil
}

func (r *PodRunner) waitProcess(key, ns, name, containerName string, cmd *exec.Cmd) {
	waitErr := cmd.Wait()
	exitCode := 0
	if waitErr != nil {
		exitCode = 1
		if ee, ok := waitErr.(*exec.ExitError); ok {
			exitCode = ee.ExitCode()
		}
	}
	r.mu.Lock()
	r.exited[key] = exitCode
	rp := r.procs[key]
	if rp != nil {
		_ = rp.proxy.Close()
		rp.cancel()
		delete(r.procs, key)
	}
	r.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var pod corev1.Pod
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, &pod); err != nil {
		return
	}
	if !pod.DeletionTimestamp.IsZero() {
		return
	}
	now := metav1.Now()
	code32 := int32(exitCode)
	pod.Status.Phase = corev1.PodSucceeded
	reason := "Completed"
	if waitErr != nil {
		pod.Status.Phase = corev1.PodFailed
		reason = "Error"
	}
	pod.Status.Conditions = []corev1.PodCondition{
		{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: reason},
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  containerName,
		Ready: false,
		State: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{
				ExitCode:   code32,
				Reason:     reason,
				FinishedAt: now,
			},
		},
	}}
	_ = r.Client.Status().Update(ctx, &pod)
	if r.Events != nil {
		r.Events.Record(EventRecord{
			Kind:      "workload",
			Namespace: ns,
			Pod:       name,
			Message:   fmt.Sprintf("process exited code=%d", exitCode),
		})
	}
}

func (r *PodRunner) failPod(ctx context.Context, pod *corev1.Pod, reason, msg string) error {
	now := metav1.Now()
	pod.Status.Phase = corev1.PodFailed
	pod.Status.Reason = reason
	pod.Status.Message = msg
	pod.Status.Conditions = []corev1.PodCondition{{
		Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: now, Reason: reason, Message: msg,
	}}
	if err := r.Client.Status().Update(ctx, pod); err != nil {
		return client.IgnoreNotFound(err)
	}
	if r.Events != nil {
		r.Events.Record(EventRecord{
			Kind:      "workload",
			Namespace: pod.Namespace,
			Pod:       pod.Name,
			Message:   fmt.Sprintf("%s: %s", reason, msg),
		})
	}
	return nil
}

func (r *PodRunner) stopProc(key string) {
	r.mu.Lock()
	rp := r.procs[key]
	if rp != nil {
		delete(r.procs, key)
	}
	r.mu.Unlock()
	if rp == nil {
		return
	}
	if rp.pgid > 0 {
		_ = syscall.Kill(-rp.pgid, syscall.SIGKILL)
	} else if rp.cmd != nil && rp.cmd.Process != nil {
		_ = rp.cmd.Process.Kill()
	}
	_ = rp.proxy.Close()
	rp.cancel()
}

// StopAll terminates every running workload process cleanly.
func (r *PodRunner) StopAll() {
	r.mu.Lock()
	keys := make([]string, 0, len(r.procs))
	for k := range r.procs {
		keys = append(keys, k)
	}
	r.mu.Unlock()
	for _, k := range keys {
		r.stopProc(k)
	}
}

// ActiveCount returns the number of currently running non-app child sandbox processes.
func (r *PodRunner) ActiveCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, rp := range r.procs {
		if !rp.isApp {
			n++
		}
	}
	return n
}

// ActiveAppNames returns sorted keys of currently running consumer app pods.
func (r *PodRunner) ActiveAppNames() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for k, rp := range r.procs {
		if rp.isApp {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// SetImageMap updates the resolved imageMap used when launching EphemeralJob pods.
func (r *PodRunner) SetImageMap(m map[string]ImageTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ImageMap = m
}

// RegisterAppPod binds an explicit execution target and pre-allocated host ports for a declared consumer app pod.
func (r *PodRunner) RegisterAppPod(ns, podName string, target ImageTarget, primaryPort int, localPorts []int, portEnvs map[string]int) {
	key := ns + "/" + podName
	r.mu.Lock()
	defer r.mu.Unlock()
	r.appTargets[key] = target
	if primaryPort > 0 {
		r.appPrimaryPorts[key] = primaryPort
	}
	if len(localPorts) > 0 {
		cp := make([]int, len(localPorts))
		copy(cp, localPorts)
		r.appLocalPortList[key] = cp
	}
	if len(portEnvs) > 0 {
		cp := make(map[string]int, len(portEnvs))
		for k, v := range portEnvs {
			cp[k] = v
		}
		r.appPortEnvMap[key] = cp
	}
}

// RegisterServiceEndpoint maps a Kubernetes Service namespace/name and port to a loopback host:port.
func (r *PodRunner) RegisterServiceEndpoint(ns, svcName string, port int32, targetAddr string, internal bool) {
	skey := ns + "/" + svcName
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.svcEndpoints[skey] == nil {
		r.svcEndpoints[skey] = map[int32]serviceEndpoint{}
	}
	ep := serviceEndpoint{TargetAddr: targetAddr, Internal: internal}
	r.svcEndpoints[skey][port] = ep
	if _, exists := r.svcEndpoints[skey][0]; !exists && !internal {
		r.svcEndpoints[skey][0] = ep
	}
}

// ExitCode returns (code, true) if ns/pod has exited.
func (r *PodRunner) ExitCode(ns, podName string) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	code, ok := r.exited[ns+"/"+podName]
	return code, ok
}

// Logs returns captured stdout+stderr for ns/pod.
func (r *PodRunner) Logs(ns, pod string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b := r.logs[ns+"/"+pod]; b != nil {
		return b.String()
	}
	return ""
}

// AllocatedPort returns the primary host loopback PORT assigned to ns/pod, or 0.
func (r *PodRunner) AllocatedPort(ns, pod string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rp := r.procs[ns+"/"+pod]; rp != nil {
		return rp.port
	}
	return 0
}

func (r *PodRunner) resolveImage(image string) (ImageTarget, bool) {
	if t, ok := r.ImageMap[image]; ok && len(t.Command) > 0 {
		return t, true
	}
	if repo, _, hasDigest := strings.Cut(image, "@"); hasDigest {
		if t, ok := r.ImageMap[repo]; ok && len(t.Command) > 0 {
			return t, true
		}
	}
	return ImageTarget{}, false
}

func selectWorkloadContainer(pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == "workload" {
			return &pod.Spec.Containers[i]
		}
	}
	if len(pod.Spec.Containers) > 0 {
		return &pod.Spec.Containers[0]
	}
	return nil
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func setJobCondition(job *batchv1.Job, t batchv1.JobConditionType, status corev1.ConditionStatus, reason, msg string) {
	now := metav1.Now()
	cond := batchv1.JobCondition{Type: t, Status: status, LastProbeTime: now, LastTransitionTime: now, Reason: reason, Message: msg}
	for i := range job.Status.Conditions {
		if job.Status.Conditions[i].Type == t {
			job.Status.Conditions[i] = cond
			return
		}
	}
	job.Status.Conditions = append(job.Status.Conditions, cond)
}

func ptrBool(b bool) *bool { return &b }

func (r *PodRunner) reconcileService(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	skey := req.Namespace + "/" + req.Name
	var svc corev1.Service
	if err := r.Client.Get(ctx, req.NamespacedName, &svc); err != nil {
		if apierrors.IsNotFound(err) {
			r.stopForward(skey)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !svc.DeletionTimestamp.IsZero() || len(svc.Spec.Ports) == 0 || svc.Spec.Ports[0].NodePort == 0 {
		r.stopForward(skey)
		return ctrl.Result{}, nil
	}
	if len(svc.Spec.Selector) == 0 {
		return ctrl.Result{}, nil
	}
	r.mu.Lock()
	targetPort := 0
	for _, rp := range r.procs {
		if rp.port > 0 && labelsMatchSelector(rp.labels, svc.Spec.Selector) {
			targetPort = rp.port
			break
		}
	}
	r.mu.Unlock()
	if targetPort > 0 {
		_ = r.ensureForward(skey, svc.Spec.Ports[0].NodePort, fmt.Sprintf("127.0.0.1:%d", targetPort))
	}
	return ctrl.Result{}, nil
}

func (r *PodRunner) syncMatchingServices(ctx context.Context, ns string, podLabels map[string]string, childPort int) {
	var svcs corev1.ServiceList
	if err := r.Client.List(ctx, &svcs, client.InNamespace(ns)); err != nil {
		return
	}
	for i := range svcs.Items {
		svc := &svcs.Items[i]
		if len(svc.Spec.Selector) > 0 && labelsMatchSelector(podLabels, svc.Spec.Selector) && len(svc.Spec.Ports) > 0 && svc.Spec.Ports[0].NodePort > 0 {
			_ = r.ensureForward(svc.Namespace+"/"+svc.Name, svc.Spec.Ports[0].NodePort, fmt.Sprintf("127.0.0.1:%d", childPort))
		}
	}
}

func labelsMatchSelector(labels, selector map[string]string) bool {
	if len(labels) == 0 || len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func (r *PodRunner) ensureForward(skey string, nodePort int32, target string) error {
	r.mu.Lock()
	if cur, ok := r.forwards[skey]; ok && cur.nodePort == nodePort && cur.target == target {
		r.mu.Unlock()
		return nil
	}
	if cur, ok := r.forwards[skey]; ok {
		_ = cur.ln.Close()
		delete(r.forwards, skey)
	}
	ln, actualPort, err := ListenAvailablePort("127.0.0.1", int(nodePort), nil, os.Stderr)
	if err != nil {
		r.mu.Unlock()
		return err
	}
	r.forwards[skey] = &nodePortForward{nodePort: int32(actualPort), target: target, ln: ln}
	r.mu.Unlock()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(src net.Conn) {
				defer src.Close()
				dst, err := net.DialTimeout("tcp", target, 3*time.Second)
				if err != nil {
					return
				}
				defer dst.Close()
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _, _ = io.Copy(dst, src) }()
				go func() { defer wg.Done(); _, _ = io.Copy(src, dst) }()
				wg.Wait()
			}(c)
		}
	}()
	return nil
}

func (r *PodRunner) stopForward(skey string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.forwards[skey]; ok {
		_ = cur.ln.Close()
		delete(r.forwards, skey)
	}
}

func (r *PodRunner) allocatePodLocalPorts(pod *corev1.Pod, workload *corev1.Container, target ImageTarget) (int, map[string]int, []int) {
	key := pod.Namespace + "/" + pod.Name
	r.mu.Lock()
	defer r.mu.Unlock()

	if fixedPrimary, hasApp := r.appPrimaryPorts[key]; hasApp || len(r.appLocalPortList[key]) > 0 {
		allocEnv := make(map[string]int, len(r.appPortEnvMap[key]))
		for k, v := range r.appPortEnvMap[key] {
			allocEnv[k] = v
		}
		localList := make([]int, 0, len(r.appLocalPortList[key]))
		for _, p := range r.appLocalPortList[key] {
			if p > 0 && (r.NetGuard == nil || !r.NetGuard.isPortDenied(p)) {
				localList = append(localList, p)
			}
		}
		return fixedPrimary, allocEnv, localList
	}

	used := map[int]bool{}
	for _, rp := range r.procs {
		if rp.port > 0 {
			used[rp.port] = true
		}
		for _, p := range rp.localPorts {
			if p > 0 {
				used[p] = true
			}
		}
	}
	allocUnique := func() int {
		for i := 0; i < 32; i++ {
			p, err := allocFreePort()
			if err != nil {
				return 0
			}
			if !used[p] && (r.NetGuard == nil || !r.NetGuard.isPortDenied(p)) {
				used[p] = true
				return p
			}
		}
		return 0
	}

	var proxyLocal []int
	seenLocal := map[int]bool{}
	addProxyPort := func(p int) {
		if p > 0 && !seenLocal[p] && (r.NetGuard == nil || !r.NetGuard.isPortDenied(p)) {
			seenLocal[p] = true
			proxyLocal = append(proxyLocal, p)
		}
	}

	childPort := 0
	if len(workload.Ports) > 0 || pod.Labels["compute.nutgraf.in/ephemeraljob-name"] != "" {
		childPort = allocUnique()
		addProxyPort(childPort)
	}

	envValues := map[string]string{}
	for _, ev := range workload.Env {
		envValues[ev.Name] = ev.Value
	}
	for k, v := range target.Env {
		envValues[k] = v
	}
	cmdJoined := strings.Join(target.Command, " ")

	seenEnv := map[string]bool{"PORT": true}
	var envNames []string
	addEnvName := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || seenEnv[name] {
			return
		}
		seenEnv[name] = true
		envNames = append(envNames, name)
	}

	for _, name := range target.LocalPortEnvs {
		addEnvName(name)
	}
	if envValues["AGENT_SDK_COMPUTER"] == "1" || envValues["AGENT_SDK_COMPUTER_DIR"] != "" || envValues["COMPUTER_APP_PORT"] != "" || strings.Contains(cmdJoined, "AGENT_SDK_COMPUTER_DIR") {
		addEnvName("COMPUTER_APP_PORT")
	}
	if _, hasAppPort := envValues["APP_SERVER_PORT"]; hasAppPort || strings.Contains(cmdJoined, "APP_SERVER_PORT") {
		addEnvName("APP_SERVER_PORT")
	}

	allocEnvPorts := make(map[string]int, len(envNames))
	for _, name := range envNames {
		if p := allocUnique(); p > 0 {
			allocEnvPorts[name] = p
			addProxyPort(p)
		}
	}
	for _, p := range target.LocalPorts {
		addProxyPort(p)
	}
	return childPort, allocEnvPorts, proxyLocal
}

func allocFreePort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}

func waitChildReady(ctx context.Context, port int, probePath string, timeout time.Duration) {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 800 * time.Millisecond}
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return
		}
		if probePath != "" {
			resp, err := client.Get("http://" + addr + probePath)
			if err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					return
				}
			}
		} else {
			c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
			if err == nil {
				_ = c.Close()
				return
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func extractProjectedTokenAudience(pod *corev1.Pod) string {
	for _, v := range pod.Spec.Volumes {
		if v.Projected == nil {
			continue
		}
		for _, src := range v.Projected.Sources {
			if src.ServiceAccountToken != nil && src.ServiceAccountToken.Audience != "" {
				return src.ServiceAccountToken.Audience
			}
		}
	}
	return "kakt-gateway"
}

// ResolveClusterURL resolves an in-cluster Service URL (<svc>, <svc>.<ns>, or
// <svc>.<ns>.svc.cluster.local) to its loopback host:port registered from K8s
// Services and declared consumer apps. Refuses undeclared services and internal-only ports.
func (r *PodRunner) ResolveClusterURL(defaultNS, raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("invalid URL %q", raw)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	svc, ns, isCluster := parseClusterServiceHost(host, defaultNS)
	if !isCluster {
		return raw, nil
	}
	portNum := int32(0)
	if pStr := u.Port(); pStr != "" {
		p, pErr := strconv.Atoi(pStr)
		if pErr != nil || p <= 0 || p > 65535 {
			return "", fmt.Errorf("invalid port in cluster URL %q", raw)
		}
		portNum = int32(p)
	} else if u.Scheme == "https" || u.Scheme == "wss" {
		portNum = 443
	} else if u.Scheme == "http" || u.Scheme == "ws" {
		portNum = 80
	}

	r.mu.Lock()
	ports := r.svcEndpoints[ns+"/"+svc]
	var ep serviceEndpoint
	var ok bool
	if len(ports) > 0 {
		ep, ok = ports[portNum]
		if !ok && portNum == 0 {
			ep, ok = ports[0]
		}
	}
	r.mu.Unlock()
	if !ok && r.Client != nil {
		// Fall back to looking up live K8s Service + matching running workload pod.
		var ksvc corev1.Service
		if gErr := r.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: svc}, &ksvc); gErr == nil {
			resolvedAddr := r.resolveLiveServiceAddr(&ksvc, portNum)
			if resolvedAddr != "" {
				ep = serviceEndpoint{TargetAddr: resolvedAddr}
				ok = true
			}
		}
	}
	if !ok {
		return "", fmt.Errorf("undeclared in-cluster service %s/%s port %d", ns, svc, portNum)
	}
	if ep.Internal {
		return "", fmt.Errorf("in-cluster service %s/%s port %d is marked internal-only", ns, svc, portNum)
	}
	u.Host = ep.TargetAddr
	return u.String(), nil
}

func (r *PodRunner) resolveLiveServiceAddr(svc *corev1.Service, portNum int32) string {
	if len(svc.Spec.Selector) == 0 {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, rp := range r.procs {
		if rp.port > 0 && labelsMatchSelector(rp.labels, svc.Spec.Selector) {
			if portNum == 0 || len(svc.Spec.Ports) == 0 {
				return fmt.Sprintf("127.0.0.1:%d", rp.port)
			}
			for _, sp := range svc.Spec.Ports {
				if sp.Port == portNum {
					if tp := sp.TargetPort.IntValue(); tp > 0 && tp != int(sp.Port) && len(rp.localPorts) > 0 {
						for _, lp := range rp.localPorts {
							if lp == tp {
								return fmt.Sprintf("127.0.0.1:%d", lp)
							}
						}
					}
					return fmt.Sprintf("127.0.0.1:%d", rp.port)
				}
			}
		}
	}
	return ""
}

func parseClusterServiceHost(host, defaultNS string) (svc, ns string, ok bool) {
	switch {
	case strings.HasSuffix(host, ".svc.cluster.local"):
		base := strings.TrimSuffix(host, ".svc.cluster.local")
		parts := strings.Split(base, ".")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1], true
		}
		if len(parts) == 1 && parts[0] != "" {
			return parts[0], defaultNS, true
		}
	case strings.HasSuffix(host, ".svc"):
		base := strings.TrimSuffix(host, ".svc")
		parts := strings.Split(base, ".")
		if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
			return parts[0], parts[1], true
		}
		if len(parts) == 1 && parts[0] != "" {
			return parts[0], defaultNS, true
		}
	}
	return "", "", false
}

func (r *PodRunner) rewriteClusterLocal(defaultNS, v string) string {
	v = strings.ReplaceAll(v, "host.docker.internal", "127.0.0.1")
	if strings.Contains(v, "://") && (strings.Contains(v, ".svc.cluster.local") || strings.Contains(v, ".svc")) {
		if resolved, err := r.ResolveClusterURL(defaultNS, v); err == nil {
			return resolved
		}
	}
	return v
}
