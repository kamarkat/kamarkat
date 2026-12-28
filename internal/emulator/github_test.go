package emulator

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

func generateTestRSAPrivatePEM(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating rsa key: %v", err)
	}
	der := x509.MarshalPKCS1PrivateKey(key)
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: der}))
}

func signTestGitHubAppJWT(t *testing.T, privPEM, appID string) string {
	t.Helper()
	blk, _ := pem.Decode([]byte(privPEM))
	if blk == nil {
		t.Fatalf("invalid private key PEM")
	}
	key, err := x509.ParsePKCS1PrivateKey(blk.Bytes)
	if err != nil {
		t.Fatalf("parse private key: %v", err)
	}
	now := time.Now().Add(-30 * time.Second)
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"iat": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
		"iss": appID,
	})
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("signing app jwt: %v", err)
	}
	return signed
}

func TestGitHubStandInEndToEndReleaseWorkflow(t *testing.T) {
	tmp := t.TempDir()
	whLog := filepath.Join(tmp, "webhooks.jsonl")
	privPEM := generateTestRSAPrivatePEM(t)

	// Offline CLI override simulating an authoring SDK CLI binary.
	fakeCLI := filepath.Join(tmp, "acme-authoring-cli.cjs")
	fakeCLIBody := `#!/usr/bin/env node
const fs = require('node:fs');
const path = require('node:path');
const outDir = path.resolve(process.cwd(), 'out');
fs.mkdirSync(outDir, { recursive: true });
fs.writeFileSync(path.join(outDir, 'bundle.json'), JSON.stringify({
  builtBy: 'override-cli',
  args: process.argv.slice(2),
  commit: process.env.GITHUB_SHA || '',
  shaOk: (process.env.GITHUB_SHA || '').length >= 7
}, null, 2));
`
	if err := os.WriteFile(fakeCLI, []byte(fakeCLIBody), 0o755); err != nil {
		t.Fatal(err)
	}

	// Receiver app verifies X-Hub-Signature-256 and logs deliveries.
	receiverPy := filepath.Join(tmp, "receiver.py")
	receiverCode := `
import hmac, hashlib, json, os, sys
from http.server import BaseHTTPRequestHandler, HTTPServer

SECRET = os.environ.get("WEBHOOK_SECRET", "").encode()
LOG = os.environ["WEBHOOK_LOG"]

class H(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        self.wfile.write(b"ok")

    def do_POST(self):
        n = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(n)
        sig = self.headers.get("X-Hub-Signature-256", "")
        expected = "sha256=" + hmac.new(SECRET, body, hashlib.sha256).hexdigest()
        valid = hmac.compare_digest(sig, expected)
        ev = self.headers.get("X-GitHub-Event", "")
        rec = {"event": ev, "sigValid": valid, "payload": json.loads(body.decode())}
        with open(LOG, "a") as f:
            f.write(json.dumps(rec) + "\n")
        self.send_response(200 if valid else 401)
        self.end_headers()
        self.wfile.write(b"{}")

    def log_message(self, *args):
        pass

HTTPServer(("127.0.0.1", int(os.environ["PORT"])), H).serve_forever()
`
	if err := os.WriteFile(receiverPy, []byte(receiverCode), 0o644); err != nil {
		t.Fatal(err)
	}

	whSecret := "whsec-local-test-123"
	clientSecret := "gh-client-secret-123"
	privEscaped := strings.ReplaceAll(strings.TrimSpace(privPEM), "\n", `\n`)
	yamlCfg := fmt.Sprintf(`name: gh-e2e-test
namespace: test-ns
tenantId: tenant-gh
appId: demo
mode: source

capabilities:
  github: true

secrets:
  github:
    private_key: %q
    client_secret: %q
    webhook_secret: %q

webhooks:
  - name: github
    path: /v1/webhooks/github
    secret: "${secret.github.webhook_secret}"
    signatureHeader: X-Hub-Signature-256
    algorithm: "sha256="

apps:
  - name: receiver
    identity: receiver-sa
    artifact:
      release: "ghcr.io/example/receiver@sha256:1111111111111111111111111111111111111111111111111111111111111111"
      source:
        command: ["python3", "${repo}/receiver.py"]
        workdir: "${repo}"
    ports:
      - name: http
        containerPort: 8085
    env:
      WEBHOOK_SECRET: "${secret.github.webhook_secret}"
      WEBHOOK_LOG: %q
    readiness:
      http:
        port: http
        path: /healthz

routes:
  - path: /v1/webhooks/github
    target:
      app: receiver
      port: http
    auth: none

github:
  appId: "4242"
  slug: "acme-emu-app"
  clientId: "Iv1.acmelocal"
  clientSecret: "${secret.github.client_secret}"
  privateKey: "${secret.github.private_key}"
  webhookSecret: "${secret.github.webhook_secret}"
  webhookName: github
  callbackUrl: "${app.receiver.url}/settings/connections/github/callback"
  orgs:
    - login: acme-org
      installationId: 777
      type: Organization
      userLogin: alice
  packageOverrides:
    "@acme/authoring-sdk": "${repo}/acme-authoring-cli.cjs"
`, privEscaped, clientSecret, whSecret, whLog)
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
		t.Fatalf("emulator Start: %v", err)
	}
	defer func() { _ = emu.Stop() }()

	envMap := EnvMap(emu.Descriptor)
	if envMap["KAKT_GITHUB_API_URL"] == "" || envMap["KAKT_GITHUB_WEB_URL"] == "" || envMap["KAKT_GITHUB_SOURCE_HOST"] != "github.local" {
		t.Fatalf("unexpected GitHub bindings in EnvMap: api=%q web=%q host=%q", envMap["KAKT_GITHUB_API_URL"], envMap["KAKT_GITHUB_WEB_URL"], envMap["KAKT_GITHUB_SOURCE_HOST"])
	}
	apiURL := emu.Descriptor.Endpoints.GitHubAPI
	webURL := emu.Descriptor.Endpoints.GitHubWeb

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	doJSON := func(method, targetURL, token string, body any) (int, map[string]any) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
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

	// 1. OAuth authorize & install redirect -> exchange user token.
	instResp, err := noRedirect.Get(webURL + "/apps/acme-emu-app/installations/new?state=st42&org=acme-org")
	if err != nil {
		t.Fatal(err)
	}
	_ = instResp.Body.Close()
	if instResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 from installations/new, got %d", instResp.StatusCode)
	}
	loc := instResp.Header.Get("Location")
	if !strings.HasPrefix(loc, fmt.Sprintf("http://127.0.0.1:%d/settings/connections/github/callback", emu.Descriptor.Apps["receiver"]["http"])) {
		t.Fatalf("unexpected callback redirect location: %s", loc)
	}
	code := strings.Split(strings.Split(loc, "code=")[1], "&")[0]
	st, tokBody := doJSON(http.MethodPost, webURL+"/login/oauth/access_token", "", map[string]string{
		"client_id":     "Iv1.acmelocal",
		"client_secret": clientSecret,
		"code":          code,
	})
	if st != http.StatusOK || !strings.HasPrefix(fmt.Sprint(tokBody["access_token"]), "ghu_") {
		t.Fatalf("oauth access_token exchange failed: status=%d body=%v", st, tokBody)
	}
	userTok := fmt.Sprint(tokBody["access_token"])

	// 2. App JWT -> GET /app & installation token.
	appJWT := signTestGitHubAppJWT(t, privPEM, "4242")
	st, appInfo := doJSON(http.MethodGet, apiURL+"/app", appJWT, nil)
	if st != http.StatusOK || appInfo["slug"] != "acme-emu-app" {
		t.Fatalf("GET /app failed: status=%d body=%v", st, appInfo)
	}
	st, instTokResp := doJSON(http.MethodPost, apiURL+"/app/installations/777/access_tokens", appJWT, map[string]any{})
	if st != http.StatusCreated || !strings.HasPrefix(fmt.Sprint(instTokResp["token"]), "ghs_") {
		t.Fatalf("create installation token failed: status=%d body=%v", st, instTokResp)
	}
	instTok := fmt.Sprint(instTokResp["token"])

	// 3. Create repo + immutable releases + branch protection.
	st, repoResp := doJSON(http.MethodPost, apiURL+"/orgs/acme-org/repos", userTok, map[string]any{
		"name":      "biz-repo",
		"private":   true,
		"auto_init": true,
	})
	if st != http.StatusCreated {
		t.Fatalf("create repo failed: status=%d body=%v", st, repoResp)
	}
	if repoResp["html_url"] != emu.Descriptor.Endpoints.GitHubWeb+"/acme-org/biz-repo" {
		t.Fatalf("unexpected repo html_url: %v", repoResp["html_url"])
	}
	if st, _ = doJSON(http.MethodPut, apiURL+"/repos/acme-org/biz-repo/immutable-releases", instTok, nil); st >= 300 {
		t.Fatalf("immutable-releases failed: %d", st)
	}
	if st, _ = doJSON(http.MethodPut, apiURL+"/repos/acme-org/biz-repo/branches/main/protection", instTok, map[string]any{}); st >= 300 {
		t.Fatalf("branch protection failed: %d", st)
	}
	protURL := apiURL + "/repos/acme-org/biz-repo/branches/main/protection"
	if st, _ = doJSON(http.MethodPut, protURL, instTok, map[string]any{"required_status_checks": map[string]any{"strict": true, "contexts": []string{"check"}}}); st >= 300 {
		t.Fatalf("branch protection with required checks failed: %d", st)
	}
	st, prot := doJSON(http.MethodGet, protURL, instTok, nil)
	if checks, _ := prot["required_status_checks"].(map[string]any); st != http.StatusOK || checks["strict"] != true || fmt.Sprint(checks["contexts"]) != "[check]" {
		t.Fatalf("required checks not returned: status=%d body=%v", st, prot)
	}
	st, cmp := doJSON(http.MethodGet, apiURL+"/repos/acme-org/biz-repo/compare/main...main", instTok, nil)
	if st != http.StatusOK || cmp["status"] != "identical" || cmp["behind_by"] != float64(0) {
		t.Fatalf("compare failed: status=%d body=%v", st, cmp)
	}

	// 4. Commit release workflow on main (does NOT match paths filter, so 0 runs triggered).
	workflowYAML := `name: Business Release
on:
  pull_request:
    paths:
      - 'package.json'
      - 'packages/**'
  push:
    branches:
      - main
    paths:
      - 'package.json'
      - 'packages/**'

jobs:
  check:
    if: github.event_name == 'pull_request'
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - uses: actions/setup-node@v4
        with:
          node-version: '20'
      - name: Verify parent git commit and archive
        run: |
          PARENT_SHA="${{ github.event.pull_request.base.sha }}"
          git cat-file -e "${PARENT_SHA}^{commit}"
          mkdir -p out/prev
          git archive "$PARENT_SHA" | tar -x -C out/prev
          test -f out/prev/README.md
      - name: Build preview with offline override SDK
        run: |
          npx -y -p @acme/authoring-sdk@1.0.0 acme-authoring build
      - uses: actions/upload-artifact@v4
        with:
          name: business-preview
          path: out/bundle.json

  release:
    if: github.event_name == 'push' && github.ref == 'refs/heads/main'
    steps:
      - uses: actions/checkout@v4
        with:
          fetch-depth: 0
      - uses: actions/setup-node@v4
        with:
          node-version: '20'
      - uses: oras-project/setup-oras@v1
        with:
          version: '1.2.2'
      - name: Verify parent commit via git cat-file
        run: |
          PARENT_SHA="${{ github.event.before }}"
          git cat-file -e "${PARENT_SHA}^{commit}"
      - name: Generate and publish OCI tar asset
        env:
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
        run: |
          npx -y -p @acme/authoring-sdk@1.0.0 acme-authoring release
          oras login local.registry -u ci -p ci
          DIGEST="$(oras push local.registry/biz/app:v1.0.0 out/bundle.json --format json | node -e "const d = JSON.parse(require('fs').readFileSync(0,'utf8')); process.stdout.write(d.digest)")"
          mkdir -p oci-layout
          oras copy "local.registry/biz/app@${DIGEST}" --to-oci-layout oci-layout
          tar -cf release.oci.tar -C oci-layout .
          cat > notes.md <<EOF
Release notes
` + "```json" + `
{
  "version": "1.0.0",
  "commit": "${{ github.sha }}",
  "digest": "${DIGEST}"
}
` + "```" + `
EOF
          gh release create "v1.0.0" "release.oci.tar#release.oci.tar" --title "Release v1.0.0" --notes-file notes.md
`
	// Double-check literal json tags don't contain EOF indentation issues; note heredoc uses unindented EOF above.
	// Note: because YAML strips 10 spaces from run: |, indent notes lines consistently at 10 spaces!
	workflowYAML = strings.ReplaceAll(workflowYAML, "\nRelease notes\n", "\n          Release notes\n")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n```json\n", "\n          \\`\\`\\`json\n")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n{\n", "\n          {\n")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n  \"version\"", "\n            \"version\"")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n  \"commit\"", "\n            \"commit\"")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n  \"digest\"", "\n            \"digest\"")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n}\n", "\n          }\n")
	workflowYAML = strings.ReplaceAll(workflowYAML, "\n```\nEOF\n", "\n          \\`\\`\\`\n          EOF\n")
	putWorkflowReq := map[string]any{
		"message": "chore: add release workflow",
		"content": base64.StdEncoding.EncodeToString([]byte(workflowYAML)),
		"branch":  "main",
	}
	if st, _ = doJSON(http.MethodPut, apiURL+"/repos/acme-org/biz-repo/contents/.github/workflows/release.yml", instTok, putWorkflowReq); st != http.StatusCreated && st != http.StatusOK {
		t.Fatalf("putting workflow file failed: %d", st)
	}

	// 5. Create branch feat/v1 and push package.json + packages/mod/index.js commit via Git Data API.
	st, mainRef := doJSON(http.MethodGet, apiURL+"/repos/acme-org/biz-repo/git/ref/heads/main", instTok, nil)
	if st != http.StatusOK {
		t.Fatalf("get main ref failed: %d", st)
	}
	mainSHA := mainRef["object"].(map[string]any)["sha"].(string)
	st, _ = doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/refs", instTok, map[string]any{
		"ref": "refs/heads/feat/v1",
		"sha": mainSHA,
	})
	if st != http.StatusCreated {
		t.Fatalf("create branch ref failed: %d", st)
	}
	st, baseCommit := doJSON(http.MethodGet, apiURL+"/repos/acme-org/biz-repo/git/commits/"+mainSHA, instTok, nil)
	if st != http.StatusOK {
		t.Fatalf("get main commit failed: %d", st)
	}
	baseTreeSHA := baseCommit["tree"].(map[string]any)["sha"].(string)

	st, treeResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/trees", instTok, map[string]any{
		"base_tree": baseTreeSHA,
		"tree": []map[string]any{
			{"path": "package.json", "mode": "100644", "type": "blob", "content": `{"name":"biz-sample","version":"1.0.0"}`},
			{"path": "packages/mod/index.js", "mode": "100644", "type": "blob", "content": "export const v = 1;\n"},
		},
	})
	if st != http.StatusCreated {
		t.Fatalf("create tree failed: %d body=%v", st, treeResp)
	}
	st, commitResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/git/commits", instTok, map[string]any{
		"message": "feat: v1.0.0 release",
		"tree":    treeResp["sha"],
		"parents": []string{mainSHA},
	})
	if st != http.StatusCreated {
		t.Fatalf("create commit failed: %d body=%v", st, commitResp)
	}
	featSHA := commitResp["sha"].(string)
	st, _ = doJSON(http.MethodPatch, apiURL+"/repos/acme-org/biz-repo/git/refs/heads/feat/v1", instTok, map[string]any{
		"sha": featSHA,
	})
	if st != http.StatusOK {
		t.Fatalf("update branch ref failed: %d", st)
	}

	// 6. Create Draft PR -> triggers check workflow with pull_request event.
	st, prResp := doJSON(http.MethodPost, apiURL+"/repos/acme-org/biz-repo/pulls", instTok, map[string]any{
		"title": "Release v1.0.0",
		"head":  "feat/v1",
		"base":  "main",
		"draft": true,
	})
	if st != http.StatusCreated {
		t.Fatalf("create PR failed: %d body=%v", st, prResp)
	}
	prNodeID := prResp["node_id"].(string)

	// Wait for PR check workflow run to complete.
	var prRunID int64
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, rid := range emu.GitHub.repoRuns["acme-org/biz-repo"] {
			runObj := emu.GitHub.runs[rid]
			if runObj != nil && runObj.Event == "pull_request" && runObj.Status == "completed" {
				prRunID = rid
				break
			}
		}
		if prRunID != 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if prRunID == 0 {
		t.Fatalf("timed out waiting for pull_request workflow run")
	}
	st, runInfo := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d", apiURL, prRunID), instTok, nil)
	if st != http.StatusOK || runInfo["conclusion"] != "success" {
		for _, j := range emu.GitHub.runs[prRunID].Jobs {
			t.Logf("PR job %q status=%s conclusion=%s log:\n%s", j.Name, j.Status, j.Conclusion, j.Log)
		}
		t.Fatalf("PR check workflow did not succeed: status=%d run=%v", st, runInfo)
	}

	// Download uploaded artifact zip from PR check run.
	st, artResp := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d/artifacts", apiURL, prRunID), instTok, nil)
	if st != http.StatusOK {
		t.Fatalf("list artifacts failed: %d", st)
	}
	arts := artResp["artifacts"].([]any)
	if len(arts) != 1 {
		t.Fatalf("expected 1 artifact, got %d", len(arts))
	}
	artID := int64(arts[0].(map[string]any)["id"].(float64))
	zipReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/artifacts/%d/zip", apiURL, artID), nil)
	zipReq.Header.Set("Authorization", "Bearer "+instTok)
	zipResp, err := http.DefaultClient.Do(zipReq)
	if err != nil {
		t.Fatal(err)
	}
	zipBytes, _ := io.ReadAll(zipResp.Body)
	_ = zipResp.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil || len(zr.File) == 0 {
		t.Fatalf("invalid artifact zip (len=%d err=%v)", len(zipBytes), err)
	}

	// A completed pull_request run re-runs as GitHub's: the same run, its next attempt, on the same head.
	st, _ = doJSON(http.MethodPost, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d/rerun", apiURL, prRunID), instTok, nil)
	if st != http.StatusCreated {
		t.Fatalf("re-run of run %d: status %d", prRunID, st)
	}
	var rerun map[string]any
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if _, rerun = doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d", apiURL, prRunID), instTok, nil); rerun["status"] == "completed" {
			break
		}
	}
	if rerun["status"] != "completed" || rerun["conclusion"] != "success" || rerun["run_attempt"] != float64(2) || rerun["head_sha"] != runInfo["head_sha"] {
		t.Fatalf("re-run of run %d: %v", prRunID, rerun)
	}

	// 7. GraphQL markPullRequestReadyForReview + merge PR -> triggers push release workflow.
	st, _ = doJSON(http.MethodPost, apiURL+"/graphql", instTok, map[string]any{
		"query":     `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`,
		"variables": map[string]any{"id": prNodeID},
	})
	if st != http.StatusOK {
		t.Fatalf("graphql markPullRequestReadyForReview failed: %d", st)
	}
	st, mergeResp := doJSON(http.MethodPut, apiURL+"/repos/acme-org/biz-repo/pulls/1/merge", instTok, map[string]any{"merge_method": "merge"})
	if st != http.StatusOK || mergeResp["merged"] != true {
		t.Fatalf("merge PR failed: status=%d body=%v", st, mergeResp)
	}

	var pushRunID int64
	deadline = time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		emu.GitHub.mu.RLock()
		for _, rid := range emu.GitHub.repoRuns["acme-org/biz-repo"] {
			runObj := emu.GitHub.runs[rid]
			if runObj != nil && runObj.Event == "push" && runObj.Status == "completed" {
				pushRunID = rid
				break
			}
		}
		emu.GitHub.mu.RUnlock()
		if pushRunID != 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pushRunID == 0 {
		t.Fatalf("timed out waiting for push release workflow run")
	}
	st, pushInfo := doJSON(http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/actions/runs/%d", apiURL, pushRunID), instTok, nil)
	if st != http.StatusOK || pushInfo["conclusion"] != "success" {
		for _, j := range emu.GitHub.runs[pushRunID].Jobs {
			t.Logf("push job %q status=%s conclusion=%s log:\n%s", j.Name, j.Status, j.Conclusion, j.Log)
		}
		t.Fatalf("push release workflow failed: status=%d info=%v", st, pushInfo)
	}

	// 8. Fetch release by tag & verify OCI layout tar digest matches release notes!
	st, relResp := doJSON(http.MethodGet, apiURL+"/repos/acme-org/biz-repo/releases/tags/v1.0.0", instTok, nil)
	if st != http.StatusOK {
		t.Fatalf("get release by tag v1.0.0 failed: status=%d body=%v", st, relResp)
	}
	if relResp["draft"] != false {
		t.Fatalf("expected published release (draft=false), got %v", relResp["draft"])
	}
	// A published release has its git tag, as on GitHub: at its target commit, listed and fetchable.
	repoRec, _ := emu.GitHub.lookupRepo("acme-org", "biz-repo")
	tagSHA, err := emu.GitHub.gitStdout(repoRec.BareDir, "rev-parse", "--verify", "refs/tags/v1.0.0^{commit}")
	if err != nil {
		t.Fatalf("published release v1.0.0 has no git tag: %v", err)
	}
	targetSHA, err := emu.GitHub.gitStdout(repoRec.BareDir, "rev-parse", "--verify", fmt.Sprint(relResp["target_commitish"])+"^{commit}")
	if err != nil || strings.TrimSpace(tagSHA) != strings.TrimSpace(targetSHA) {
		t.Fatalf("tag v1.0.0 at %q, release target %v at %q (%v)", strings.TrimSpace(tagSHA), relResp["target_commitish"], strings.TrimSpace(targetSHA), err)
	}
	notes := fmt.Sprint(relResp["body"])
	assets := relResp["assets"].([]any)
	if len(assets) != 1 {
		t.Fatalf("expected 1 release asset, got %d", len(assets))
	}
	assetObj := assets[0].(map[string]any)
	if assetObj["name"] != "release.oci.tar" {
		t.Fatalf("unexpected release asset name: %v", assetObj["name"])
	}
	assetID := int64(assetObj["id"].(float64))
	assetReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/acme-org/biz-repo/releases/assets/%d", apiURL, assetID), nil)
	assetReq.Header.Set("Authorization", "Bearer "+instTok)
	assetHTTPResp, err := http.DefaultClient.Do(assetReq)
	if err != nil {
		t.Fatal(err)
	}
	tarBytes, _ := io.ReadAll(assetHTTPResp.Body)
	_ = assetHTTPResp.Body.Close()

	// Parse tar index.json to confirm digest in OCI layout matches digest in release notes!
	tr := tar.NewReader(bytes.NewReader(tarBytes))
	var indexRaw []byte
	for {
		hdr, tErr := tr.Next()
		if tErr == io.EOF {
			break
		}
		if tErr != nil {
			t.Fatalf("reading release tar: %v", tErr)
		}
		cleanName := strings.TrimPrefix(hdr.Name, "./")
		if cleanName == "index.json" {
			indexRaw, _ = io.ReadAll(tr)
			break
		}
	}
	if len(indexRaw) == 0 {
		t.Fatalf("release.oci.tar missing index.json")
	}
	var ociIdx struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(indexRaw, &ociIdx); err != nil || len(ociIdx.Manifests) == 0 {
		t.Fatalf("invalid OCI index.json %q: %v", string(indexRaw), err)
	}
	tarDigest := ociIdx.Manifests[0].Digest
	if !strings.HasPrefix(tarDigest, "sha256:") || !strings.Contains(notes, tarDigest) {
		t.Fatalf("release notes digest mismatch: tarDigest=%q notes=%q", tarDigest, notes)
	}

	// 9. Verify signed webhooks delivered to receiver app (release published + workflow_run + pull_request).
	deadline = time.Now().Add(5 * time.Second)
	var seenRelease, seenWorkflowRun, seenPR bool
	for time.Now().Before(deadline) {
		rawLog, _ := os.ReadFile(whLog)
		seenRelease, seenWorkflowRun, seenPR = false, false, false
		for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
			if line == "" {
				continue
			}
			var rec struct {
				Event    string `json:"event"`
				SigValid bool   `json:"sigValid"`
			}
			if json.Unmarshal([]byte(line), &rec) == nil {
				if !rec.SigValid {
					t.Fatalf("webhook %q had invalid HMAC signature", rec.Event)
				}
				switch rec.Event {
				case "release":
					seenRelease = true
				case "workflow_run":
					seenWorkflowRun = true
				case "pull_request":
					seenPR = true
				}
			}
		}
		if seenRelease && seenWorkflowRun && seenPR {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !seenRelease || !seenWorkflowRun || !seenPR {
		rawLog, _ := os.ReadFile(whLog)
		t.Fatalf("missing expected webhook events (release=%v workflow_run=%v pr=%v); log=%s", seenRelease, seenWorkflowRun, seenPR, string(rawLog))
	}
}

func TestGitHubAnalyticsProvenanceTrust(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	for _, tc := range []struct {
		name       string
		sourceHost string
		wantHost   string
	}{
		{name: "default github.local", sourceHost: "", wantHost: "github.local"},
		{name: "custom sourceHost", sourceHost: "git.internal.local", wantHost: "git.internal.local"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				Name:      "prov-test",
				Namespace: "test-ns",
				TenantID:  "tenant-prov",
				AppID:     "demo",
				Capabilities: CapabilitiesConfig{
					Analytics: true,
					GitHub:    true,
				},
				GitHub: GitHubConfig{
					SourceHost: tc.sourceHost,
				},
			}
			if err := validateGitHubConfig(cfg); err != nil {
				t.Fatalf("validateGitHubConfig: %v", err)
			}
			sup := &AnalyticsSupervisor{
				cfg:    cfg,
				dir:    t.TempDir(),
				saOf:   map[string]string{"builder": "sa-builder"},
				decl:   analytics.Declaration{Builders: []analytics.Builder{{Workload: "builder"}}},
				runCtx: ctx,
			}
			if err := sup.startRegistryAndSigner(); err != nil {
				t.Fatalf("startRegistryAndSigner: %v", err)
			}
			defer sup.Stop()

			if err := artefacttrust.RepositoryAllowed("https://"+tc.wantHost+"/acme-org/biz-repo", sup.trust.Repositories); err != nil {
				t.Fatalf("expected stand-in source host %q to be trusted, got error: %v", tc.wantHost, err)
			}
			if err := artefacttrust.RepositoryAllowed("http://"+tc.wantHost+"/acme-org/biz-repo", sup.trust.Repositories); err == nil {
				t.Fatalf("expected non-https URL to be rejected")
			}
			if err := artefacttrust.RepositoryAllowed("https://untrusted.example/acme-org/biz-repo", sup.trust.Repositories); err == nil {
				t.Fatalf("expected unlisted host to be rejected")
			}
		})
	}
}
