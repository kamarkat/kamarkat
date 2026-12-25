package emulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitHubBrowsablePagesAndJobLogs(t *testing.T) {
	tmp := t.TempDir()
	yamlCfg := `name: gh-browsable-test
namespace: gh-browsable-ns
tenantId: tenant-ghb
appId: demo
mode: source

capabilities:
  github: true

github:
  orgs:
    - login: acme-org
      installationId: 702
`
	cfgPath := filepath.Join(tmp, "kamarkat-emu.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	emu, err := Start(ctx, cfg, filepath.Join(tmp, "state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	apiURL := emu.Descriptor.Endpoints.GitHubAPI
	webURL := emu.Descriptor.Endpoints.GitHubWeb
	instTok, _ := emu.GitHub.mintInstallationTokenLockedSafe(702, "", false, nil, nil)

	doJSON := func(method, url string, payload any) (int, map[string]any) {
		t.Helper()
		var body []byte
		if payload != nil {
			body, _ = json.Marshal(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+instTok)
		req.Header.Set("Accept", "application/vnd.github+json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, mustDecodeJSONResp(t, resp)
	}

	getText := func(url, tok string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	putFile := func(branch, path, content, msg string) string {
		t.Helper()
		st, resp := doJSON(http.MethodPut, fmt.Sprintf("%s/repos/acme-org/biz-repo/contents/%s", apiURL, path), map[string]any{
			"message": msg,
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
			"branch":  branch,
		})
		if st != http.StatusCreated && st != http.StatusOK {
			t.Fatalf("put %s on %s failed: %d %v", path, branch, st, resp)
		}
		return resp["commit"].(map[string]any)["sha"].(string)
	}

	st, repoResp := doJSON(http.MethodPost, apiURL+"/orgs/acme-org/repos", map[string]any{"name": "biz-repo", "default_branch": "main"})
	if st != http.StatusCreated {
		t.Fatalf("create repo failed: %d", st)
	}
	repoHTMLURL := repoResp["html_url"].(string)
	if !strings.HasPrefix(repoHTMLURL, webURL) {
		t.Fatalf("expected repo html_url under %s, got %s", webURL, repoHTMLURL)
	}

	// Workflow that fails so we can verify failed job logs API + run/job web page.
	wfFail := `name: PR Check
on:
  pull_request:
jobs:
  lint-and-test:
    steps:
      - uses: actions/checkout@v4
      - name: Failing step
        run: |
          echo "DETAILED_FAILURE_REASON_42"
          exit 1
`
	baseSHA := putFile("main", ".github/workflows/check.yml", wfFail, "add failing check workflow")

	st, _ = doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/refs", map[string]any{
		"ref": "refs/heads/feat/broken",
		"sha": baseSHA,
	})
	if st != http.StatusCreated {
		t.Fatalf("create branch failed: %d", st)
	}
	prHeadSHA := putFile("feat/broken", "changed.txt", "hello\n", "add changed.txt")

	st, prResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/pulls", map[string]any{
		"title": "Fix yoga schedule",
		"head":  "feat/broken",
		"base":  "main",
	})
	if st != http.StatusCreated {
		t.Fatalf("create PR failed: %d %v", st, prResp)
	}
	prHTMLURL := prResp["html_url"].(string)
	if !strings.HasPrefix(prHTMLURL, webURL) {
		t.Fatalf("expected PR html_url under %s, got %s", webURL, prHTMLURL)
	}

	// Wait for failed PR run
	var runID int64
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		emu.GitHub.mu.RLock()
		for _, rid := range emu.GitHub.repoRuns["acme-org/biz-repo"] {
			r := emu.GitHub.runs[rid]
			if r != nil && r.HeadSHA == prHeadSHA && r.Status == "completed" {
				runID = rid
				break
			}
		}
		emu.GitHub.mu.RUnlock()
		if runID != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if runID == 0 {
		t.Fatalf("timed out waiting for failed workflow run")
	}

	// 1. Check jobs API + job html_url + job logs API + run logs API
	st, jobsResp := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d/jobs", apiURL, runID), nil)
	if st != http.StatusOK {
		t.Fatalf("list jobs failed: %d", st)
	}
	jobs := jobsResp["jobs"].([]any)
	job0 := jobs[0].(map[string]any)
	jobID := int64(job0["id"].(float64))
	jobHTMLURL := job0["html_url"].(string)
	if !strings.HasPrefix(jobHTMLURL, webURL) {
		t.Fatalf("expected job html_url under %s, got %s", webURL, jobHTMLURL)
	}

	st, jobLog := getText(fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/jobs/%d/logs", apiURL, jobID), instTok)
	if st != http.StatusOK || !strings.Contains(jobLog, "DETAILED_FAILURE_REASON_42") {
		t.Fatalf("expected 200 job log containing failure reason, got %d: %q", st, jobLog)
	}
	st, runLogZip := getText(fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d/logs", apiURL, runID), instTok)
	if st != http.StatusOK || len(runLogZip) == 0 {
		t.Fatalf("expected 200 non-empty run logs zip, got %d len=%d", st, len(runLogZip))
	}

	// 2. Open repo, PR, commit, run, job html_urls in a "browser" (unauthenticated HTTP GET)
	if st, body := getText(repoHTMLURL, ""); st != http.StatusOK || !strings.Contains(body, "acme-org/biz-repo") || !strings.Contains(body, "Fix yoga schedule") {
		t.Fatalf("repo page failed (%d): %s", st, body)
	}
	if st, body := getText(prHTMLURL, ""); st != http.StatusOK || !strings.Contains(body, "Fix yoga schedule") || !strings.Contains(body, "feat/broken") || !strings.Contains(body, "changed.txt") || !strings.Contains(body, "PR Check") {
		t.Fatalf("PR page missing details (%d): %s", st, body)
	}
	if st, body := getText(jobHTMLURL, ""); st != http.StatusOK || !strings.Contains(body, "DETAILED_FAILURE_REASON_42") || !strings.Contains(body, "Failing step") {
		t.Fatalf("job/run page missing steps or log (%d): %s", st, body)
	}
	st, commitResp := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/git/commits/%s", apiURL, prHeadSHA), nil)
	if st != http.StatusOK {
		t.Fatalf("get commit failed: %d", st)
	}
	commitHTMLURL := commitResp["html_url"].(string)
	if st, body := getText(commitHTMLURL, ""); st != http.StatusOK || !strings.Contains(body, prHeadSHA) {
		t.Fatalf("commit page failed (%d): %s", st, body)
	}

	// 3. Create release + asset, open release html_url
	st, relResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/releases", map[string]any{
		"tag_name": "v1.0.0",
		"name":     "v1.0.0 Release",
		"body":     "Release notes line 1",
	})
	if st != http.StatusCreated {
		t.Fatalf("create release failed: %d %v", st, relResp)
	}
	relID := int64(relResp["id"].(float64))
	relHTMLURL := relResp["html_url"].(string)
	reqUp, _ := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/repos/acme-org/biz-repo/releases/%d/assets?name=bundle.tar.gz", apiURL, relID), strings.NewReader("ASSET_BYTES"))
	reqUp.Header.Set("Authorization", "Bearer "+instTok)
	respUp, err := http.DefaultClient.Do(reqUp)
	if err != nil || respUp.StatusCode != http.StatusCreated {
		t.Fatalf("upload asset failed: %v", err)
	}
	_ = respUp.Body.Close()

	if st, body := getText(relHTMLURL, ""); st != http.StatusOK || !strings.Contains(body, "Release notes line 1") || !strings.Contains(body, "bundle.tar.gz") {
		t.Fatalf("release page missing notes or asset (%d): %s", st, body)
	}
}
