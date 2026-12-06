package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"testing"
	"time"
)

func fgaDoJSON(t *testing.T, method, endpoint, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, endpoint, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, endpoint, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &out)
	}
	return resp.StatusCode, out
}

func TestEmulatorOpenFGAIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cfg := DefaultConfig()
	cfg.Name = "test-openfga"
	cfg.Capabilities.OpenFGA = true

	emu, err := Start(ctx, cfg, t.TempDir())
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	if emu.Descriptor.Endpoints.OpenFGA == "" || emu.Descriptor.OpenFGAToken == "" {
		t.Fatalf("expected OpenFGA endpoint and token on descriptor, got %+v", emu.Descriptor)
	}
	envMap := EnvMap(emu.Descriptor)
	if envMap["KAKT_OPENFGA_API_URL"] != emu.Descriptor.Endpoints.OpenFGA ||
		envMap["KAKT_OPENFGA_API_TOKEN"] != emu.Descriptor.OpenFGAToken ||
		envMap["OPENFGA_API_URL"] != emu.Descriptor.Endpoints.OpenFGA ||
		envMap["FGA_API_TOKEN"] != emu.Descriptor.OpenFGAToken ||
		envMap["OPENFGA_MAX_TUPLES_PER_WRITE"] != "100" {
		t.Fatalf("unexpected OpenFGA env bindings: %+v", envMap)
	}

	baseURL := emu.Descriptor.Endpoints.OpenFGA
	tok := emu.Descriptor.OpenFGAToken

	// 1. /healthz works unauthenticated; /stores fails closed without Bearer token
	code, _ := fgaDoJSON(t, http.MethodGet, baseURL+"/healthz", "", nil)
	if code != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %d", code)
	}
	code, _ = fgaDoJSON(t, http.MethodGet, baseURL+"/stores", "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without Bearer token, got %d", code)
	}

	// 2. Sandbox egress must NOT reach OpenFGA (ADR-074 boundary)
	parsedURL, err := url.Parse(baseURL)
	if err != nil {
		t.Fatalf("parse OpenFGA URL: %v", err)
	}
	fgaHost, portStr, _ := net.SplitHostPort(parsedURL.Host)
	fgaPort, _ := strconv.Atoi(portStr)
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, fgaHost, fgaPort); allowed {
		t.Fatalf("expected NetGuard to deny sandbox access to OpenFGA %s:%d", fgaHost, fgaPort)
	}

	// 3. Create store + ADR-074 style authorization model
	code, storeResp := fgaDoJSON(t, http.MethodPost, baseURL+"/stores", tok, map[string]any{
		"name": "sample-authz",
	})
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("CreateStore failed (%d): %+v", code, storeResp)
	}
	storeID, _ := storeResp["id"].(string)
	if storeID == "" {
		t.Fatalf("missing store id in response: %+v", storeResp)
	}

	modelBody := map[string]any{
		"schema_version": "1.1",
		"type_definitions": []any{
			map[string]any{"type": "user"},
			map[string]any{"type": "agent"},
			map[string]any{
				"type": "tenant",
				"relations": map[string]any{
					"owner":  map[string]any{"this": map[string]any{}},
					"member": map[string]any{"union": map[string]any{"child": []any{map[string]any{"this": map[string]any{}}, map[string]any{"computedUserset": map[string]any{"relation": "owner"}}}}},
				},
				"metadata": map[string]any{
					"relations": map[string]any{
						"owner":  map[string]any{"directly_related_user_types": []any{map[string]any{"type": "user"}}},
						"member": map[string]any{"directly_related_user_types": []any{map[string]any{"type": "user"}}},
					},
				},
			},
			map[string]any{
				"type": "project",
				"relations": map[string]any{
					"tenant": map[string]any{"this": map[string]any{}},
					"member": map[string]any{"this": map[string]any{}},
				},
				"metadata": map[string]any{
					"relations": map[string]any{
						"tenant": map[string]any{"directly_related_user_types": []any{map[string]any{"type": "tenant"}}},
						"member": map[string]any{"directly_related_user_types": []any{map[string]any{"type": "user"}, map[string]any{"type": "agent"}}},
					},
				},
			},
		},
	}
	code, modelResp := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/authorization-models", tok, modelBody)
	if code != http.StatusCreated && code != http.StatusOK {
		t.Fatalf("WriteAuthorizationModel failed (%d): %+v", code, modelResp)
	}
	modelID, _ := modelResp["authorization_model_id"].(string)
	if modelID == "" {
		t.Fatalf("missing authorization_model_id: %+v", modelResp)
	}

	// 4. Write tuples and verify Check (HIGHER_CONSISTENCY) + ListObjects
	code, writeResp := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/write", tok, map[string]any{
		"authorization_model_id": modelID,
		"writes": map[string]any{
			"tuple_keys": []any{
				map[string]any{"user": "user:alice", "relation": "owner", "object": "tenant:t1"},
				map[string]any{"user": "tenant:t1", "relation": "tenant", "object": "project:p1"},
				map[string]any{"user": "user:alice", "relation": "member", "object": "project:p1"},
				map[string]any{"user": "agent:p1/coder", "relation": "member", "object": "project:p1"},
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("Write failed (%d): %+v", code, writeResp)
	}

	code, checkOK := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/check", tok, map[string]any{
		"authorization_model_id": modelID,
		"consistency":            "HIGHER_CONSISTENCY",
		"tuple_key": map[string]any{
			"user":     "user:alice",
			"relation": "member",
			"object":   "tenant:t1",
		},
	})
	if code != http.StatusOK || checkOK["allowed"] != true {
		t.Fatalf("expected Check owner->member allowed=true (%d): %+v", code, checkOK)
	}

	code, checkDenied := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/check", tok, map[string]any{
		"authorization_model_id": modelID,
		"consistency":            "HIGHER_CONSISTENCY",
		"tuple_key": map[string]any{
			"user":     "user:bob",
			"relation": "member",
			"object":   "project:p1",
		},
	})
	if code != http.StatusOK || checkDenied["allowed"] != false {
		t.Fatalf("expected Check bob allowed=false (%d): %+v", code, checkDenied)
	}

	code, listResp := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/list-objects", tok, map[string]any{
		"authorization_model_id": modelID,
		"user":                   "agent:p1/coder",
		"relation":               "member",
		"type":                   "project",
	})
	if code != http.StatusOK {
		t.Fatalf("ListObjects failed (%d): %+v", code, listResp)
	}
	objs, _ := listResp["objects"].([]any)
	if len(objs) != 1 || objs[0] != "project:p1" {
		t.Fatalf("expected [project:p1], got %+v", listResp)
	}

	// 5. Snapshot -> Reset (store gone) -> Restore (store & tuples intact)
	ctrl := emu.Descriptor.Endpoints.Control
	code, _ = fgaDoJSON(t, http.MethodPost, ctrl+"/__emu/snapshot?name=fga", "", nil)
	if code != http.StatusOK {
		t.Fatalf("snapshot failed: %d", code)
	}
	code, _ = fgaDoJSON(t, http.MethodPost, ctrl+"/__emu/reset", "", nil)
	if code != http.StatusOK {
		t.Fatalf("reset failed: %d", code)
	}
	code, _ = fgaDoJSON(t, http.MethodGet, baseURL+"/stores/"+storeID, tok, nil)
	if code == http.StatusOK {
		t.Fatalf("expected store %s to be wiped after reset", storeID)
	}
	code, _ = fgaDoJSON(t, http.MethodPost, ctrl+"/__emu/restore?name=fga", "", nil)
	if code != http.StatusOK {
		t.Fatalf("restore failed: %d", code)
	}
	code, checkRestored := fgaDoJSON(t, http.MethodPost, baseURL+"/stores/"+storeID+"/check", tok, map[string]any{
		"authorization_model_id": modelID,
		"tuple_key": map[string]any{
			"user":     "agent:p1/coder",
			"relation": "member",
			"object":   "project:p1",
		},
	})
	if code != http.StatusOK || checkRestored["allowed"] != true {
		t.Fatalf("expected Check after restore allowed=true (%d): %+v", code, checkRestored)
	}
}
