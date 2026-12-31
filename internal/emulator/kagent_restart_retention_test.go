package emulator

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"google.golang.org/grpc"
	grpcinsecure "google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func waitForCondition(t *testing.T, timeout time.Duration, check func() (bool, string)) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var lastMsg string
	for time.Now().Before(deadline) {
		ok, msg := check()
		if ok {
			return
		}
		lastMsg = msg
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for condition: %s", lastMsg)
}

func TestEnvtestAndRepositoryTokensRetainedAcrossRestart(t *testing.T) {
	// It checks that the kagent endpoints keep their ports too, so it needs the kagent stack.
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	cfg := DefaultConfig()
	cfg.Name = "retain-test"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Capabilities.GitHub = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.GitHub = GitHubConfig{
		AppID: "app-1",
		Orgs:  []GitHubOrgConfig{{Login: "acme-org", InstallationID: 1001}},
		Repositories: []GitHubRepoConfig{
			{Owner: "acme-org", Repo: "biz-r1", InstallationID: 1001, DefaultBranch: "main"},
		},
	}

	emu1, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #1 failed: %v", err)
	}

	ns := emu1.Descriptor.Namespace
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "retained-cm", Namespace: ns},
		Data:       map[string]string{"k": "v"},
	}
	if err := emu1.Client.Create(ctx, cm); err != nil {
		_ = emu1.Stop()
		t.Fatalf("create ConfigMap: %v", err)
	}

	tokCR := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-tok-1", Namespace: ns},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "biz-r1"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "repo-tok-1-secret",
			// Required by the CRD; only the git proxy consults it, and these tests check retention only.
			Authorizer: computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}
	if err := emu1.Client.Create(ctx, tokCR); err != nil {
		_ = emu1.Stop()
		t.Fatalf("create RepositoryToken: %v", err)
	}

	waitForCondition(t, 15*time.Second, func() (bool, string) {
		var cur computev1alpha1.RepositoryToken
		if err := emu1.Client.Get(ctx, client.ObjectKeyFromObject(tokCR), &cur); err != nil {
			return false, err.Error()
		}
		c := meta.FindStatusCondition(cur.Status.Conditions, "Ready")
		if c == nil || c.Status != metav1.ConditionTrue {
			return false, "RepositoryToken not Ready yet"
		}
		return true, ""
	})

	if err := emu1.Stop(); err != nil {
		t.Fatalf("Stop #1 failed: %v", err)
	}
	ep1 := emu1.Descriptor.Endpoints
	cv1 := emu1.Kagent.ControlVirtualURL

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #2 failed: %v", err)
	}
	defer func() { _ = emu2.Stop() }()

	ep2 := emu2.Descriptor.Endpoints
	cv2 := emu2.Kagent.ControlVirtualURL
	for _, check := range []struct {
		name, before, after string
	}{
		{"KagentAPI", ep1.KagentAPI, ep2.KagentAPI},
		{"KagentAteapi", ep1.KagentAteapi, ep2.KagentAteapi},
		{"KagentRouter", ep1.KagentRouter, ep2.KagentRouter},
		{"KagentActorIssuer", ep1.KagentActorIssuer, ep2.KagentActorIssuer},
		{"ControlVirtualURL", cv1, cv2},
		{"GitHubProxy", ep1.GitHubProxy, ep2.GitHubProxy},
		{"OCIRegistry", ep1.OCIRegistry, ep2.OCIRegistry},
		{"S3", ep1.S3, ep2.S3},
		{"Gateway", ep1.Gateway, ep2.Gateway},
		{"OIDCIssuer", ep1.OIDCIssuer, ep2.OIDCIssuer},
	} {
		if check.before == "" || check.before != check.after {
			t.Fatalf("expected %s port stable across restart: before=%q after=%q", check.name, check.before, check.after)
		}
	}

	var gotCM corev1.ConfigMap
	if err := emu2.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "retained-cm"}, &gotCM); err != nil {
		t.Fatalf("expected ConfigMap retained after restart: %v", err)
	}
	if gotCM.Data["k"] != "v" {
		t.Fatalf("unexpected retained ConfigMap data: %+v", gotCM.Data)
	}

	waitForCondition(t, 15*time.Second, func() (bool, string) {
		var cur computev1alpha1.RepositoryToken
		if err := emu2.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "repo-tok-1"}, &cur); err != nil {
			return false, err.Error()
		}
		c := meta.FindStatusCondition(cur.Status.Conditions, "Ready")
		if c == nil || c.Status != metav1.ConditionTrue {
			return false, "retained RepositoryToken not Ready after restart"
		}
		sec, err := emu2.Clientset.CoreV1().Secrets(ns).Get(ctx, "repo-tok-1-secret", metav1.GetOptions{})
		if err != nil {
			return false, err.Error()
		}
		if len(sec.Data["token"]) == 0 {
			return false, "secret token empty"
		}
		return true, ""
	})
}

