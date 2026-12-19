package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	"google.golang.org/grpc"
	grpcinsecure "google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func buildTestTarGz(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for name, content := range files {
		hdr := &tar.Header{
			Name: name,
			Mode: 0o644,
			Size: int64(len(content)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("tar header %s: %v", name, err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatalf("tar write %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestKagentBucketSourceVersioningAndPrefixEnforcement(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	actorBin := compileTestGoActorBinary(t)
	digestImg := "registry.local/test/byo-harness@sha256:" + strings.Repeat("d", 64)

	cfg := DefaultConfig()
	cfg.Name = "bucket-pack-test"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"packs"}}
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {Command: []string{actorBin}},
	}

	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// Build an S3 client trusting the emulator's CA and enable bucket versioning.
	caPEM, err := os.ReadFile(EnvMap(emu.Descriptor)["KAKT_CA_BUNDLE"])
	if err != nil {
		t.Fatalf("reading CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}
	epHost := strings.TrimPrefix(emu.S3.URL, "https://")
	mc, err := minio.New(epHost, &minio.Options{
		Creds:        credentials.NewStaticV4(emu.S3.AccessKeyID, emu.S3.SecretKey, ""),
		Secure:       true,
		Region:       emu.S3.Region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    tr,
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}

	// Verify versioning is already enabled from creation on both configured and default app buckets.
	verCfg, err := mc.GetBucketVersioning(ctx, "packs")
	if err != nil || verCfg.Status != "Enabled" {
		t.Fatalf("expected versioning Enabled on packs at startup: status=%q err=%v", verCfg.Status, err)
	}

	v1Tar := buildTestTarGz(t, map[string]string{"PROMPT.md": "# Pack Version 1"})
	v1Out, err := mc.PutObject(ctx, "packs", "proj-a/business/c1/dag.tar.gz", bytes.NewReader(v1Tar), int64(len(v1Tar)), minio.PutObjectOptions{ContentType: "application/gzip"})
	if err != nil {
		t.Fatalf("PutObject v1: %v", err)
	}
	v1ID := v1Out.VersionID
	if v1ID == "" {
		t.Fatalf("expected non-empty VersionId from versitygw")
	}

	// Overwrite the same key with v2 before/after Agent registration.
	v2Tar := buildTestTarGz(t, map[string]string{"PROMPT.md": "# Pack Version 2"})
	v2Out, err := mc.PutObject(ctx, "packs", "proj-a/business/c1/dag.tar.gz", bytes.NewReader(v2Tar), int64(len(v2Tar)), minio.PutObjectOptions{ContentType: "application/gzip"})
	if err != nil {
		t.Fatalf("PutObject v2: %v", err)
	}
	if v2Out.VersionID == "" || v2Out.VersionID == v1ID {
		t.Fatalf("expected distinct VersionId for v2, got %q (v1=%q)", v2Out.VersionID, v1ID)
	}

	ns := emu.Descriptor.Namespace
	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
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
				"snapshotPolicy": map[string]any{"location": "s3://packs/snapshots"},
			},
		},
	})

	// 1. AgentTemplate with bucket.s3 pinned to v1ID gives a Ready Agent (no PackArtifact).
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "bucket-tpl-v1", "namespace": ns},
		"spec": map[string]any{
			"description": "Bucket-backed pack v1",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{
						"bucket": map[string]any{
							"s3": map[string]any{
								"endpoint":  emu.S3.URL,
								"bucket":    "packs",
								"key":       "proj-a/business/c1/dag.tar.gz",
								"versionId": v1ID,
								"region":    emu.S3.Region,
							},
						},
					},
				},
			},
		},
	})
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata": map[string]any{
			"name":      "proj-a-agent",
			"namespace": ns,
			"labels":    map[string]any{"app-id": "proj-a"},
		},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "byo-v2"},
			"template":   map[string]any{"ref": map[string]any{"name": "bucket-tpl-v1"}},
		},
	})

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		ag := &unstructured.Unstructured{}
		ag.SetGroupVersionKind(agentGVK)
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "proj-a-agent"}, ag); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
		for _, item := range conds {
			m, _ := item.(map[string]any)
			if m["type"] == "Ready" {
				if m["status"] == "True" {
					return true, ""
				}
				return false, "Ready=" + toString(m["status"]) + " msg=" + toString(m["message"])
			}
		}
		return false, "waiting for Ready condition"
	})

	// 2. Agent pointing at another project's prefix (proj-b/...) reports refusal and never becomes Ready.
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "bucket-tpl-cross", "namespace": ns},
		"spec": map[string]any{
			"description": "Cross-project bucket pack",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{
						"bucket": map[string]any{
							"s3": map[string]any{
								"endpoint":  emu.S3.URL,
								"bucket":    "packs",
								"key":       "proj-b/business/c1/dag.tar.gz",
								"versionId": v1ID,
								"region":    emu.S3.Region,
							},
						},
					},
				},
			},
		},
	})
	// Upload proj-b key so S3 fetch succeeds and the prefix guard is what refuses it.
	if _, err := mc.PutObject(ctx, "packs", "proj-b/business/c1/dag.tar.gz", bytes.NewReader(v1Tar), int64(len(v1Tar)), minio.PutObjectOptions{ContentType: "application/gzip"}); err != nil {
		t.Fatalf("PutObject proj-b: %v", err)
	}
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata": map[string]any{
			"name":      "proj-a-cross-agent",
			"namespace": ns,
			"labels":    map[string]any{"app-id": "proj-a"},
		},
		"spec": map[string]any{
			"harnessRef": map[string]any{"name": "byo-v2"},
			"template":   map[string]any{"ref": map[string]any{"name": "bucket-tpl-cross"}},
		},
	})

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		ag := &unstructured.Unstructured{}
		ag.SetGroupVersionKind(agentGVK)
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "proj-a-cross-agent"}, ag); err != nil {
			return false, err.Error()
		}
		conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
		var msgs []string
		for _, item := range conds {
			m, _ := item.(map[string]any)
			msgs = append(msgs, toString(m["type"])+"="+toString(m["status"])+"("+toString(m["reason"])+":"+toString(m["message"])+")")
			if m["type"] == "Ready" && m["status"] == "False" &&
				(toString(m["reason"]) == "ActorTemplateRejected" || strings.Contains(toString(m["message"]), "outside project prefix")) {
				return true, ""
			}
		}
		return false, "waiting for Ready=False prefix refusal; got: " + strings.Join(msgs, "; ")
	})
}

