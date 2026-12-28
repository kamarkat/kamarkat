package emulator

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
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
	cfg.Capabilities.OpenFGA = true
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

	// The application's authorizer holds the Waypoint role table as relationships (ADR-126 §2); the credentials
	// name its store and model and carry no entitlement.
	storeID, modelID := gitProxyAuthorizer(t, emu, ns)
	authz := computev1alpha1.RepositoryTokenAuthorizer{StoreID: storeID, ModelID: modelID}
	tokens := []*computev1alpha1.RepositoryToken{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-write", Namespace: ns},
			Spec: computev1alpha1.RepositoryTokenSpec{
				Host:        "github",
				Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "proj-a-biz"},
				Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
				SecretName:  "proj-a-biz-write-sec",
				Authorizer:  authz,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-biz-read", Namespace: ns},
			Spec: computev1alpha1.RepositoryTokenSpec{
				Host:        "github",
				Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "proj-a-biz"},
				Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
				SecretName:  "proj-a-biz-read-sec",
				Authorizer:  authz,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-a-app-write", Namespace: ns},
			Spec: computev1alpha1.RepositoryTokenSpec{
				Host:        "github",
				Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "proj-a-app"},
				Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
				SecretName:  "proj-a-app-write-sec",
				Authorizer:  authz,
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "proj-b-biz-read", Namespace: ns},
			Spec: computev1alpha1.RepositoryTokenSpec{
				Host:        "github",
				Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "proj-b-biz"},
				Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
				SecretName:  "proj-b-biz-read-sec",
				Authorizer:  authz,
			},
		},
	}
	for _, tok := range tokens {
		if err := emu.Client.Create(ctx, tok); err != nil {
			t.Fatalf("create RepositoryToken %s: %v", tok.Name, err)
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
			var cur computev1alpha1.RepositoryToken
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
	if code, body := callProxy(readerJWT, "/acme-org/proj-b-biz.git/info/refs?service=git-upload-pack"); code != http.StatusForbidden || !strings.Contains(body, "acme-org/proj-b-biz") || !strings.Contains(body, "is not a reader") {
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

func TestKagentGoldenActorEgressPolicy(t *testing.T) {
	if _, err := ResolveCachedKagentPaths(KagentConfig{}, S3Config{}); err != nil {
		t.Skipf("kagent artifacts not cached (%v); run `kakt emu fetch kagent`", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()

	// Build a small actor binary that exercises HTTPS_PROXY during golden init:
	// 1. GOLDEN_ALLOW_URL must succeed (200 OK) with TLS verified against SSL_CERT_FILE.
	// 2. GOLDEN_DENY_URL must be refused by the egress proxy.
	srcDir := t.TempDir()
	actorSrc := `package main
import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
)
func main() {
	rawURLs, err := os.ReadFile(os.Getenv("GOLDEN_URLS_FILE"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "read GOLDEN_URLS_FILE: %v\n", err)
		os.Exit(2)
	}
	lines := strings.Split(strings.TrimSpace(string(rawURLs)), "\n")
	if len(lines) != 2 {
		fmt.Fprintf(os.Stderr, "expected 2 URLs, got %q\n", string(rawURLs))
		os.Exit(2)
	}
	allowURL, denyURL := strings.TrimSpace(lines[0]), strings.TrimSpace(lines[1])
	caPEM, err := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "read SSL_CERT_FILE: %v\n", err)
		os.Exit(2)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	proxyURL, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil || proxyURL.Host == "" {
		fmt.Fprintf(os.Stderr, "bad HTTPS_PROXY %q: %v\n", os.Getenv("HTTPS_PROXY"), err)
		os.Exit(2)
	}
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}
	resp, err := cl.Get(allowURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "allowed fetch failed: %v\n", err)
		os.Exit(3)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "allowed fetch status=%d\n", resp.StatusCode)
		os.Exit(3)
	}
	if resp2, err2 := cl.Get(denyURL); err2 == nil {
		resp2.Body.Close()
		fmt.Fprintf(os.Stderr, "denied fetch unexpectedly succeeded: %d\n", resp2.StatusCode)
		os.Exit(4)
	}
	readyLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_READYZ_PORT"))
	if err != nil {
		os.Exit(5)
	}
	grpcLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_GRPC_PORT"))
	if err != nil {
		os.Exit(5)
	}
	defer grpcLn.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	_ = http.Serve(readyLn, mux)
}
`
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(actorSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	actorBin := filepath.Join(srcDir, "golden-egress-actor")
	wd, _ := os.Getwd()
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	cmd := exec.Command("go", "build", "-o", actorBin, mainPath)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling golden egress actor: %v\n%s", err, string(out))
	}

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	digestImg := "registry.local/test/golden-egress-harness@sha256:" + strings.Repeat("e", 64)

	cfg := DefaultConfig()
	cfg.Name = "golden-egress-test"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"packs"}}
	urlsFile := filepath.Join(srcDir, "urls.txt")
	cfg.ImageMap = map[string]ImageTarget{
		digestImg: {
			Command: []string{actorBin},
			Env:     map[string]string{"GOLDEN_URLS_FILE": urlsFile},
		},
	}

	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// Start a denied local HTTPS server using the emulator's leaf cert on a port NOT in any EgressPolicy.
	cert, err := tls.LoadX509KeyPair(filepath.Join(stateDir, "pki", "server.crt"), filepath.Join(stateDir, "pki", "server.key"))
	if err != nil {
		t.Fatalf("LoadX509KeyPair: %v", err)
	}
	denyLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("tls.Listen deny: %v", err)
	}
	defer denyLn.Close()
	go func() {
		_ = http.Serve(denyLn, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	}()
	denyPort := denyLn.Addr().(*net.TCPAddr).Port

	// Upload a dummy pack to the S3 bucket (allowed origin).
	caPEM, err := os.ReadFile(EnvMap(emu.Descriptor)["KAKT_CA_BUNDLE"])
	if err != nil {
		t.Fatalf("reading CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	mc, err := minio.New(strings.TrimPrefix(emu.S3.URL, "https://"), &minio.Options{
		Creds:        credentials.NewStaticV4(emu.S3.AccessKeyID, emu.S3.SecretKey, ""),
		Secure:       true,
		Region:       emu.S3.Region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}
	v1Tar := buildTestTarGz(t, map[string]string{"definition.json": `{"name":"demo"}`})
	putInfo, err := mc.PutObject(ctx, "packs", "proj-a/demo/dag.tar.gz", bytes.NewReader(v1Tar), int64(len(v1Tar)), minio.PutObjectOptions{ContentType: "application/gzip"})
	if err != nil {
		t.Fatalf("PutObject: %v", err)
	}

	ns := emu.Descriptor.Namespace
	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("create %s: %v", gvk.Kind, err)
		}
	}
	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	egressGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "EgressPolicy"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	// Start an allowed local HTTPS server using the same leaf cert.
	allowLn, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("tls.Listen allow: %v", err)
	}
	defer allowLn.Close()
	go func() {
		_ = http.Serve(allowLn, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
	}()
	allowPort := allowLn.Addr().(*net.TCPAddr).Port
	allowTestURL := fmt.Sprintf("https://localhost:%d/allowed", allowPort)
	denyURL := fmt.Sprintf("https://localhost:%d/denied", denyPort)
	if err := os.WriteFile(urlsFile, []byte(allowTestURL+"\n"+denyURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "golden-egress-harness", "namespace": ns},
		"spec": map[string]any{
			"byo": map[string]any{},
			"workload": map[string]any{
				"image":   digestImg,
				"command": []any{"golden-egress-actor"},
			},
			"substrate": map[string]any{
				"workerPoolRef":  map[string]any{"name": "default"},
				"snapshotPolicy": map[string]any{"location": "s3://packs/snapshots"},
			},
		},
	})

	createCR(egressGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "EgressPolicy",
		"metadata":   map[string]any{"name": "golden-allow-only", "namespace": ns},
		"spec": map[string]any{
			"destinations": []any{
				map[string]any{"origin": fmt.Sprintf("https://localhost:%d", allowPort)},
				map[string]any{"origin": emu.S3.URL},
			},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "golden-egress-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Golden egress test",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{
						"bucket": map[string]any{
							"s3": map[string]any{
								"endpoint":  emu.S3.URL,
								"bucket":    "packs",
								"key":       "proj-a/demo/dag.tar.gz",
								"versionId": putInfo.VersionID,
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
		"metadata":   map[string]any{"name": "golden-egress-agent", "namespace": ns, "labels": map[string]any{"app-id": "proj-a"}},
		"spec": map[string]any{
			"harnessRef":       map[string]any{"name": "golden-egress-harness"},
			"template":         map[string]any{"ref": map[string]any{"name": "golden-egress-tpl"}},
			"egressPolicyRefs": []any{map[string]any{"name": "golden-allow-only"}},
		},
	})

	waitForCondition(t, 45*time.Second, func() (bool, string) {
		ag := &unstructured.Unstructured{}
		ag.SetGroupVersionKind(agentGVK)
		if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: "golden-egress-agent"}, ag); err != nil {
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
}

func TestKagentActorCloudIdentityAndBucketS3Scope(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Populate a fake developer HOME with host AWS credentials and leaked env vars;
	// neither may be readable or present inside any Actor.
	realCacheDir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	fakeHostHome := t.TempDir()
	fakeCacheParent := filepath.Join(fakeHostHome, "Library", "Caches")
	if err := os.MkdirAll(fakeCacheParent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realCacheDir, "kakt-emu"), filepath.Join(fakeCacheParent, "kakt-emu")); err != nil {
		t.Fatal(err)
	}
	hostAWSDir := filepath.Join(fakeHostHome, ".aws")
	if err := os.MkdirAll(hostAWSDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hostCredFile := filepath.Join(hostAWSDir, "credentials")
	if err := os.WriteFile(hostCredFile, []byte("[default]\naws_access_key_id=AKIAHOSTLEAK\naws_secret_access_key=hostsecret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", fakeHostHome)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAHOSTENVLEAK")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "hostenvsecret")
	t.Setenv("AWS_PROFILE", "prod-admin")

	srcDir := t.TempDir()
	actorSrc := `package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func signTestSigV4(req *http.Request, ak, sk, token, region string) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	req.Header.Set("X-Amz-Security-Token", token)
	req.Header.Set("Amz-Sdk-Invocation-Id", "test-invocation-id")
	canonicalHeaders := fmt.Sprintf("amz-sdk-invocation-id:test-invocation-id\nhost:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\nx-amz-security-token:%s\n", host, payloadHash, amzDate, token)
	signedHeaders := "amz-sdk-invocation-id;host;x-amz-content-sha256;x-amz-date;x-amz-security-token"
	cr := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery, canonicalHeaders, signedHeaders, payloadHash}, "\n")
	crSum := sha256.Sum256([]byte(cr))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	sts := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", amzDate, scope, crSum)
	h := func(k []byte, d string) []byte {
		m := hmac.New(sha256.New, k)
		m.Write([]byte(d))
		return m.Sum(nil)
	}
	kSigning := h(h(h(h([]byte("AWS4"+sk), dateStamp), region), "s3"), "aws4_request")
	sig := fmt.Sprintf("%x", h(kSigning, sts))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", ak, scope, signedHeaders, sig))
}

func main() {
	// 1. Host ~/.aws/credentials must be unreachable (ENOENT) and host AWS env vars must be stripped.
	if _, err := os.ReadFile(os.Getenv("HOST_AWS_CRED_FILE")); err == nil || !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "host credentials unexpectedly readable: %v\n", err)
		os.Exit(2)
	}
	for _, k := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY", "AWS_PROFILE"} {
		if v := os.Getenv(k); v != "" {
			fmt.Fprintf(os.Stderr, "leaked host env %s=%q\n", k, v)
			os.Exit(3)
		}
	}
	if os.Getenv("AWS_EC2_METADATA_DISABLED") != "true" {
		fmt.Fprintf(os.Stderr, "AWS_EC2_METADATA_DISABLED not true\n")
		os.Exit(4)
	}

	caPEM, err := os.ReadFile(os.Getenv("SSL_CERT_FILE"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "read SSL_CERT_FILE: %v\n", err)
		os.Exit(5)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	proxyURL, err := url.Parse(os.Getenv("HTTPS_PROXY"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "parse HTTPS_PROXY: %v\n", err)
		os.Exit(6)
	}
	cl := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		},
	}

	if os.Getenv("EXPECT_S3_GRANT") == "0" {
		if os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI") != "" || os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN") != "" {
			fmt.Fprintf(os.Stderr, "unexpected container credentials env on non-S3 actor\n")
			os.Exit(7)
		}
		urlsRaw, err := os.ReadFile(os.Getenv("S3_URLS_FILE"))
		if err != nil {
			os.Exit(8)
		}
		allowedURL := strings.Split(strings.TrimSpace(string(urlsRaw)), "\n")[0]
		req, _ := http.NewRequest("GET", allowedURL, nil)
		resp, err := cl.Do(req)
		if err != nil {
			fmt.Fprintf(os.Stderr, "non-S3 actor request err: %v\n", err)
			os.Exit(8)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			fmt.Fprintf(os.Stderr, "expected 403 for non-S3 actor, got %d\n", resp.StatusCode)
			os.Exit(9)
		}
	} else {
		urlsRaw, err := os.ReadFile(os.Getenv("S3_URLS_FILE"))
		if err != nil {
			os.Exit(10)
		}
		urlLines := strings.Split(strings.TrimSpace(string(urlsRaw)), "\n")
		allowedURL, deniedURL := urlLines[0], urlLines[1]
		credReq, _ := http.NewRequest("GET", os.Getenv("AWS_CONTAINER_CREDENTIALS_FULL_URI"), nil)
		credReq.Header.Set("Authorization", os.Getenv("AWS_CONTAINER_AUTHORIZATION_TOKEN"))
		credResp, err := (&http.Client{}).Do(credReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "container creds fetch failed: %v\n", err)
			os.Exit(10)
		}
		defer credResp.Body.Close()
		if credResp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "container creds status=%d\n", credResp.StatusCode)
			os.Exit(11)
		}
		var creds struct {
			AccessKeyId     string
			SecretAccessKey string
			Token           string
		}
		if err := json.NewDecoder(credResp.Body).Decode(&creds); err != nil {
			fmt.Fprintf(os.Stderr, "decode container creds: %v\n", err)
			os.Exit(12)
		}

		// Allowed prefix + versionId must succeed (200).
		allowReq, _ := http.NewRequest("GET", allowedURL, nil)
		signTestSigV4(allowReq, creds.AccessKeyId, creds.SecretAccessKey, creds.Token, "us-east-1")
		allowResp, err := cl.Do(allowReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "allowed S3 get failed: %v\n", err)
			os.Exit(13)
		}
		allowResp.Body.Close()
		if allowResp.StatusCode != http.StatusOK {
			fmt.Fprintf(os.Stderr, "expected 200 on allowed prefix, got %d\n", allowResp.StatusCode)
			os.Exit(14)
		}

		// Another project's prefix must be refused (403 AccessDenied).
		denyReq, _ := http.NewRequest("GET", deniedURL, nil)
		signTestSigV4(denyReq, creds.AccessKeyId, creds.SecretAccessKey, creds.Token, "us-east-1")
		denyResp, err := cl.Do(denyReq)
		if err != nil {
			fmt.Fprintf(os.Stderr, "denied S3 get err: %v\n", err)
			os.Exit(15)
		}
		denyBody, _ := io.ReadAll(denyResp.Body)
		denyResp.Body.Close()
		if denyResp.StatusCode != http.StatusForbidden || !strings.Contains(string(denyBody), "AccessDenied") {
			fmt.Fprintf(os.Stderr, "expected 403 AccessDenied for cross-project prefix, got %d: %s\n", denyResp.StatusCode, string(denyBody))
			os.Exit(16)
		}
	}

	readyLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_READYZ_PORT"))
	if err != nil {
		os.Exit(17)
	}
	grpcLn, err := net.Listen("tcp", "127.0.0.1:"+os.Getenv("KAKT_ACTOR_GRPC_PORT"))
	if err != nil {
		os.Exit(18)
	}
	defer grpcLn.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })
	_ = http.Serve(readyLn, mux)
}
`
	mainPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(mainPath, []byte(actorSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	actorBin := filepath.Join(srcDir, "cloud-identity-actor")
	wd, _ := os.Getwd()
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	cmd := exec.Command("go", "build", "-o", actorBin, mainPath)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compiling cloud-identity-actor: %v\n%s", err, string(out))
	}

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	imgNoS3 := "registry.local/test/cloud-id-none@sha256:" + strings.Repeat("a", 64)
	imgWithS3 := "registry.local/test/cloud-id-s3@sha256:" + strings.Repeat("b", 64)

	cfg := DefaultConfig()
	cfg.Name = "cloud-identity-test"
	cfg.Capabilities.Kagent = true
	cfg.Capabilities.S3 = true
	cfg.Capabilities.OCIRegistry = true
	cfg.Kagent.WorkerPoolName = "default"
	cfg.S3 = S3Config{Buckets: []string{"packs"}}
	s3URLsFile := filepath.Join(srcDir, "s3-urls.txt")
	cfg.ImageMap = map[string]ImageTarget{
		imgNoS3:   {Command: []string{actorBin}, Env: map[string]string{"EXPECT_S3_GRANT": "0", "HOST_AWS_CRED_FILE": hostCredFile, "S3_URLS_FILE": s3URLsFile}},
		imgWithS3: {Command: []string{actorBin}, Env: map[string]string{"EXPECT_S3_GRANT": "1", "HOST_AWS_CRED_FILE": hostCredFile, "S3_URLS_FILE": s3URLsFile}},
	}

	emu, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	caPEM, err := os.ReadFile(EnvMap(emu.Descriptor)["KAKT_CA_BUNDLE"])
	if err != nil {
		t.Fatalf("reading CA cert: %v", err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)
	mc, err := minio.New(strings.TrimPrefix(emu.S3.URL, "https://"), &minio.Options{
		Creds:        credentials.NewStaticV4(emu.S3.AccessKeyID, emu.S3.SecretKey, ""),
		Secure:       true,
		Region:       emu.S3.Region,
		BucketLookup: minio.BucketLookupPath,
		Transport:    &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	})
	if err != nil {
		t.Fatalf("minio.New: %v", err)
	}
	tarA := buildTestTarGz(t, map[string]string{"definition.json": `{"name":"demo-a"}`})
	putA, err := mc.PutObject(ctx, "packs", "proj-a/demo/dag.tar.gz", bytes.NewReader(tarA), int64(len(tarA)), minio.PutObjectOptions{ContentType: "application/gzip"})
	if err != nil {
		t.Fatalf("PutObject proj-a: %v", err)
	}
	tarB := buildTestTarGz(t, map[string]string{"definition.json": `{"name":"demo-b"}`})
	if _, err := mc.PutObject(ctx, "packs", "proj-b/other/dag.tar.gz", bytes.NewReader(tarB), int64(len(tarB)), minio.PutObjectOptions{ContentType: "application/gzip"}); err != nil {
		t.Fatalf("PutObject proj-b: %v", err)
	}

	allowedURL := fmt.Sprintf("%s/packs/proj-a/demo/dag.tar.gz?versionId=%s", emu.S3.URL, url.QueryEscape(putA.VersionID))
	deniedURL := fmt.Sprintf("%s/packs/proj-b/other/dag.tar.gz", emu.S3.URL)
	if err := os.WriteFile(s3URLsFile, []byte(allowedURL+"\n"+deniedURL+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ns := emu.Descriptor.Namespace
	createCR := func(gvk schema.GroupVersionKind, obj map[string]any) {
		u := &unstructured.Unstructured{Object: obj}
		u.SetGroupVersionKind(gvk)
		if err := emu.Client.Create(ctx, u); err != nil {
			t.Fatalf("create %s: %v", gvk.Kind, err)
		}
	}
	harnessGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Harness"}
	egressGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "EgressPolicy"}
	tplGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"}
	agentGVK := schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "Agent"}

	createCR(egressGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "EgressPolicy",
		"metadata":   map[string]any{"name": "s3-egress", "namespace": ns},
		"spec": map[string]any{
			"destinations": []any{map[string]any{"origin": emu.S3.URL}},
		},
	})

	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "cloud-id-none-harness", "namespace": ns},
		"spec": map[string]any{
			"byo":       map[string]any{},
			"workload":  map[string]any{"image": imgNoS3, "command": []any{"cloud-identity-actor"}},
			"substrate": map[string]any{"workerPoolRef": map[string]any{"name": "default"}, "snapshotPolicy": map[string]any{"location": "s3://packs/snapshots"}},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "cloud-id-none-tpl", "namespace": ns},
		"spec":       map[string]any{"description": "No S3 source"},
	})
	createCR(agentGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Agent",
		"metadata":   map[string]any{"name": "cloud-id-none-agent", "namespace": ns, "labels": map[string]any{"app-id": "proj-a"}},
		"spec": map[string]any{
			"harnessRef":       map[string]any{"name": "cloud-id-none-harness"},
			"template":         map[string]any{"ref": map[string]any{"name": "cloud-id-none-tpl"}},
			"egressPolicyRefs": []any{map[string]any{"name": "s3-egress"}},
		},
	})

	createCR(harnessGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "Harness",
		"metadata":   map[string]any{"name": "cloud-id-s3-harness", "namespace": ns},
		"spec": map[string]any{
			"byo":       map[string]any{},
			"workload":  map[string]any{"image": imgWithS3, "command": []any{"cloud-identity-actor"}},
			"substrate": map[string]any{"workerPoolRef": map[string]any{"name": "default"}, "snapshotPolicy": map[string]any{"location": "s3://packs/snapshots"}},
		},
	})
	createCR(tplGVK, map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       "AgentTemplate",
		"metadata":   map[string]any{"name": "cloud-id-s3-tpl", "namespace": ns},
		"spec": map[string]any{
			"description": "Scoped S3 source",
			"plugins": []any{
				map[string]any{
					"skills": []any{"demo"},
					"source": map[string]any{
						"bucket": map[string]any{
							"s3": map[string]any{
								"endpoint":  emu.S3.URL,
								"bucket":    "packs",
								"key":       "proj-a/demo/dag.tar.gz",
								"versionId": putA.VersionID,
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
		"metadata":   map[string]any{"name": "cloud-id-s3-agent", "namespace": ns, "labels": map[string]any{"app-id": "proj-a"}},
		"spec": map[string]any{
			"harnessRef":       map[string]any{"name": "cloud-id-s3-harness"},
			"template":         map[string]any{"ref": map[string]any{"name": "cloud-id-s3-tpl"}},
			"egressPolicyRefs": []any{map[string]any{"name": "s3-egress"}},
		},
	})

	for _, agentName := range []string{"cloud-id-none-agent", "cloud-id-s3-agent"} {
		waitForCondition(t, 45*time.Second, func() (bool, string) {
			ag := &unstructured.Unstructured{}
			ag.SetGroupVersionKind(agentGVK)
			if err := emu.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: agentName}, ag); err != nil {
				return false, err.Error()
			}
			conds, _, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
			for _, item := range conds {
				m, _ := item.(map[string]any)
				if m["type"] == "Ready" {
					if m["status"] == "True" {
						return true, ""
					}
					return false, agentName + " Ready=" + toString(m["status"]) + " msg=" + toString(m["message"])
				}
			}
			return false, agentName + " waiting for Ready condition"
		})
	}
}

// gitProxyAuthorizer creates the application's store, a model with the platform's repository contract, and the
// role table's relationships for project A's builder and reader Agents.
func gitProxyAuthorizer(t *testing.T, emu *Emulator, ns string) (string, string) {
	t.Helper()
	base := emu.Descriptor.Endpoints.OpenFGA
	call := func(path string, body any) map[string]any {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, base+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+emu.OpenFGA.Token())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("OpenFGA %s: %v", path, err)
		}
		defer resp.Body.Close()
		out := map[string]any{}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if resp.StatusCode >= 300 {
			t.Fatalf("OpenFGA %s: HTTP %d %v", path, resp.StatusCode, out)
		}
		return out
	}
	store := call("/stores", map[string]any{"name": "app"})["id"].(string)
	direct := []map[string]any{{"type": "kagent_agent"}, {"type": "ate_actor"}}
	model := call("/stores/"+store+"/authorization-models", map[string]any{
		"schema_version": "1.1",
		"type_definitions": []any{
			map[string]any{"type": "kagent_agent"},
			map[string]any{"type": "ate_actor"},
			map[string]any{
				"type": "repository",
				"relations": map[string]any{
					"writer": map[string]any{"this": map[string]any{}},
					"reader": map[string]any{"union": map[string]any{"child": []any{
						map[string]any{"this": map[string]any{}},
						map[string]any{"computedUserset": map[string]any{"relation": "writer"}},
					}}},
				},
				"metadata": map[string]any{"relations": map[string]any{
					"writer": map[string]any{"directly_related_user_types": direct},
					"reader": map[string]any{"directly_related_user_types": direct},
				}},
			},
		},
	})["authorization_model_id"].(string)
	tuple := func(user, rel, obj string) map[string]string {
		return map[string]string{"user": user, "relation": rel, "object": obj}
	}
	call("/stores/"+store+"/write", map[string]any{
		"authorization_model_id": model,
		"writes": map[string]any{"tuple_keys": []any{
			tuple("kagent_agent:"+ns+"/proj-a-builder", "writer", "repository:acme-org/proj-a-biz"),
			tuple("kagent_agent:"+ns+"/proj-a-builder", "writer", "repository:acme-org/proj-a-app"),
			tuple("kagent_agent:"+ns+"/proj-a-reader", "reader", "repository:acme-org/proj-a-biz"),
			tuple("kagent_agent:"+ns+"/proj-a-reader", "writer", "repository:acme-org/proj-a-app"),
		}},
	})
	return store, model
}