func TestKagentResourcesRetainedAcrossRestart(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	actorBin := compileTestGoActorBinary(t)
	digestImg := "registry.local/test/byo-harness@sha256:" + strings.Repeat("c", 64)

	cfg := DefaultConfig()
	cfg.Name = "retain-kagent"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Capabilities.GitHub = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"workspaces"}}
	cfg.GitHub = GitHubConfig{
		AppID: "app-1",
		Orgs:  []GitHubOrgConfig{{Login: "acme-org", InstallationID: 1001}},
		Repositories: []GitHubRepoConfig{
			{Owner: "acme-org", Repo: "biz-r1", InstallationID: 1001, DefaultBranch: "main"},
		},
	}
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {Command: []string{actorBin}},
	}

	emu1, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #1 failed: %v", err)
	}

	ns := emu1.Descriptor.Namespace
	packRef := pushTestOCIPack(t, emu1.OCIRegistry.URL(), "packs/demo", map[string]string{
		"pack/PROMPT.md": "# Test Pack Prompt",
	})

	egressGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "EgressPolicy"}
	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu1.Client.Create(ctx, u); err != nil {
			_ = emu1.Stop()
			t.Fatalf("creating %s: %v", gvk.Kind, err)
		}
	}

	createCR(egressGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "EgressPolicy",
		"metadata":   map[string]any{"name": "demo-egress", "namespace": ns},
		"spec": map[string]any{
			"destinations": []any{
				map[string]any{"origin": "https://example.com"},
			},
		},
	})
	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "byo-v2", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"workload": map[string]any{
				"image":   digestImg,
				"command": []any{"test-actor"},
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://workspaces/snapshots"},
			},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "demo-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Retained demo template",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{"oci": packRef},
				},
			},
		},
	})
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "demo-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef":       map[string]any{"name": "byo-v2"},
			"template":         map[string]any{"ref": map[string]any{"name": "demo-tpl"}},
			"egressPolicyRefs": []any{map[string]any{"name": "demo-egress"}},
		},
	})

	tokCR := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "repo-tok-1", Namespace: ns},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "biz-r1"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "repo-tok-1-secret",
			// Required by the CRD; only the git proxy consults it, and these tests check retention only.
			Authorizer: computev1alpha1.RepositoryTokenAuthorizer{StoreID: "store", ModelID: "model"},
		},
	}
	if err := emu1.Client.Create(ctx, tokCR); err != nil {
		_ = emu1.Stop()
		t.Fatalf("create RepositoryToken: %v", err)
	}

	checkReady := func(c client.Client, gvk schema.GroupVersionKind, name string) (bool, string) {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		if err := c.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, u); err != nil {
			return false, err.Error()
		}
		conds, found, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
		if !found || len(conds) == 0 {
			return false, gvk.Kind + " has no status.conditions yet"
		}
		for _, item := range conds {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if m["type"] == "Ready" {
				if m["status"] == "True" {
					return true, ""
				}
				return false, gvk.Kind + " Ready=" + strings.TrimSpace(toString(m["status"])) + " reason=" + toString(m["reason"])
			}
		}
		return false, gvk.Kind + " missing Ready condition"
	}

	waitForCondition(t, 30*time.Second, func() (bool, string) {
		if ok, msg := checkReady(emu1.Client, agentGVK, "demo-agent"); !ok {
			return false, msg
		}
		var cur computev1alpha1.RepositoryToken
		if err := emu1.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "repo-tok-1"}, &cur); err != nil {
			return false, err.Error()
		}
		c := meta.FindStatusCondition(cur.Status.Conditions, "Ready")
		if c == nil || c.Status != metav1.ConditionTrue {
			return false, "RepositoryToken not Ready"
		}
		return true, ""
	})

	if err := emu1.Stop(); err != nil {
		t.Fatalf("Stop #1 failed: %v", err)
	}
	ep1 := emu1.Descriptor.Endpoints
	cv1 := emu1.Kagent.ControlVirtualURL

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #2 failed: %v", err)
	}
	defer func() { _ = emu2.Stop() }()

	ep2 := emu2.Descriptor.Endpoints
	cv2 := emu2.Kagent.ControlVirtualURL
	for _, check := range []struct {
		name, before, after string
	}{
		{"KagentAPI", ep1.KagentAPI, ep2.KagentAPI},
		{"KagentAteapi", ep1.KagentAteapi, ep2.KagentAteapi},
		{"KagentRouter", ep1.KagentRouter, ep2.KagentRouter},
		{"KagentActorIssuer", ep1.KagentActorIssuer, ep2.KagentActorIssuer},
		{"ControlVirtualURL", cv1, cv2},
		{"GitHubProxy", ep1.GitHubProxy, ep2.GitHubProxy},
		{"OCIRegistry", ep1.OCIRegistry, ep2.OCIRegistry},
		{"S3", ep1.S3, ep2.S3},
		{"Gateway", ep1.Gateway, ep2.Gateway},
		{"OIDCIssuer", ep1.OIDCIssuer, ep2.OIDCIssuer},
	} {
		if check.before == "" || check.before != check.after {
			t.Fatalf("expected %s port stable across restart: before=%q after=%q", check.name, check.before, check.after)
		}
	}

	// Verify EgressPolicy, Agent, and RepositoryToken are all present and Ready after restart with no Waypoint action.
	waitForCondition(t, 30*time.Second, func() (bool, string) {
		eg := &unstructured.Unstructured{}
		eg.SetGroupVersionKind(egressGVK)
		if err := emu2.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "demo-egress"}, eg); err != nil {
			return false, "EgressPolicy missing: " + err.Error()
		}
		if ok, msg := checkReady(emu2.Client, agentGVK, "demo-agent"); !ok {
			return false, msg
		}
		var cur computev1alpha1.RepositoryToken
		if err := emu2.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "repo-tok-1"}, &cur); err != nil {
			return false, "RepositoryToken missing: " + err.Error()
		}
		c := meta.FindStatusCondition(cur.Status.Conditions, "Ready")
		if c == nil || c.Status != metav1.ConditionTrue {
			return false, "RepositoryToken not Ready after restart"
		}
		return true, ""
	})
}

