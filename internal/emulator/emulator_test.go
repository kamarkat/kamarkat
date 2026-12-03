package emulator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	computev1alpha1 "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/api/v1alpha1"
)

func TestEmulatorEndToEndAgentSandboxMode(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	tmpDir := t.TempDir()
	tokenDumpPath := filepath.Join(tmpDir, "captured-token.txt")
	digestImage := "ghcr.io/soloz-io/waypoint/agent-sdk@sha256:" + strings.Repeat("a", 64)

	cfg := DefaultConfig()
	cfg.Name = "test-sandbox"
	cfg.Capabilities.Credits = true
	cfg.ImageMap = map[string]ImageTarget{
		digestImage: {
			Command: []string{
				"sh", "-c",
				"cp \"$KAKT_IDENTITY_TOKEN_FILE\" " + tokenDumpPath + " && echo SANDBOX_OK",
			},
		},
	}

	emu, err := Start(ctx, cfg, filepath.Join(tmpDir, "emu-state"))
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	// 1. ValidatingAdmissionPolicy enforces @sha256: on EphemeralJob
	badJob := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-digest", Namespace: cfg.Namespace},
		Spec: computev1alpha1.EphemeralJobSpec{
			Image: "ghcr.io/soloz-io/waypoint/agent-sdk:latest",
			Mode:  computev1alpha1.ModeJob,
		},
	}
	if err := emu.Client.Create(ctx, badJob); err == nil {
		t.Fatalf("expected ValidatingAdmissionPolicy to reject unpinned :latest image")
	}

	// 2. PSA enforce=restricted rejects privileged Pod in tenant namespace
	priv := true
	badPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-priv-pod", Namespace: cfg.Namespace},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:            "c",
				Image:           "busybox",
				SecurityContext: &corev1.SecurityContext{Privileged: &priv},
			}},
		},
	}
	if err := emu.Client.Create(ctx, badPod); err == nil {
		t.Fatalf("expected PodSecurity enforce=restricted to reject privileged pod")
	}

	// 3. Real EphemeralJob + PodRunner + projected TokenRequest -> TokenReview
	ej := &computev1alpha1.EphemeralJob{
		ObjectMeta: metav1.ObjectMeta{Name: "ej-smoke", Namespace: cfg.Namespace},
		Spec: computev1alpha1.EphemeralJobSpec{
			Image:          digestImage,
			Mode:           computev1alpha1.ModeJob,
			PlacementClass: "home",
			IdentityToken:  &computev1alpha1.IdentityToken{Audience: "waypoint-sdk"},
		},
	}
	if err := emu.Client.Create(ctx, ej); err != nil {
		t.Fatalf("creating valid EphemeralJob failed: %v", err)
	}

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var cur computev1alpha1.EphemeralJob
		if err := emu.Client.Get(ctx, client.ObjectKeyFromObject(ej), &cur); err == nil {
			if cur.Status.Phase == computev1alpha1.PhaseSucceeded {
				break
			}
			if cur.Status.Phase == computev1alpha1.PhaseFailed {
				t.Fatalf("EphemeralJob failed unexpectedly: %+v", cur.Status)
			}
		}
		time.Sleep(150 * time.Millisecond)
	}
	var finalEJ computev1alpha1.EphemeralJob
	if err := emu.Client.Get(ctx, client.ObjectKeyFromObject(ej), &finalEJ); err != nil {
		t.Fatalf("getting EphemeralJob: %v", err)
	}
	if finalEJ.Status.Phase != computev1alpha1.PhaseSucceeded {
		t.Fatalf("expected EphemeralJob Succeeded, got phase=%q msg=%q", finalEJ.Status.Phase, finalEJ.Status.Message)
	}

	rawTok, err := os.ReadFile(tokenDumpPath)
	if err != nil || len(rawTok) == 0 {
		t.Fatalf("expected sandbox process to write KAKT_IDENTITY_TOKEN_FILE: err=%v", err)
	}
	tr, err := emu.Clientset.AuthenticationV1().TokenReviews().Create(ctx, &authenticationv1.TokenReview{
		Spec: authenticationv1.TokenReviewSpec{
			Token:     string(rawTok),
			Audiences: []string{"waypoint-sdk"},
		},
	}, metav1.CreateOptions{})
	if err != nil || !tr.Status.Authenticated {
		t.Fatalf("expected real kube-apiserver TokenReview to authenticate sandbox token, err=%v status=%+v", err, tr.Status)
	}

	// 4. Userspace CiliumNetworkPolicy Guard (Custom #2)
	if allowed, pol, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "127.0.0.1", 3000); allowed || pol != "sandbox-deny-sdk-internal-port" {
		t.Fatalf("expected port 3000 denied by sandbox-deny-sdk-internal-port, got allowed=%v pol=%s", allowed, pol)
	}
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "127.0.0.1", 3009); !allowed {
		t.Fatalf("expected port 3009 allowed")
	}
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "169.254.169.254", 80); allowed {
		t.Fatalf("expected metadata IP 169.254.169.254 denied")
	}
	cnp := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata":   map[string]any{"name": "allow-api", "namespace": cfg.Namespace},
		"spec": map[string]any{
			"egress": []any{
				map[string]any{"toFQDNs": []any{map[string]any{"matchName": "api.example.com"}}},
			},
		},
	}}
	cnp.SetGroupVersionKind(schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"})
	if err := emu.Client.Create(ctx, cnp); err != nil {
		t.Fatalf("creating CiliumNetworkPolicy: %v", err)
	}
	if allowed, _, _ := emu.NetGuard.Evaluate(ctx, cfg.Namespace, "api.example.com", 443); !allowed {
		t.Fatalf("expected api.example.com allowed by CiliumNetworkPolicy")
	}

	// 5. Real PreviewAccess Reconciler + ValidatingWebhook (409 PreviewTargetInUse)
	exp := metav1.NewTime(time.Now().Add(1 * time.Hour))
	pa1 := &computev1alpha1.PreviewAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: cfg.Namespace},
		Spec: computev1alpha1.PreviewAccessSpec{
			JobRef:       "ej-smoke",
			Port:         3000,
			OwnerSubject: "user-1",
			ExpiresAt:    &exp,
		},
	}
	if err := emu.Client.Create(ctx, pa1); err != nil {
		t.Fatalf("creating PreviewAccess p1: %v", err)
	}
	pa2 := &computev1alpha1.PreviewAccess{
		ObjectMeta: metav1.ObjectMeta{Name: "p2", Namespace: cfg.Namespace},
		Spec: computev1alpha1.PreviewAccessSpec{
			JobRef:       "ej-smoke",
			Port:         3000,
			OwnerSubject: "user-1",
			ExpiresAt:    &exp,
		},
	}
	if err := emu.Client.Create(ctx, pa2); err == nil {
		t.Fatalf("expected PreviewAccess webhook to reject duplicate (jobRef, port) with PreviewTargetInUse")
	}

	// 6. OIDC RS256 + AgentGateway + Credits CEL Guard
	tok, err := emu.OIDC.MintToken(TokenRequest{Subject: "user-1", Azp: "waypoint-bff", TenantID: "local"})
	if err != nil {
		t.Fatalf("MintToken: %v", err)
	}
	gwReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, emu.Descriptor.Endpoints.Gateway+"/api/test", nil)
	gwReq.Header.Set("Authorization", "Bearer "+tok)
	gwResp, err := http.DefaultClient.Do(gwReq)
	if err != nil || gwResp.StatusCode != http.StatusOK {
		t.Fatalf("expected authenticated gateway call to succeed, err=%v resp=%v", err, gwResp)
	}
	_ = gwResp.Body.Close()

	whResp, err := http.Post(emu.Descriptor.Endpoints.Gateway+"/v1/webhooks/lago", "application/json", strings.NewReader(`{}`))
	if err != nil || whResp.StatusCode != http.StatusOK {
		t.Fatalf("expected OIDC-free /v1/webhooks/ to succeed, err=%v resp=%v", err, whResp)
	}
	_ = whResp.Body.Close()

	intResp, err := http.Get(emu.Descriptor.Endpoints.Gateway + "/internal/secret")
	if err != nil || intResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected /internal/ to return 403 on gateway, err=%v resp=%v", err, intResp)
	}
	_ = intResp.Body.Close()

	// Credits CEL force=true block
	celResp, err := http.Post(emu.Descriptor.Endpoints.Credits+"/api/v2/ledgers/credits/transactions?force=true", "application/json", strings.NewReader(`{}`))
	if err != nil || celResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected CEL policy to block force=true overdraft with 403, err=%v resp=%v", err, celResp)
	}
	_ = celResp.Body.Close()

	// 7. Reset + Census leak check
	resetReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, emu.Descriptor.Endpoints.Control+"/__emu/reset", nil)
	resetResp, err := http.DefaultClient.Do(resetReq)
	if err != nil || resetResp.StatusCode != http.StatusOK {
		t.Fatalf("reset failed: %v", err)
	}
	_ = resetResp.Body.Close()

	censusResp, err := http.Get(emu.Descriptor.Endpoints.Control + "/__emu/census")
	if err != nil {
		t.Fatalf("census request failed: %v", err)
	}
	defer censusResp.Body.Close()
	bodyBytes, _ := io.ReadAll(censusResp.Body)
	var census CensusReport
	if err := json.NewDecoder(bytes.NewReader(bodyBytes)).Decode(&census); err != nil {
		t.Fatalf("decoding census: %v", err)
	}
	if !census.Clean {
		t.Fatalf("expected clean census after reset, got %+v", census)
	}
}

