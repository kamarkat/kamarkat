package emulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func runGitTest(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_AUTHOR_NAME=emu-test",
		"GIT_AUTHOR_EMAIL=emu@example.local",
		"GIT_COMMITTER_NAME=emu-test",
		"GIT_COMMITTER_EMAIL=emu@example.local",
	)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func basicAuthGitURL(t *testing.T, baseWebURL, token, owner, repo string) string {
	t.Helper()
	u, err := url.Parse(baseWebURL)
	if err != nil {
		t.Fatalf("parse web url %q: %v", baseWebURL, err)
	}
	u.User = url.UserPassword("x-access-token", token)
	u.Path = "/" + owner + "/" + repo + ".git"
	return u.String()
}

func doGitHubJSON(t *testing.T, ctx context.Context, method, targetURL, token string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, targetURL, err)
	}
	defer resp.Body.Close()
	rawResp, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(rawResp, &out)
	return resp.StatusCode, out
}

func TestGitHubMultiAppBranchProtectionAndForcePushDeny(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Seed a local source repo with `main`, `shared`, and `app` branches.
	seedDir := t.TempDir()
	if out, err := runGitTest(t, seedDir, "init", "--initial-branch=main"); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "README.md"), []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, seedDir, "add", "."); err != nil {
		t.Fatalf("git add: %v (%s)", err, out)
	}
	if out, err := runGitTest(t, seedDir, "commit", "-m", "initial"); err != nil {
		t.Fatalf("git commit: %v (%s)", err, out)
	}
	if out, err := runGitTest(t, seedDir, "checkout", "-b", "shared"); err != nil {
		t.Fatalf("checkout shared: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "shared.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, seedDir, "add", "shared.txt"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, seedDir, "commit", "-m", "shared v1"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, seedDir, "checkout", "-b", "app"); err != nil {
		t.Fatalf("checkout app: %v (%s)", err, out)
	}
	if err := os.WriteFile(filepath.Join(seedDir, "app.txt"), []byte("a1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, seedDir, "add", "app.txt"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, seedDir, "commit", "-m", "app v1"); err != nil {
		t.Fatal(out, err)
	}

	cfg := Config{
		Name:      "branch-tok-test",
		Namespace: "test-ns",
		TenantID:  "tenant-bt",
		AppID:     "demo",
		Capabilities: CapabilitiesConfig{
			GitHub: true,
		},
		GitHub: GitHubConfig{
			AppID: "100",
			Slug:  "writer-app",
			Apps: []GitHubAppConfig{
				{AppID: "2002", Slug: "session-app"},
			},
			Orgs: []GitHubOrgConfig{
				{
					Login:          "acme-org",
					InstallationID: 1001,
					AllowedApps:    []string{"100", "2002"},
				},
			},
			Repositories: []GitHubRepoConfig{
				{
					Owner:          "acme-org",
					Repo:           "svc-repo",
					InstallationID: 1001,
					DefaultBranch:  "main",
					AllowedApps:    []string{"100", "2002"},
					ProtectedBranches: []GitHubBranchProtectionRule{
						{
							Pattern:         "shared",
							AllowForcePush:  false,
							AllowDeletion:   false,
							PushPermissions: "write",
							AllowedApps:     []string{"100"},
						},
						{
							Pattern:         "app",
							AllowForcePush:  false,
							AllowDeletion:   false,
							PushPermissions: "write",
						},
					},
				},
			},
			Tokens: []GitHubTokenBindingConfig{
				{
					Name:           "writer",
					AppID:          "100",
					InstallationID: 1001,
					Permissions:    map[string]string{"contents": "write"},
					SecretName:     "git-writer",
					SecretKey:      "token",
				},
				{
					Name:           "session",
					AppID:          "2002",
					InstallationID: 1001,
					Permissions:    map[string]string{"contents": "write"},
					SecretName:     "git-session",
					SecretKey:      "token",
				},
				{
					Name:           "reader",
					AppID:          "100",
					InstallationID: 1001,
					Permissions:    map[string]string{"contents": "read"},
				},
			},
		},
	}
	if err := validateGitHubConfig(cfg); err != nil {
		t.Fatalf("validateGitHubConfig: %v", err)
	}

	srv, err := StartGitHubServer(ctx, cfg, t.TempDir(), VarContext{}, NewEventLog(100))
	if err != nil {
		t.Fatalf("StartGitHubServer: %v", err)
	}
	defer srv.Close()

	apiSrv := httptest.NewServer(srv.APIHandler())
	defer apiSrv.Close()
	webSrv := httptest.NewServer(srv.WebHandler())
	defer webSrv.Close()
	srv.APIURL = apiSrv.URL
	srv.WebURL = webSrv.URL

	fakeK8s := fake.NewSimpleClientset()
	if err := srv.StartTokenRenewers(ctx, fakeK8s, cfg); err != nil {
		t.Fatalf("StartTokenRenewers: %v", err)
	}

	// Verify 0600 files + K8s Secrets + EnvMap wiring.
	files := srv.TokenFiles()
	if len(files) != 3 {
		t.Fatalf("expected 3 token files, got %v", files)
	}
	readTok := func(name string) string {
		p := files[name]
		st, err := os.Stat(p)
		if err != nil {
			t.Fatalf("stat token file %s: %v", p, err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 mode on %s, got %v", p, st.Mode().Perm())
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(raw))
	}
	writerTok := readTok("writer")
	sessionTok := readTok("session")
	readerTok := readTok("reader")

	secW, err := fakeK8s.CoreV1().Secrets("test-ns").Get(ctx, "git-writer", metav1.GetOptions{})
	if err != nil || string(secW.Data["token"]) != writerTok {
		t.Fatalf("writer secret mismatch: err=%v data=%q file=%q", err, string(secW.Data["token"]), writerTok)
	}
	wantBasicW := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + writerTok))
	if string(secW.Data["basic"]) != wantBasicW {
		t.Fatalf("writer basic secret mismatch: got=%q want=%q", string(secW.Data["basic"]), wantBasicW)
	}
	secS, err := fakeK8s.CoreV1().Secrets("test-ns").Get(ctx, "git-session", metav1.GetOptions{})
	if err != nil || string(secS.Data["token"]) != sessionTok {
		t.Fatalf("session secret mismatch: err=%v data=%q file=%q", err, string(secS.Data["token"]), sessionTok)
	}
	wantBasicS := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + sessionTok))
	if string(secS.Data["basic"]) != wantBasicS {
		t.Fatalf("session basic secret mismatch: got=%q want=%q", string(secS.Data["basic"]), wantBasicS)
	}

	// Git over HTTPS must refuse Bearer and accept Basic x-access-token.
	plainRepoURL := webSrv.URL + "/acme-org/svc-repo.git"
	if bearerOut, bearerErr := runGitTest(t, t.TempDir(), "-c", "http.extraHeader=Authorization: Bearer "+writerTok, "ls-remote", plainRepoURL); bearerErr == nil {
		t.Fatalf("expected git ls-remote with Bearer header to be refused, got: %s", bearerOut)
	}
	if basicOut, basicErr := runGitTest(t, t.TempDir(), "-c", "http.extraHeader=Authorization: Basic "+wantBasicW, "ls-remote", plainRepoURL); basicErr != nil {
		t.Fatalf("expected git ls-remote with Basic header to succeed, got %v (%s)", basicErr, basicOut)
	}

	env := EnvMap(InstanceDescriptor{
		Name: cfg.Name,
		Endpoints: Endpoints{
			GitHubTokenFiles: files,
		},
	})
	if env[GitHubTokenBindingName("writer")] != files["writer"] || env[GitHubTokenBindingName("session")] != files["session"] {
		t.Fatalf("missing KAKT_GITHUB_TOKEN_*_FILE exports in EnvMap: %v", env)
	}

	// Seed shared and app branches into bare repo using writer token via Git Smart HTTP.
	if out, err := runGitTest(t, seedDir, "push", basicAuthGitURL(t, webSrv.URL, writerTok, "acme-org", "svc-repo"), "refs/heads/shared:refs/heads/shared", "refs/heads/app:refs/heads/app"); err != nil {
		t.Fatalf("seed git push failed: %v (%s)", err, out)
	}

	// Work from a fresh clone for session & writer tests.
	workDir := t.TempDir()
	if out, err := runGitTest(t, workDir, "clone", basicAuthGitURL(t, webSrv.URL, writerTok, "acme-org", "svc-repo"), "."); err != nil {
		t.Fatalf("git clone failed: %v (%s)", err, out)
	}

	// 1. session token pushes fast-forward commit to `app` -> ALLOWED.
	if out, err := runGitTest(t, workDir, "checkout", "-B", "app", "origin/app"); err != nil {
		t.Fatal(out, err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "app.txt"), []byte("a2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, workDir, "add", "app.txt"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, workDir, "commit", "-m", "app v2 by session"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, workDir, "push", basicAuthGitURL(t, webSrv.URL, sessionTok, "acme-org", "svc-repo"), "HEAD:refs/heads/app"); err != nil {
		t.Fatalf("expected session push to app to succeed, got %v (%s)", err, out)
	}
	appHeadV2Out, err := runGitTest(t, workDir, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	appHeadV2 := strings.TrimSpace(appHeadV2Out)
	appPrevOut, err := runGitTest(t, workDir, "rev-parse", "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}
	appPrev := strings.TrimSpace(appPrevOut)

	// 2. session token tries pushing fast-forward commit to `shared` -> REFUSED by pre-receive!
	if out, err := runGitTest(t, workDir, "checkout", "-B", "shared", "origin/shared"); err != nil {
		t.Fatal(out, err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "shared.txt"), []byte("session-bad\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, workDir, "add", "shared.txt"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, workDir, "commit", "-m", "shared by session"); err != nil {
		t.Fatal(out, err)
	}
	out, err := runGitTest(t, workDir, "push", basicAuthGitURL(t, webSrv.URL, sessionTok, "acme-org", "svc-repo"), "HEAD:refs/heads/shared")
	if err == nil {
		t.Fatalf("expected session push to shared to be refused, succeeded (%s)", out)
	}
	if !strings.Contains(out, "app 2002 is not allowed to push") {
		t.Fatalf("unexpected error output for session push to shared: %s", out)
	}

	// 2b. session token tries REST PUT /contents on shared -> REFUSED (403).
	st, body := doGitHubJSON(t, ctx, http.MethodPut, apiSrv.URL+"/repos/acme-org/svc-repo/contents/bad.txt", sessionTok, map[string]any{
		"message": "bad rest write",
		"content": base64.StdEncoding.EncodeToString([]byte("nope")),
		"branch":  "shared",
	})
	if st != http.StatusForbidden {
		t.Fatalf("expected 403 for session REST contents write on shared, got %d (%v)", st, body)
	}

	// 3. writer token pushes fast-forward commit to `shared` -> ALLOWED.
	if out, err := runGitTest(t, workDir, "push", basicAuthGitURL(t, webSrv.URL, writerTok, "acme-org", "svc-repo"), "HEAD:refs/heads/shared"); err != nil {
		t.Fatalf("expected writer push to shared to succeed, got %v (%s)", err, out)
	}
	sharedPrevOut, err := runGitTest(t, workDir, "rev-parse", "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}
	sharedPrev := strings.TrimSpace(sharedPrevOut)

	// 4. reader token cannot push to `app`.
	if out, err := runGitTest(t, workDir, "checkout", "-B", "app-r", appHeadV2); err != nil {
		t.Fatal(out, err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "r.txt"), []byte("r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, workDir, "add", "r.txt"); err != nil {
		t.Fatal(out, err)
	}
	if out, err := runGitTest(t, workDir, "commit", "-m", "reader try"); err != nil {
		t.Fatal(out, err)
	}
	if _, err := runGitTest(t, workDir, "push", basicAuthGitURL(t, webSrv.URL, readerTok, "acme-org", "svc-repo"), "HEAD:refs/heads/app"); err == nil {
		t.Fatalf("expected reader token push to app to fail")
	}

	// 5. Force pushes REFUSED for EVERY token on BOTH `app` and `shared` (Git HTTP + REST).
	for _, tc := range []struct {
		name   string
		tok    string
		branch string
		rev    string
	}{
		{"writer-force-shared", writerTok, "shared", sharedPrev},
		{"writer-force-app", writerTok, "app", appPrev},
		{"session-force-app", sessionTok, "app", appPrev},
	} {
		out, pushErr := runGitTest(t, workDir, "push", "--force", basicAuthGitURL(t, webSrv.URL, tc.tok, "acme-org", "svc-repo"), fmt.Sprintf("%s:refs/heads/%s", tc.rev, tc.branch))
		if pushErr == nil {
			t.Fatalf("%s: expected non-fast-forward git push --force to be refused (%s)", tc.name, out)
		}
		if !strings.Contains(out, "non-fast-forward force-push denied") {
			t.Fatalf("%s: expected force-push denial message, got: %s", tc.name, out)
		}

		restSt, restBody := doGitHubJSON(t, ctx, http.MethodPatch, apiSrv.URL+"/repos/acme-org/svc-repo/git/refs/heads/"+tc.branch, tc.tok, map[string]any{
			"sha":   tc.rev,
			"force": true,
		})
		if restSt < 400 {
			t.Fatalf("%s: expected REST force PATCH to fail, got status=%d body=%v", tc.name, restSt, restBody)
		}
	}

	// 6. Dynamic org repo inherits inst.AllowedApps so session app "2002" can still access it.
	dynSt, _ := doGitHubJSON(t, ctx, http.MethodPost, apiSrv.URL+"/orgs/acme-org/repos", writerTok, map[string]any{
		"name":      "dynamic-app",
		"private":   true,
		"auto_init": true,
	})
	if dynSt != http.StatusCreated {
		t.Fatalf("expected dynamic org repo creation to succeed, got %d", dynSt)
	}
	getDynSt, _ := doGitHubJSON(t, ctx, http.MethodGet, apiSrv.URL+"/repos/acme-org/dynamic-app", sessionTok, nil)
	if getDynSt != http.StatusOK {
		t.Fatalf("expected session app 2002 to read dynamically created org repo, got %d", getDynSt)
	}
	// REST branch protection accepts restrictions.apps on dynamic repo too.
	protSt, protResp := doGitHubJSON(t, ctx, http.MethodPut, apiSrv.URL+"/repos/acme-org/dynamic-app/branches/main/protection", writerTok, map[string]any{
		"allow_force_pushes": false,
		"restrictions":       map[string]any{"apps": []string{"100"}},
	})
	if protSt != http.StatusOK || protResp["restrictions"] == nil {
		t.Fatalf("expected REST branch protection with restrictions.apps to succeed, got %d (%v)", protSt, protResp)
	}
	restSharedTrySt, _ := doGitHubJSON(t, ctx, http.MethodPut, apiSrv.URL+"/repos/acme-org/dynamic-app/contents/x.txt", sessionTok, map[string]any{
		"message": "blocked",
		"content": base64.StdEncoding.EncodeToString([]byte("x")),
		"branch":  "main",
	})
	if restSharedTrySt != http.StatusForbidden {
		t.Fatalf("expected session app 2002 to be forbidden on restricted main branch, got %d", restSharedTrySt)
	}
}

func TestGitHubTokenExpiryAndProactiveRenewal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	privPEM := generateTestRSAPrivatePEM(t)
	cfg := Config{
		Name:      "renew-tok-test",
		Namespace: "test-ns",
		TenantID:  "tenant-rn",
		AppID:     "demo",
		Capabilities: CapabilitiesConfig{
			GitHub: true,
		},
		GitHub: GitHubConfig{
			AppID:           "100",
			Slug:            "writer-app",
			PrivateKey:      privPEM,
			TokenTTLSeconds: 1,
			Orgs: []GitHubOrgConfig{
				{Login: "acme-org", InstallationID: 1001},
			},
			Tokens: []GitHubTokenBindingConfig{
				{
					Name:           "writer",
					AppID:          "100",
					InstallationID: 1001,
					Permissions:    map[string]string{"contents": "write"},
					SecretName:     "git-writer",
					SecretKey:      "token",
					TTLSeconds:     2,
				},
			},
		},
	}
	if err := validateGitHubConfig(cfg); err != nil {
		t.Fatalf("validateGitHubConfig: %v", err)
	}

	events := NewEventLog(100)
	srv, err := StartGitHubServer(ctx, cfg, t.TempDir(), VarContext{}, events)
	if err != nil {
		t.Fatalf("StartGitHubServer: %v", err)
	}
	defer srv.Close()
	srv.tokenWakeCheckStep = 25 * time.Millisecond

	apiSrv := httptest.NewServer(srv.APIHandler())
	defer apiSrv.Close()

	fakeK8s := fake.NewSimpleClientset()
	if err := srv.StartTokenRenewers(ctx, fakeK8s, cfg); err != nil {
		t.Fatalf("StartTokenRenewers: %v", err)
	}

	writerFile := srv.TokenFiles()["writer"]
	initialRaw, err := os.ReadFile(writerFile)
	if err != nil {
		t.Fatal(err)
	}
	initialTok := strings.TrimSpace(string(initialRaw))

	// 1. Short-lived REST /access_tokens token expires after TokenTTLSeconds (1s) and is rejected.
	appJWT := signTestGitHubAppJWT(t, privPEM, "100")
	st, tokResp := doGitHubJSON(t, ctx, http.MethodPost, apiSrv.URL+"/app/installations/1001/access_tokens", appJWT, map[string]any{})
	if st != http.StatusCreated {
		t.Fatalf("mint access_tokens failed: status=%d body=%v", st, tokResp)
	}
	shortTok := fmt.Sprint(tokResp["token"])
	checkSt, _ := doGitHubJSON(t, ctx, http.MethodGet, apiSrv.URL+"/user/installations", shortTok, nil)
	if checkSt != http.StatusOK {
		t.Fatalf("expected fresh short token to work, got %d", checkSt)
	}
	time.Sleep(1150 * time.Millisecond)
	expiredSt, _ := doGitHubJSON(t, ctx, http.MethodGet, apiSrv.URL+"/user/installations", shortTok, nil)
	if expiredSt != http.StatusUnauthorized {
		t.Fatalf("expected expired short token to be rejected with 401, got %d", expiredSt)
	}

	// 2. Declared `writer` token (TTLSeconds=2) is proactively renewed in BOTH 0600 file and K8s Secret.
	deadline := time.Now().Add(4 * time.Second)
	var renewedTok string
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(writerFile)
		cur := strings.TrimSpace(string(raw))
		if cur != "" && cur != initialTok {
			sec, secErr := fakeK8s.CoreV1().Secrets("test-ns").Get(ctx, "git-writer", metav1.GetOptions{})
			wantBasic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + cur))
			if secErr == nil && string(sec.Data["token"]) == cur && string(sec.Data["basic"]) == wantBasic {
				renewedTok = cur
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if renewedTok == "" {
		t.Fatalf("expected declared writer token file and K8s secret to renew from %q within deadline", initialTok)
	}

	// Renewed token works on API.
	okSt, _ := doGitHubJSON(t, ctx, http.MethodGet, apiSrv.URL+"/user/installations", renewedTok, nil)
	if okSt != http.StatusOK {
		t.Fatalf("expected renewed token to succeed, got %d", okSt)
	}

	// Event recorded.
	evts := events.List("github_token_renewed")
	sawEvent := false
	for _, ev := range evts {
		if ev.Target == "writer" {
			sawEvent = true
			break
		}
	}
	if !sawEvent {
		t.Fatalf("expected github_token_renewed event for writer, got %+v", evts)
	}

	// Original declared token expires past its 2s TTL.
	time.Sleep(1500 * time.Millisecond)
	oldSt, _ := doGitHubJSON(t, ctx, http.MethodGet, apiSrv.URL+"/user/installations", initialTok, nil)
	if oldSt != http.StatusUnauthorized {
		t.Fatalf("expected original token to fail after expiry, got %d", oldSt)
	}

	// Production TTLs (>= 6m) must lead expiry by at least 5 minutes for egress gateway cache sync.
	if got := tokenLeadDuration(time.Hour); got < 5*time.Minute {
		t.Fatalf("expected 1h token lead >= 5m, got %s", got)
	}
	if got := tokenLeadDuration(6 * time.Minute); got < 5*time.Minute {
		t.Fatalf("expected 6m token lead >= 5m, got %s", got)
	}
}
