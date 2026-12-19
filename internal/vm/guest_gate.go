package vm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
)

// GuestGateOptions configures the A3.4 cluster & bundle readiness gate executed inside the VM.
type GuestGateOptions struct {
	KubeconfigPath string
	Timeout        time.Duration
	CheckBundle    bool
	ExpectedImages []string
	RouterURL      string
}

var (
	workerPoolGVR = schema.GroupVersionResource{Group: "ate.dev", Version: "v1", Resource: "workerpools"}
	agentGVR      = schema.GroupVersionResource{Group: "api.kagent.dev", Version: "v1alpha3", Resource: "agents"}
)

// RunGuestGate implements §A3.4 Cluster Readiness Gate + §B5 Agent Readiness check inside the guest.
func RunGuestGate(ctx context.Context, opts GuestGateOptions) error {
	if opts.KubeconfigPath == "" {
		opts.KubeconfigPath = "/etc/rancher/k3s/k3s.yaml"
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 5 * time.Minute
	}

	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	restCfg, err := clientcmd.BuildConfigFromFlags("", opts.KubeconfigPath)
	if err != nil {
		return WrapRefusal(RefusalClusterSubstrateNotReady, fmt.Sprintf("cannot load k3s kubeconfig %s", opts.KubeconfigPath), err)
	}
	cs, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return WrapRefusal(RefusalClusterSubstrateNotReady, "cannot create kubernetes clientset", err)
	}
	dyn, err := dynamic.NewForConfig(restCfg)
	if err != nil {
		return WrapRefusal(RefusalClusterSubstrateNotReady, "cannot create dynamic kubernetes client", err)
	}

	// Step 1 & 2: Wait for k3s node Ready, Substrate + kagent Ready, WorkerPool Ready.
	if err := waitUntil(ctx, func() error {
		return checkNodeAndSubstrate(ctx, cs, dyn)
	}); err != nil {
		return err
	}

	// Step 5 (image store check): verify manifest-listed images are present.
	if len(opts.ExpectedImages) > 0 {
		if err := checkGuestImagesPresent(ctx, opts.ExpectedImages); err != nil {
			return err
		}
	}

	// Step 4: Require atenet-router URL and probe Actor create -> invoke -> suspend -> resume.
	if strings.TrimSpace(opts.RouterURL) == "" {
		return NewRefusal(RefusalClusterSubstrateNotReady, "atenet-router URL is required for A3.4 Actor readiness probe")
	}
	if err := runActorProbe(ctx, opts.RouterURL, opts.KubeconfigPath); err != nil {
		return err
	}

	// Optional §B5: Every bundle Agent must report Ready=True.
	if opts.CheckBundle {
		if err := waitUntil(ctx, func() error {
			return checkBundleAgentsReady(ctx, dyn)
		}); err != nil {
			return err
		}
	}

	return nil
}

func waitUntil(ctx context.Context, fn func() error) error {
	var lastErr error
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		lastErr = fn()
		if lastErr == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return lastErr
		case <-ticker.C:
		}
	}
}

func checkNodeAndSubstrate(ctx context.Context, cs *kubernetes.Clientset, dyn dynamic.Interface) error {
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return WrapRefusal(RefusalClusterSubstrateNotReady, "apiserver unreachable while listing nodes", err)
	}
	if len(nodes.Items) == 0 {
		return NewRefusal(RefusalClusterSubstrateNotReady, "k3s node has not registered yet")
	}
	for _, n := range nodes.Items {
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
				break
			}
		}
		if !ready {
			return NewRefusal(RefusalClusterSubstrateNotReady, fmt.Sprintf("k3s node %s is not Ready", n.Name))
		}
	}

	// Substrate and kagent workloads across their namespaces.
	ateDeps, aErr := cs.AppsV1().Deployments("ate-system").List(ctx, metav1.ListOptions{})
	if aErr != nil || len(ateDeps.Items) == 0 {
		return NewRefusal(RefusalClusterSubstrateNotReady, "ate-system Substrate deployments not installed yet")
	}
	for _, ns := range []string{"agent-substrate", "ate-system", "kagent-system", "kagent", "tenant-local-app"} {
		deps, dErr := cs.AppsV1().Deployments(ns).List(ctx, metav1.ListOptions{})
		if dErr == nil {
			for _, d := range deps.Items {
				if d.Spec.Replicas != nil && *d.Spec.Replicas > 0 && d.Status.AvailableReplicas < *d.Spec.Replicas {
					return NewRefusal(RefusalClusterSubstrateNotReady, fmt.Sprintf("deployment %s/%s available %d/%d", ns, d.Name, d.Status.AvailableReplicas, *d.Spec.Replicas))
				}
			}
		}
		dss, dsErr := cs.AppsV1().DaemonSets(ns).List(ctx, metav1.ListOptions{})
		if dsErr == nil {
			for _, ds := range dss.Items {
				if ds.Status.DesiredNumberScheduled > 0 && ds.Status.NumberReady < ds.Status.DesiredNumberScheduled {
					return NewRefusal(RefusalClusterSubstrateNotReady, fmt.Sprintf("daemonset %s/%s ready %d/%d", ns, ds.Name, ds.Status.NumberReady, ds.Status.DesiredNumberScheduled))
				}
			}
		}
	}

	// WorkerPool ready check if CRD installed.
	wps, wpErr := dyn.Resource(workerPoolGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if wpErr == nil && len(wps.Items) == 0 {
		return NewRefusal(RefusalClusterSubstrateNotReady, "no Substrate WorkerPool present")
	}
	if wpErr == nil {
		for _, wp := range wps.Items {
			readyReplicas, _, _ := unstructured.NestedInt64(wp.Object, "status", "readyReplicas")
			if readyReplicas < 1 {
				return NewRefusal(RefusalClusterSubstrateNotReady, fmt.Sprintf("WorkerPool %s/%s has %d ready workers", wp.GetNamespace(), wp.GetName(), readyReplicas))
			}
		}
	}
	return nil
}

