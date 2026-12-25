package emulator

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitHubPullRequestRunsOnMergeCommit(t *testing.T) {
	tmp := t.TempDir()
	yamlCfg := `name: gh-pr-merge-test
namespace: gh-pr-merge-ns
tenantId: tenant-gh
appId: demo
mode: source

capabilities:
  github: true

github:
  orgs:
    - login: acme-org
      installationId: 701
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
	instTok, _ := emu.GitHub.mintInstallationTokenLockedSafe(701, "", false, nil, nil)
	if instTok == "" {
		t.Fatalf("missing installation token for acme-org")
	}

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

	putFile := func(branch, path, content, msg string) string {
		t.Helper()
		payload := map[string]any{
			"message": msg,
			"content": base64.StdEncoding.EncodeToString([]byte(content)),
			"branch":  branch,
		}
		if gSt, gResp := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/contents/%s?ref=%s", apiURL, path, branch), nil); gSt == http.StatusOK {
			if existingSHA, ok := gResp["sha"].(string); ok && existingSHA != "" {
				payload["sha"] = existingSHA
			}
		}
		st, resp := doJSON(http.MethodPut, fmt.Sprintf("%s/repos/acme-org/biz-repo/contents/%s", apiURL, path), payload)
		if st != http.StatusCreated && st != http.StatusOK {
			t.Fatalf("put %s on %s failed: %d %v", path, branch, st, resp)
		}
		return resp["commit"].(map[string]any)["sha"].(string)
	}

	waitPRRun := func(headSHA string) *ghWorkflowRun {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			emu.GitHub.mu.RLock()
			for _, rid := range emu.GitHub.repoRuns["acme-org/biz-repo"] {
				r := emu.GitHub.runs[rid]
				if r != nil && r.Event == "pull_request" && r.HeadSHA == headSHA && r.Status == "completed" {
					emu.GitHub.mu.RUnlock()
					return r
				}
			}
			emu.GitHub.mu.RUnlock()
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for pull_request run for head_sha=%s", headSHA)
		return nil
	}

	st, _ := doJSON(http.MethodPost, apiURL+"/orgs/acme-org/repos", map[string]any{"name": "biz-repo", "default_branch": "main"})
	if st != http.StatusCreated {
		t.Fatalf("create repo failed: %d", st)
	}

	// Initial main with old workflow + conflict.txt
	wfV1 := `name: CI
on:
  pull_request:
jobs:
  check:
    steps:
      - uses: actions/checkout@v4
      - run: |
          echo "WF_VER=v1"
          echo "REF=${GITHUB_REF}"
          echo "SHA=${GITHUB_SHA}"
          test -f pr.txt
`
	putFile("main", ".github/workflows/ci.yml", wfV1, "init workflow v1")
	baseInitSHA := putFile("main", "conflict.txt", "base-line\n", "init conflict.txt")

	// Create PR branch feat/a from initial main
	st, _ = doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/refs", map[string]any{
		"ref": "refs/heads/feat/a",
		"sha": baseInitSHA,
	})
	if st != http.StatusCreated {
		t.Fatalf("create branch feat/a failed: %d", st)
	}
	prHead1 := putFile("feat/a", "pr.txt", "pr-content-1\n", "add pr.txt")

	st, prResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/pulls", map[string]any{
		"title": "PR A",
		"head":  "feat/a",
		"base":  "main",
	})
	if st != http.StatusCreated {
		t.Fatalf("create PR A failed: %d %v", st, prResp)
	}
	r1 := waitPRRun(prHead1)
	if r1.Conclusion != "success" {
		t.Fatalf("expected PR A run 1 success, got %s: %s", r1.Conclusion, r1.Jobs[0].Log)
	}

	// Advance main with a NEW workflow (requiring base_new.txt) after PR A was opened.
	wfV2 := `name: CI
on:
  pull_request:
jobs:
  check:
    steps:
      - uses: actions/checkout@v4
      - run: |
          echo "WF_VER=v2"
          echo "REF=${GITHUB_REF}"
          echo "SHA=${GITHUB_SHA}"
          test -f base_new.txt
          test -f pr.txt
`
	putFile("main", ".github/workflows/ci.yml", wfV2, "update workflow v2 on main")
	mainAfterV2 := putFile("main", "base_new.txt", "from-main-v2\n", "add base_new.txt on main")

	// Push a new commit to PR A -> must run main's v2 workflow on the merge commit.
	prHead2 := putFile("feat/a", "pr2.txt", "pr-content-2\n", "push commit to feat/a")
	st, _ = doJSON(http.MethodPatch, apiURL+"/repos/acme-org/biz-repo/git/refs/heads/feat/a", map[string]any{
		"sha": prHead2,
	})
	if st != http.StatusOK {
		t.Fatalf("update ref feat/a failed: %d", st)
	}
	r2 := waitPRRun(prHead2)
	if r2.Conclusion != "success" {
		t.Fatalf("expected PR A run 2 (with main v2 workflow) success, got %s:\n%s", r2.Conclusion, r2.Jobs[0].Log)
	}
	log2 := r2.Jobs[0].Log
	if !strings.Contains(log2, "WF_VER=v2") || !strings.Contains(log2, "REF=refs/pull/1/merge") || strings.Contains(log2, "SHA="+prHead2) {
		t.Fatalf("expected v2 workflow on refs/pull/1/merge (not head SHA %s), got log:\n%s", prHead2, log2)
	}

	// Acceptance 2: PR that edits the workflow itself runs its own edited version.
	st, _ = doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/refs", map[string]any{
		"ref": "refs/heads/feat/wf-edit",
		"sha": mainAfterV2,
	})
	if st != http.StatusCreated {
		t.Fatalf("create branch feat/wf-edit failed: %d", st)
	}
	wfPR := `name: CI
on:
  pull_request:
jobs:
  check:
    steps:
      - uses: actions/checkout@v4
      - run: |
          echo "WF_VER=pr-edited"
`
	prEditHead := putFile("feat/wf-edit", ".github/workflows/ci.yml", wfPR, "edit workflow in PR")
	st, prEditResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/pulls", map[string]any{
		"title": "PR Edit Workflow",
		"head":  "feat/wf-edit",
		"base":  "main",
	})
	if st != http.StatusCreated {
		t.Fatalf("create PR Edit Workflow failed: %d %v", st, prEditResp)
	}
	rEdit := waitPRRun(prEditHead)
	if rEdit.Conclusion != "success" || !strings.Contains(rEdit.Jobs[0].Log, "WF_VER=pr-edited") {
		t.Fatalf("expected PR-edited workflow to run, got conclusion=%s log:\n%s", rEdit.Conclusion, rEdit.Jobs[0].Log)
	}

	// Acceptance 3: PR with merge conflict gets no workflow run.
	putFile("main", "conflict.txt", "main-modified\n", "modify conflict.txt on main")
	st, _ = doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/refs", map[string]any{
		"ref": "refs/heads/feat/conflict",
		"sha": baseInitSHA,
	})
	if st != http.StatusCreated {
		t.Fatalf("create branch feat/conflict failed: %d", st)
	}
	conflictHead := putFile("feat/conflict", "conflict.txt", "pr-conflicting\n", "conflicting edit")
	st, conflictResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/pulls", map[string]any{
		"title": "PR Conflict",
		"head":  "feat/conflict",
		"base":  "main",
	})
	if st != http.StatusCreated {
		t.Fatalf("create conflicting PR failed: %d %v", st, conflictResp)
	}
	if conflictResp["mergeable"] != false {
		t.Fatalf("expected mergeable=false for conflicting PR, got %v", conflictResp["mergeable"])
	}
	time.Sleep(300 * time.Millisecond)
	emu.GitHub.mu.RLock()
	for _, rid := range emu.GitHub.repoRuns["acme-org/biz-repo"] {
		r := emu.GitHub.runs[rid]
		if r != nil && r.HeadSHA == conflictHead {
			emu.GitHub.mu.RUnlock()
			t.Fatalf("expected no workflow run for unmergeable PR, but found run %d", rid)
		}
	}
	emu.GitHub.mu.RUnlock()
}