func toString(v any) string {
	s, _ := v.(string)
	return s
}

func TestKagentInterruptedTurnRecoveryAcrossRestart(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	actorBin := compileTestGoActorBinary(t)
	digestImg := "registry.local/test/byo-harness@sha256:" + strings.Repeat("f", 64)

	cfg := DefaultConfig()
	cfg.Name = "recover-kagent"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"workspaces"}}
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {Command: []string{actorBin}},
	}

	emu1, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #1 failed: %v", err)
	}

	ns := emu1.Descriptor.Namespace
	packRef := pushTestOCIPack(t, emu1.OCIRegistry.URL(), "packs/recover", map[string]string{
		"pack/PROMPT.md": "# Recover Test",
	})

	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu1.Client.Create(ctx, u); err != nil {
			_ = emu1.Stop()
			t.Fatalf("creating %s: %v", gvk.Kind, err)
		}
	}

	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "byo-v2", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"workload": map[string]any{
				"image":   digestImg,
				"command": []any{"test-actor"},
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://workspaces/snapshots"},
			},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "recover-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Interrupted turn recovery test",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{"oci": packRef},
				},
			},
		},
	})
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "recover-agent", "namespace": ns},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "byo-v2"},
			"template":   map[string]any{"ref": map[string]any{"name": "recover-tpl"}},
		},
	})

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		ag := &unstructured.Unstructured{}
		ag.SetGroupVersionKind(agentGVK)
		if err := emu1.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "recover-agent"}, ag); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
		for _, item := range conds {
			m, _ := item.(map[string]any)
			if m["type"] == "Ready" && m["status"] == "True" {
				return true, ""
			}
		}
		return false, "recover-agent not Ready"
	})

	callerTokBytes, err := os.ReadFile(emu1.Descriptor.Endpoints.KagentCallerToken)
	if err != nil {
		_ = emu1.Stop()
		t.Fatalf("read caller token: %v", err)
	}
	kcc, err := grpc.NewClient(
		strings.TrimPrefix(emu1.Descriptor.Endpoints.KagentAPI, "http://"),
		grpc.WithTransportCredentials(grpcinsecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})),
	)
	if err != nil {
		_ = emu1.Stop()
		t.Fatalf("dial kagent API: %v", err)
	}
	callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+strings.TrimSpace(string(callerTokBytes))))

	createSess := func(reqID string) string {
		var reqBytes []byte
		reqBytes = protowire.AppendTag(reqBytes, 5, protowire.BytesType)
		reqBytes = protowire.AppendBytes(reqBytes, encodeResourceRef(ns, "recover-agent"))
		reqBytes = protowire.AppendTag(reqBytes, 3, protowire.BytesType)
		reqBytes = protowire.AppendString(reqBytes, reqID)

		var respBytes []byte
		if err := kcc.Invoke(callCtx, "/kagent.api.v1.SessionService/CreateSession", reqBytes, &respBytes); err != nil {
			t.Fatalf("CreateSession(%s): %v", reqID, err)
		}
		return decodeCreateSessionResponseID(respBytes)
	}

	sidRunning := createSess("sess-running")
	sidSuspended := createSess("sess-suspended")

	actors1, err := emu1.Kagent.bridge.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil || len(actors1.GetActors()) != 2 {
		_ = kcc.Close()
		_ = emu1.Stop()
		t.Fatalf("ListActors: err=%v len=%d", err, len(actors1.GetActors()))
	}
	runningActorName := actors1.GetActors()[0].GetMetadata().GetName()
	suspendedActorName := actors1.GetActors()[1].GetMetadata().GetName()
	if _, err := emu1.Kagent.bridge.ResumeActor(ctx, &ateapipb.ResumeActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: runningActorName},
	}); err != nil {
		_ = kcc.Close()
		_ = emu1.Stop()
		t.Fatalf("ResumeActor: %v", err)
	}

	_ = kcc.Close()
	if err := emu1.Stop(); err != nil {
		t.Fatalf("Stop #1 failed: %v", err)
	}

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start #2 failed: %v", err)
	}
	defer func() { _ = emu2.Stop() }()

	// Verify interrupted RUNNING actor surfaces ACTOR_STATE_CRASHED, while SUSPENDED stays SUSPENDED.
	gotRunning, err := emu2.Kagent.bridge.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: runningActorName},
	})
	if err != nil {
		t.Fatalf("GetActor(running): %v", err)
	}
	if gotRunning.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_CRASHED {
		t.Fatalf("expected interrupted running Actor to be ACTOR_STATE_CRASHED after restart, got %v", gotRunning.GetStatus().GetState())
	}
	gotSuspended, err := emu2.Kagent.bridge.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: suspendedActorName},
	})
	if err != nil {
		t.Fatalf("GetActor(suspended): %v", err)
	}
	if gotSuspended.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		t.Fatalf("expected cleanly suspended Actor to remain ACTOR_STATE_SUSPENDED after restart, got %v", gotSuspended.GetStatus().GetState())
	}

	// Verify RevertSession recovers the crashed Actor back to SUSPENDED and both sessions remain usable.
	callerTokBytes2, err := os.ReadFile(emu2.Descriptor.Endpoints.KagentCallerToken)
	if err != nil {
		t.Fatalf("read caller token #2: %v", err)
	}
	kcc2, err := grpc.NewClient(
		strings.TrimPrefix(emu2.Descriptor.Endpoints.KagentAPI, "http://"),
		grpc.WithTransportCredentials(grpcinsecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})),
	)
	if err != nil {
		t.Fatalf("dial kagent API #2: %v", err)
	}
	defer kcc2.Close()
	callCtx2 := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+strings.TrimSpace(string(callerTokBytes2))))

	for _, sid := range []string{sidRunning, sidSuspended} {
		var reqBytes []byte
		reqBytes = protowire.AppendTag(reqBytes, 1, protowire.BytesType)
		reqBytes = protowire.AppendString(reqBytes, sid)
		var respBytes []byte
		if err := kcc2.Invoke(callCtx2, "/kagent.api.v1.SessionService/RevertSession", reqBytes, &respBytes); err != nil {
			t.Fatalf("RevertSession(%s): %v", sid, err)
		}
	}

	gotRecovered, err := emu2.Kagent.bridge.GetActor(ctx, &ateapipb.GetActorRequest{
		Actor: &ateapipb.ObjectRef{Atespace: ns, Name: runningActorName},
	})
	if err != nil {
		t.Fatalf("GetActor(recovered): %v", err)
	}
	if gotRecovered.GetStatus().GetState() != ateapipb.ActorState_ACTOR_STATE_SUSPENDED {
		t.Fatalf("expected recovered Actor to return to ACTOR_STATE_SUSPENDED, got %v", gotRecovered.GetStatus().GetState())
	}
}