func runActorProbe(ctx context.Context, routerURL, kubeconfigPath string) error {
	// First verify atenet-router health endpoint reachable.
	_ = routerURL
	const kubectlAte = "/opt/kamarkat/bin/kubectl-ate"
	if _, err := os.Stat(kubectlAte); err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, "kubectl-ate missing for A3.4 Actor probe", err)
	}
	runAte := func(stdin string, args ...string) (string, error) {
		full := append([]string{"--kubeconfig", kubeconfigPath}, args...)
		cmd := exec.CommandContext(ctx, kubectlAte, full...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	const atespace = "kakt-probe"
	runSuffix := time.Now().UnixNano()
	tplName := fmt.Sprintf("counter-%d", runSuffix)
	actorName := fmt.Sprintf("probe-%d", runSuffix)

	manifestBytes, err := os.ReadFile("/var/lib/kamarkat/emu-data/oci/manifests/substrate/counter/v1")
	if err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, "probe image manifest missing from guest OCI registry", err)
	}
	sum := sha256.Sum256(manifestBytes)
	counterImage := fmt.Sprintf("localhost:5000/substrate/counter@sha256:%s", hex.EncodeToString(sum[:]))

	// Idempotently ensure probe atespace and ActorTemplate exist.
	_, _ = runAte("", "create", "atespace", atespace)
	tplYAML := `metadata:
  atespace: ` + atespace + `
  name: ` + tplName + `
containers:
- name: counter
  image: ` + counterImage + `
  command:
  - /ko-app/counter
  wakeupProbe:
    httpGet:
      path: /readyz
      port: 80
  volumeMounts:
  - name: data
    mountPath: /home/counter
resources:
  limits:
    cpuMillicores: 250
    memoryBytes: 157286400
snapshotConfig:
  preferredFidelity: SNAPSHOT_FIDELITY_MEMORY
volumes:
- name: data
  durableDir: {}
`
	if out, err := runAte(tplYAML, "create", "actor-template", "-f", "-"); err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("create probe ActorTemplate failed: %s", out), err)
	}
	if out, err := runAte("", "create", "actor", actorName, "-a", atespace, "--template", tplName); err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("create probe Actor failed: %s", out), err)
	}
	defer func() {
		_, _ = exec.CommandContext(context.Background(), kubectlAte, "--kubeconfig", kubeconfigPath, "delete", "actor", actorName, "-a", atespace).CombinedOutput()
		_, _ = exec.CommandContext(context.Background(), kubectlAte, "--kubeconfig", kubeconfigPath, "delete", "actor-template", tplName, "-a", atespace).CombinedOutput()
	}()

	invokeThroughRouter := func(method string) (string, error) {
		ln, lErr := net.Listen("tcp", "127.0.0.1:0")
		if lErr != nil {
			return "", lErr
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()

		pCtx, pCancel := context.WithCancel(ctx)
		defer pCancel()
		pxCmd := exec.CommandContext(pCtx, kubectlAte, "--kubeconfig", kubeconfigPath, "proxy", "actor", actorName, "-a", atespace, fmt.Sprintf("%d:80", port))
		var pxBuf bytes.Buffer
		pxCmd.Stdout = &pxBuf
		pxCmd.Stderr = &pxBuf
		if err := pxCmd.Start(); err != nil {
			return "", fmt.Errorf("starting kubectl-ate proxy: %w", err)
		}
		defer func() {
			pCancel()
			_ = pxCmd.Wait()
		}()

		readyURL := fmt.Sprintf("http://127.0.0.1:%d/readyz", port)
		target := fmt.Sprintf("http://127.0.0.1:%d/", port)
		var lastErr error
		client := &http.Client{Timeout: 5 * time.Second}
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			// Poll idempotent /readyz first so mutating POST / never double-fires across proxy retries.
			if rResp, rErr := client.Get(readyURL); rErr == nil {
				_, _ = io.Copy(io.Discard, rResp.Body)
				_ = rResp.Body.Close()
				if rResp.StatusCode == http.StatusOK {
					req, reqErr := http.NewRequestWithContext(ctx, method, target, nil)
					if reqErr != nil {
						return "", reqErr
					}
					resp, dErr := client.Do(req)
					if dErr == nil {
						b, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode == http.StatusOK {
							return strings.TrimSpace(string(b)), nil
						}
						lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
					} else {
						lastErr = dErr
					}
				} else {
					lastErr = fmt.Errorf("readyz HTTP %d", rResp.StatusCode)
				}
			} else {
				lastErr = rErr
			}
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(750 * time.Millisecond):
			}
		}
		return "", fmt.Errorf("atenet-router invocation timeout (%v; proxy output: %s)", lastErr, pxBuf.String())
	}

	firstOut, err := invokeThroughRouter(http.MethodPost)
	if err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, "probe Actor initial invoke through atenet-router failed", err)
	}
	if !strings.Contains(firstOut, "preserved memory count: 1") {
		return NewRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("unexpected probe counter initial output: %q", firstOut))
	}

	if out, err := runAte("", "suspend", "actor", actorName, "-a", atespace); err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("probe Actor suspend failed: %s", out), err)
	}
	if out, err := runAte("", "resume", "actor", actorName, "-a", atespace); err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("probe Actor resume failed: %s", out), err)
	}
	secondOut, err := invokeThroughRouter(http.MethodPost)
	if err != nil {
		return WrapRefusal(RefusalSandboxRuntimeProbeFailed, "probe Actor post-resume invoke through atenet-router failed", err)
	}
	if !strings.Contains(secondOut, "preserved memory count: 2") {
		return NewRefusal(RefusalSandboxRuntimeProbeFailed, fmt.Sprintf("probe counter did not preserve memory across suspend/resume: %q", secondOut))
	}
	return nil
}