func TestInstallSkillNamedBundle(t *testing.T) {
	tmpDir := t.TempDir()
	skillPath, err := InstallSkillNamed("kakt-emulator", tmpDir)
	if err != nil {
		t.Fatalf("InstallSkillNamed failed: %v", err)
	}
	wantSkill := filepath.Join(tmpDir, ".agents", "skills", "kakt-emulator", "SKILL.md")
	if skillPath != wantSkill {
		t.Fatalf("got skillPath=%q want %q", skillPath, wantSkill)
	}
	raw, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatalf("reading SKILL.md: %v", err)
	}
	if !strings.Contains(string(raw), "name: kakt-emulator") {
		t.Fatalf("SKILL.md missing name: kakt-emulator frontmatter")
	}
	for _, ref := range []string{
		"ephemeral-and-worktree-isolation.md",
		"lifecycle-and-config.md",
		"connect.md",
		"compatibility-check.md",
		"troubleshooting.md",
	} {
		p := filepath.Join(tmpDir, ".agents", "skills", "kakt-emulator", "references", ref)
		if info, err := os.Stat(p); err != nil || info.Size() == 0 {
			t.Fatalf("expected non-empty reference file %s, err=%v", p, err)
		}
	}
	if _, err := InstallSkillNamed("nonexistent", tmpDir); err == nil {
		t.Fatalf("expected unknown skill to fail")
	}
}