func TestKagentGitProxyCallerEntitlementEndToEnd(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	actorBin := compileTestGoActorBinary(t)
	digestImg := "registry.local/test/byo-harness@sha256:" + strings.Repeat("e", 64)

	cfg := DefaultConfig()
	cfg.Name = "gitproxy-e2e-test"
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
			{Owner: "acme-org", Repo: "proj-a-biz", InstallationID: 1001, DefaultBranch: "main"},
			{Owner: "acme-org", Repo: "proj-a-app", InstallationID: 1001, DefaultBranch: "main"},
			{Owner: "acme-org", Repo: "proj-b-biz", InstallationID: 1001, DefaultBranch: "main"},
		},
	}
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {Command: []string{actorBin}},
	}

	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	if emu.Descriptor.Endpoints.GitHubProxy == "" {
		t.Fatalf("expected non-empty GitHubProxy endpoint")
	}

	ns := emu.Descriptor.Namespace
	packRef := pushTestOCIPack(t, emu.OCIRegistry.URL(), "packs/git-demo", map[string]string{
		"pack/PROMPT.md": "# Git Proxy Entitlement Demo",
	})

	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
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
		"metadata":   map[string]any{"name": "git-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Git proxy entitlement test",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{"oci": packRef},
				},
			},
		},
	})

	for _, ag := range []struct {
		name   string
		labels map[string]any
	}{
		{"proj-a-builder", map[string]any{"app-id": "proj-a", "pack": "business-builders"}},
		{"proj-a-reader", map[string]any{"app-id": "proj-a", "pack": "channel"}},
	} {
		createCR(agentGVK, map[string]any{
			"apiVersion": "api.kagent.dev/v1alpha3",
			"kind":       "Agent",
			"metadata":   map[string]any{"name": ag.name, "namespace": ns, "labels": ag.labels},
			"spec": map[string]any{
				"harnessRef": map[string]any{"name": "byo-v2"},
				"template":   map[string]any{"ref": map[string]any{"name": "git-tpl"}},
			},
		})
	}

	// Declare GitHubRepoTokens with agentSelector matching the Waypoint role table.
	tokens := []*computev1alpha1.GitHubRepoToken{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-write", Namespace: ns},
			Spec: computev1alpha1.GitHubRepoTokenSpec{
				Repository:    computev1alpha1.GitHubRepoRef{Owner: "acme-org", Name: "proj-a-biz"},
				Permissions:   computev1alpha1.GitHubRepoTokenPermissions{Contents: "write"},
				SecretName:    "proj-a-biz-write-sec",
				AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app-id": "proj-a", "pack": "business-builders"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-read", Namespace: ns},
			Spec: computev1alpha1.GitHubRepoTokenSpec{
				Repository:    computev1alpha1.GitHubRepoRef{Owner: "acme-org", Name: "proj-a-biz"},
				Permissions:   computev1alpha1.GitHubRepoTokenPermissions{Contents: "read"},
				SecretName:    "proj-a-biz-read-sec",
				AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app-id": "proj-a"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-app-write", Namespace: ns},
			Spec: computev1alpha1.GitHubRepoTokenSpec{
				Repository:    computev1alpha1.GitHubRepoRef{Owner: "acme-org", Name: "proj-a-app"},
				Permissions:   computev1alpha1.GitHubRepoTokenPermissions{Contents: "write"},
				SecretName:    "proj-a-app-write-sec",
				AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app-id": "proj-a"}},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-b-biz-read", Namespace: ns},
			Spec: computev1alpha1.GitHubRepoTokenSpec{
				Repository:    computev1alpha1.GitHubRepoRef{Owner: "acme-org", Name: "proj-b-biz"},
				Permissions:   computev1alpha1.GitHubRepoTokenPermissions{Contents: "read"},
				SecretName:    "proj-b-biz-read-sec",
				AgentSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app-id": "proj-b"}},
			},
		},
	}
	for _, tok := range tokens {
		if err := emu.Client.Create(ctx, tok); err != nil {
			t.Fatalf("create GitHubRepoToken %s: %v", tok.Name, err)
		}
	}

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		for _, agName := range []string{"proj-a-builder", "proj-a-reader"} {
			ag := &unstructured.Unstructured{}
			ag.SetGroupVersionKind(agentGVK)
			if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: agName}, ag); err != nil {
				return false, err.Error()
			}
			ready := false
			conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
			for _, item := range conds {
				m, _ := item.(map[string]any)
				if m["type"] == "Ready" && m["status"] == "True" {
					ready = true
					break
				}
			}
			if !ready {
				return false, agName + " not Ready"
			}
		}
		for _, tok := range tokens {
			var cur computev1alpha1.GitHubRepoToken
			if err := emu.Client.Get(ctx, client.ObjectKeyFromObject(tok), &cur); err != nil {
				return false, err.Error()
			}
			c := meta.FindStatusCondition(cur.Status.Conditions, "Ready")
			if c == nil || c.Status != metav1.ConditionTrue {
				return false, tok.Name + " not Ready"
			}
		}
		return true, ""
	})

	// Create one Session per Agent and mint each Actor's JWT.
	callerTokBytes, err := os.ReadFile(emu.Descriptor.Endpoints.KagentCallerToken)
	if err != nil {
		t.Fatalf("read caller token: %v", err)
	}
	kcc, err := grpc.NewClient(
		strings.TrimPrefix(emu.Descriptor.Endpoints.KagentAPI, "http://"),
		grpc.WithTransportCredentials(grpcinsecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(rawBytesCodec{})),
	)
	if err != nil {
		t.Fatalf("dial kagent API: %v", err)
	}
	defer kcc.Close()
	callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+strings.TrimSpace(string(callerTokBytes))))

	createSessionForAgent := func(agentName, reqID string) string {
		var reqBytes []byte
		reqBytes = protowire.AppendTag(reqBytes, 5, protowire.BytesType)
		reqBytes = protowire.AppendBytes(reqBytes, encodeResourceRef(ns, agentName))
		reqBytes = protowire.AppendTag(reqBytes, 3, protowire.BytesType)
		reqBytes = protowire.AppendString(reqBytes, reqID)

		var respBytes []byte
		if err := kcc.Invoke(callCtx, "/kagent.api.v1.SessionService/CreateSession", reqBytes, &respBytes); err != nil {
			t.Fatalf("CreateSession(%s): %v", agentName, err)
		}
		sid := decodeCreateSessionResponseID(respBytes)
		if sid == "" {
			t.Fatalf("empty session ID for %s", agentName)
		}
		return sid
	}

	_ = createSessionForAgent("proj-a-builder", "sess-builder")
	actors1, err := emu.Kagent.bridge.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil || len(actors1.GetActors()) != 1 {
		t.Fatalf("ListActors after builder session: err=%v len=%d", err, len(actors1.GetActors()))
	}
	builderActorName := actors1.GetActors()[0].GetMetadata().GetName()

	_ = createSessionForAgent("proj-a-reader", "sess-reader")
	actorsResp, err := emu.Kagent.bridge.ListActors(ctx, &ateapipb.ListActorsRequest{Atespace: ns})
	if err != nil || len(actorsResp.GetActors()) != 2 {
		t.Fatalf("ListActors after reader session: err=%v len=%d", err, len(actorsResp.GetActors()))
	}

	mintJWT := func(actorName string) string {
		minted, mErr := emu.Kagent.bridge.MintActorJwt(ctx, &ateapipb.MintActorJwtRequest{
			Actor:     &ateapipb.ObjectRef{Atespace: ns, Name: actorName},
			Audiences: []string{"kagent-agent-info"},
		})
		if mErr != nil || minted.GetActorJwt() == "" {
			t.Fatalf("MintActorJwt(%s): err=%v", actorName, mErr)
		}
		return minted.GetActorJwt()
	}

	var builderJWT, readerJWT string
	for _, a := range actorsResp.GetActors() {
		aName := a.GetMetadata().GetName()
		if aName == builderActorName {
			builderJWT = mintJWT(aName)
		} else {
			readerJWT = mintJWT(aName)
		}
	}

	proxyURL := emu.Descriptor.Endpoints.GitHubProxy
	callProxy := func(jwt, path string) (int, string) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxyURL+path, nil)
		if jwt != "" {
			req.Header.Set("Authorization", "Bearer "+jwt)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// Acceptance 1: Project A reader fetching Project B's business repo is refused with entitlement error naming repo.
	if code, body := callProxy(readerJWT, "/acme-org/proj-b-biz.git/info/refs?service=git-upload-pack"); code != http.StatusForbidden || !strings.Contains(body, "acme-org/proj-b-biz") || !strings.Contains(body, "not entitled") {
		t.Fatalf("expected 403 entitlement refusal naming acme-org/proj-b-biz, got %d %q", code, body)
	}
	// Acceptance 2: Project A reader fetches A's business repo (200) and push is refused (403).
	if code, body := callProxy(readerJWT, "/acme-org/proj-a-biz.git/info/refs?service=git-upload-pack"); code != http.StatusOK {
		t.Fatalf("expected 200 reader fetch proj-a-biz, got %d %q", code, body)
	}
	if code, body := callProxy(readerJWT, "/acme-org/proj-a-biz.git/info/refs?service=git-receive-pack"); code != http.StatusForbidden || !strings.Contains(body, "acme-org/proj-a-biz") {
		t.Fatalf("expected 403 reader push proj-a-biz, got %d %q", code, body)
	}
	// Acceptance 3: Project A Business Builders pushes to A's business & app repos (200).
	if code, body := callProxy(builderJWT, "/acme-org/proj-a-biz.git/info/refs?service=git-receive-pack"); code != http.StatusOK {
		t.Fatalf("expected 200 builder push proj-a-biz, got %d %q", code, body)
	}
	if code, body := callProxy(builderJWT, "/acme-org/proj-a-app.git/info/refs?service=git-receive-pack"); code != http.StatusOK {
		t.Fatalf("expected 200 builder push proj-a-app, got %d %q", code, body)
	}
}