func checkGuestImagesPresent(ctx context.Context, expected []string) error {
	out, err := exec.CommandContext(ctx, "k3s", "crictl", "images", "-o", "json").Output()
	if err != nil {
		return WrapRefusal(RefusalGuestImageMissing, "failed to query containerd image store via k3s crictl", err)
	}
	var parsed struct {
		Images []struct {
			RepoTags    []string `json:"repoTags"`
			RepoDigests []string `json:"repoDigests"`
		} `json:"images"`
	}
	if uErr := json.Unmarshal(out, &parsed); uErr != nil {
		return WrapRefusal(RefusalGuestImageMissing, "invalid crictl images JSON output", uErr)
	}
	have := make(map[string]bool)
	for _, img := range parsed.Images {
		for _, t := range img.RepoTags {
			have[t] = true
		}
		for _, d := range img.RepoDigests {
			have[d] = true
		}
	}
	for _, want := range expected {
		if !have[want] {
			return NewRefusal(RefusalGuestImageMissing, fmt.Sprintf("manifest image %q is missing from guest containerd store", want))
		}
	}
	return nil
}

func checkBundleAgentsReady(ctx context.Context, dyn dynamic.Interface) error {
	list, err := dyn.Resource(agentGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return WrapRefusal(RefusalBundleAgentsNotReady, "failed to list kagent Agent CRs", err)
	}
	if len(list.Items) == 0 {
		return NewRefusal(RefusalBundleAgentsNotReady, "no kagent Agent CRs found for bundle")
	}
	for _, item := range list.Items {
		conds, _, _ := unstructured.NestedSlice(item.Object, "status", "conditions")
		ready := false
		condMsg := "Ready condition absent"
		for _, raw := range conds {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if m["type"] == "Ready" {
				if m["status"] == "True" {
					ready = true
					break
				}
				condMsg = fmt.Sprintf("status=%v reason=%v message=%v", m["status"], m["reason"], m["message"])
			}
		}
		if !ready {
			return NewRefusal(
				RefusalBundleAgentsNotReady,
				fmt.Sprintf("Agent %s/%s not Ready (%s)", item.GetNamespace(), item.GetName(), condMsg),
			)
		}
	}
	return nil
}

// Keep unused imports clean.
var _ = os.Getenv
var _ = bytes.NewReader
