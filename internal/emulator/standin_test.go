package emulator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestStandInDirectAuthAndControlInspection(t *testing.T) {
	imgRef := "ghcr.io/example/api@sha256:" + strings.Repeat("a", 64)
	cfg := Config{
		Name:      "standin-test",
		Namespace: "test-ns",
		TenantID:  "t1",
		AppID:     "a1",
		Secrets: map[string]map[string]string{
			"ext": {
				"tavily_key": "tvly-live-123",
				"runpod_key": "rpa-live-456",
			},
		},
		StandIns: []HTTPStandInConfig{
			{Name: "tavily", ExpectedKey: "${secret.ext.tavily_key}"},
			{Name: "runpod", ExpectedKey: "${secret.ext.runpod_key}"},
		},
		ImageMap: map[string]ImageTarget{
			imgRef: {Command: []string{"true"}},
		},
		Apps: []AppSpec{
			{
				Name: "api",
				Artifact: AppArtifactSpec{
					Release: imgRef,
					Source:  &AppSourceSpec{Command: []string{"true"}},
				},
				Env: map[string]string{
					"TAVILY_BASE_URL": "${binding.KAKT_STANDIN_TAVILY_URL}",
					"RUNPOD_BASE_URL": "${binding.KAKT_STANDIN_RUNPOD_URL}",
				},
			},
		},
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("ValidateConfig: %v", err)
	}

	vc := VarContext{Secrets: cfg.Secrets}
	set, err := StartStandIns(cfg, vc)
	if err != nil {
		t.Fatalf("StartStandIns: %v", err)
	}
	defer func() { _ = set.Close() }()

	urls := set.URLs()
	env := EnvMap(InstanceDescriptor{
		Name:      cfg.Name,
		Endpoints: Endpoints{StandIns: urls},
	})
	if env["KAKT_STANDIN_TAVILY_URL"] != urls["tavily"] || env["KAKT_STANDIN_RUNPOD_URL"] != urls["runpod"] {
		t.Fatalf("missing KAKT_STANDIN_*_URL env exports: %v", env)
	}

	// Wire control handler to verify /__emu/standins and /__emu/standins/{name}.
	emu := &Emulator{StandIns: set}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /__emu/standins", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{"standIns": emu.StandIns.List()})
	})
	mux.HandleFunc("GET /__emu/standins/{name}", func(w http.ResponseWriter, r *http.Request) {
		st, ok := emu.StandIns.Snapshot(r.PathValue("name"))
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		writeJSONResp(w, http.StatusOK, st)
	})
	ctrlSrv := httptest.NewServer(mux)
	defer ctrlSrv.Close()

	for _, tc := range []struct {
		name string
		key  string
	}{
		{"tavily", "tvly-live-123"},
		{"runpod", "rpa-live-456"},
	} {
		// 1. Missing Authorization -> 401.
		resp, err := http.Get(urls[tc.name] + "/search")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s missing auth: expected 401, got %d", tc.name, resp.StatusCode)
		}

		// 2. Wrong Authorization -> 401.
		reqWrong, _ := http.NewRequest(http.MethodPost, urls[tc.name]+"/v2/run", nil)
		reqWrong.Header.Set("Authorization", "Bearer wrong-key")
		respWrong, err := http.DefaultClient.Do(reqWrong)
		if err != nil {
			t.Fatal(err)
		}
		_ = respWrong.Body.Close()
		if respWrong.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s wrong auth: expected 401, got %d", tc.name, respWrong.StatusCode)
		}

		// 3. Valid Authorization -> 200 and recorded via /__emu/standins/{name}.
		reqOK, _ := http.NewRequest(http.MethodPost, urls[tc.name]+"/search", nil)
		reqOK.Header.Set("Authorization", "Bearer "+tc.key)
		respOK, err := http.DefaultClient.Do(reqOK)
		if err != nil {
			t.Fatal(err)
		}
		_ = respOK.Body.Close()
		if respOK.StatusCode != http.StatusOK {
			t.Fatalf("%s valid auth: expected 200, got %d", tc.name, respOK.StatusCode)
		}

		inspectResp, err := http.Get(ctrlSrv.URL + "/__emu/standins/" + tc.name)
		if err != nil {
			t.Fatal(err)
		}
		var st StandInStatus
		_ = json.NewDecoder(inspectResp.Body).Decode(&st)
		_ = inspectResp.Body.Close()
		if st.LastAuthorization != "Bearer "+tc.key || st.LastStatus != http.StatusOK || st.RequestCount != 3 {
			t.Fatalf("%s unexpected control status: %+v", tc.name, st)
		}
	}

	// ApplyConfig updates expected key while preserving bound URL.
	cfg.Secrets["ext"]["tavily_key"] = "tvly-rotated-999"
	if err := set.ApplyConfig(cfg, VarContext{Secrets: cfg.Secrets}); err != nil {
		t.Fatalf("ApplyConfig: %v", err)
	}
	if set.URLs()["tavily"] != urls["tavily"] {
		t.Fatalf("expected stand-in URL to stay stable across ApplyConfig")
	}
	reqRot, _ := http.NewRequest(http.MethodGet, urls["tavily"]+"/search", nil)
	reqRot.Header.Set("Authorization", "Bearer tvly-rotated-999")
	respRot, err := http.DefaultClient.Do(reqRot)
	if err != nil {
		t.Fatal(err)
	}
	_ = respRot.Body.Close()
	if respRot.StatusCode != http.StatusOK {
		t.Fatalf("expected rotated key to succeed with 200, got %d", respRot.StatusCode)
	}
}

func TestStandInViaActorEgressPolicyInjection(t *testing.T) {
	ctx := context.Background()
	fakeK8s := fake.NewSimpleClientset(
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "tavily-sec", Namespace: "test-ns"},
			Data:       map[string][]byte{"key": []byte("tvly-secret-injected")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "runpod-sec", Namespace: "test-ns"},
			Data:       map[string][]byte{"key": []byte("rpa-secret-injected")},
		},
	)
	cfg := Config{
		Name:      "standin-egress",
		Namespace: "test-ns",
		StandIns: []HTTPStandInConfig{
			{Name: "tavily", ExpectedKey: "tvly-secret-injected"},
			{Name: "runpod", ExpectedKey: "rpa-secret-injected"},
		},
	}
	set, err := StartStandIns(cfg, VarContext{})
	if err != nil {
		t.Fatalf("StartStandIns: %v", err)
	}
	defer func() { _ = set.Close() }()

	urls := set.URLs()
	tavilyU, _ := url.Parse(urls["tavily"])
	runpodU, _ := url.Parse(urls["runpod"])

	tavilyPort, _ := strconv.Atoi(tavilyU.Port())
	runpodPort, _ := strconv.Atoi(runpodU.Port())

	sup := &KagentSupervisor{
		Namespace: "test-ns",
		clientset: fakeK8s,
		pki:       &LocalPKI{},
		dir:       t.TempDir(),
	}
	bridge := newAteapiBridge(sup)
	bridge.actors[keyNSName("test-ns", "actor-1")] = &ateActorRecord{
		Proto: &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "actor-1", Uid: "uid-1"},
		},
	}

	pol := &ateapipb.EgressPolicy{
		Metadata: &ateapipb.ResourceMetadata{Atespace: "test-ns", Name: "default"},
		Rules: []*ateapipb.EgressRule{
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{"localhost"},
					Ports:     &ateapipb.Ports{Numbers: []int32{int32(tavilyPort)}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{
							{
								Header:        "Authorization",
								Prefix:        "Bearer ",
								CredentialUri: "ate-secret://k8s.io/default/test-ns/tavily-sec/key",
							},
						},
					},
				},
			},
			{
				Http: &ateapipb.HttpRule{
					Hostnames: []string{"localhost"},
					Ports:     &ateapipb.Ports{Numbers: []int32{int32(runpodPort)}},
					Effects: &ateapipb.HttpRuleEffects{
						ReplaceHeaders: []*ateapipb.CredentialHeader{
							{
								Header:        "Authorization",
								Prefix:        "Bearer ",
								CredentialUri: "ate-secret://k8s.io/default/test-ns/runpod-sec/key",
							},
						},
					},
				},
			},
		},
	}
	if _, err := bridge.upsertActorEgressPolicy("test-ns", "actor-1", pol, false); err != nil {
		t.Fatalf("upsertActorEgressPolicy: %v", err)
	}

	proxyAddr, proxySrv, err := bridge.startActorEgressProxy("test-ns", "actor-1", "uid-1")
	if err != nil {
		t.Fatalf("startActorEgressProxy: %v", err)
	}
	defer proxySrv.Close()

	proxyURL, _ := url.Parse(proxyAddr)
	actorClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	for _, tc := range []struct {
		name     string
		port     string
		expected string
	}{
		{"tavily", tavilyU.Port(), "Bearer tvly-secret-injected"},
		{"runpod", runpodU.Port(), "Bearer rpa-secret-injected"},
	} {
		// Actor sends placeholder Authorization; egress proxy injects real Secret key.
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://localhost:"+tc.port+"/search", nil)
		req.Header.Set("Authorization", "Bearer kagent-credential-injected")
		resp, err := actorClient.Do(req)
		if err != nil {
			t.Fatalf("%s actor egress request: %v", tc.name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s expected 200 via egress injection, got %d", tc.name, resp.StatusCode)
		}
		st, ok := set.Snapshot(tc.name)
		if !ok || st.LastAuthorization != tc.expected {
			t.Fatalf("%s stand-in recorded %q, want %q", tc.name, st.LastAuthorization, tc.expected)
		}
	}
}
