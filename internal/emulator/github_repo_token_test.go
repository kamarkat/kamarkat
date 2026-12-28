package emulator

import (
	"context"
	"encoding/base64"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryTokenGitHubLifecycleAndPermissions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cfg := Config{
		Namespace: "default",
		Capabilities: CapabilitiesConfig{
			GitHub: true,
		},
		GitHub: GitHubConfig{
			AppID: "app-1",
			Orgs: []GitHubOrgConfig{
				{Login: "acme-org", InstallationID: 1001},
			},
			Repositories: []GitHubRepoConfig{
				{Owner: "acme-org", Repo: "biz-r1", InstallationID: 1001, DefaultBranch: "main"},
				{Owner: "acme-org", Repo: "biz-r2", InstallationID: 1001, DefaultBranch: "main"},
				{Owner: "other-org", Repo: "uninstalled", DefaultBranch: "main", AllowedApps: []string{"other-app"}},
			},
		},
	}

	ghSrv, err := StartGitHubServer(ctx, cfg, t.TempDir(), VarContext{}, nil)
	if err != nil {
		t.Fatalf("StartGitHubServer: %v", err)
	}
	ghSrv.defaultTokenTTL = 1600 * time.Millisecond
	ghSrv.repoTokenPoll = 100 * time.Millisecond

	webSrv := httptest.NewServer(ghSrv.WebHandler())
	defer webSrv.Close()
	ghSrv.WebURL = webSrv.URL

	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(NewScheme()).
		WithStatusSubresource(&computev1alpha1.RepositoryToken{}).
		Build()
	clientset := k8sfake.NewSimpleClientset()

	recCtx, recCancel := context.WithCancel(ctx)
	defer recCancel()
	ghSrv.StartRepoTokenReconciler(recCtx, k8sClient, clientset)
	t.Cleanup(func() {
		recCancel()
		ghSrv.Close()
	})

	// 1. Declare contents:write for acme-org/biz-r1.
	writeDecl := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "r1-write", Namespace: "default", Generation: 1},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "biz-r1"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "r1-write-secret",
		},
	}
	if err := k8sClient.Create(ctx, writeDecl); err != nil {
		t.Fatalf("Create writeDecl: %v", err)
	}

	var writeTok string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sec, gErr := clientset.CoreV1().Secrets("default").Get(ctx, "r1-write-secret", metav1.GetOptions{})
		if gErr == nil && len(sec.Data["token"]) > 0 && len(sec.Data["basic"]) > 0 {
			writeTok = string(sec.Data["token"])
			wantBasic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + writeTok))
			if string(sec.Data["basic"]) != wantBasic {
				t.Fatalf("unexpected basic value: got %q, want %q", string(sec.Data["basic"]), wantBasic)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if writeTok == "" {
		t.Fatalf("timed out waiting for r1-write-secret")
	}

	// Verify status is Ready=True.
	var gotWrite computev1alpha1.RepositoryToken
	if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(writeDecl), &gotWrite); err != nil {
		t.Fatalf("Get writeDecl: %v", err)
	}
	if cond := meta.FindStatusCondition(gotWrite.Status.Conditions, "Ready"); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Fatalf("expected Ready=True on writeDecl, got %+v", gotWrite.Status.Conditions)
	}

	// Clone biz-r1, push a normal commit -> succeeds; push .github/workflows/ci.yml -> refused; push to biz-r2 -> refused.
	work1 := filepath.Join(t.TempDir(), "r1")
	if out, err := runGitTest(t, "", "clone", basicAuthGitURL(t, webSrv.URL, writeTok, "acme-org", "biz-r1"), work1); err != nil {
		t.Fatalf("git clone r1 failed: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(work1, "app.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, work1, "add", "app.txt"); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, work1, "commit", "-m", "normal commit"); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, work1, "push", "origin", "HEAD:main"); err != nil {
		t.Fatalf("expected push to biz-r1 to succeed: %v\n%s", err, out)
	}

	// Push changing .github/workflows/ci.yml with contents:write token must be refused.
	wfDir := filepath.Join(work1, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, "ci.yml"), []byte("name: ci\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, work1, "add", ".github/workflows/ci.yml"); err != nil {
		t.Fatalf("git add workflow: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, work1, "commit", "-m", "add workflow"); err != nil {
		t.Fatalf("git commit workflow: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, work1, "push", "origin", "HEAD:main"); err == nil {
		t.Fatalf("expected push modifying .github/workflows/ to be refused, but succeeded:\n%s", out)
	}

	// Push to another repository (biz-r2) with biz-r1's token must be refused.
	if out, err := runGitTest(t, work1, "push", basicAuthGitURL(t, webSrv.URL, writeTok, "acme-org", "biz-r2"), "HEAD:refs/heads/other"); err == nil {
		t.Fatalf("expected push to biz-r2 with biz-r1 token to be refused, but succeeded:\n%s", out)
	}

	// 2. Declare contents:read for acme-org/biz-r1 -> fetch succeeds, push refused.
	readDecl := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "r1-read", Namespace: "default", Generation: 1},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme-org", Name: "biz-r1"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
			SecretName:  "r1-read-secret",
		},
	}
	if err := k8sClient.Create(ctx, readDecl); err != nil {
		t.Fatalf("Create readDecl: %v", err)
	}
	var readTok string
	for time.Now().Before(time.Now().Add(5 * time.Second)) {
		sec, gErr := clientset.CoreV1().Secrets("default").Get(ctx, "r1-read-secret", metav1.GetOptions{})
		if gErr == nil && len(sec.Data["token"]) > 0 {
			readTok = string(sec.Data["token"])
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if readTok == "" {
		t.Fatalf("timed out waiting for r1-read-secret")
	}
	workRead := filepath.Join(t.TempDir(), "read")
	if out, err := runGitTest(t, "", "clone", basicAuthGitURL(t, webSrv.URL, readTok, "acme-org", "biz-r1"), workRead); err != nil {
		t.Fatalf("expected read token fetch/clone to succeed: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(workRead, "blocked.txt"), []byte("no\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := runGitTest(t, workRead, "add", "blocked.txt"); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, workRead, "commit", "-m", "blocked"); err != nil {
		t.Fatalf("git commit: %v\n%s", err, out)
	}
	if out, err := runGitTest(t, workRead, "push", "origin", "HEAD:main"); err == nil {
		t.Fatalf("expected push with contents:read token to be refused, but succeeded:\n%s", out)
	}

	// 3. Automatic renewal replaces Secret token before expiry.
	renewDeadline := time.Now().Add(5 * time.Second)
	renewed := false
	for time.Now().Before(renewDeadline) {
		sec, gErr := clientset.CoreV1().Secrets("default").Get(ctx, "r1-write-secret", metav1.GetOptions{})
		if gErr == nil && string(sec.Data["token"]) != "" && string(sec.Data["token"]) != writeTok {
			renewed = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !renewed {
		t.Fatalf("expected r1-write-secret token to be renewed automatically before expiry")
	}

	// 4. Deleting declaration deletes Secret.
	if err := k8sClient.Delete(ctx, readDecl); err != nil {
		t.Fatalf("Delete readDecl: %v", err)
	}
	delDeadline := time.Now().Add(5 * time.Second)
	deleted := false
	for time.Now().Before(delDeadline) {
		_, gErr := clientset.CoreV1().Secrets("default").Get(ctx, "r1-read-secret", metav1.GetOptions{})
		if apierrors.IsNotFound(gErr) {
			deleted = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !deleted {
		t.Fatalf("expected r1-read-secret to be deleted when RepositoryToken was deleted")
	}

	// 5. Inaccessible/uninstalled repo reports Ready=False and creates no Secret.
	badDecl := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-repo", Namespace: "default", Generation: 1},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "other-org", Name: "uninstalled"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
			SecretName:  "bad-repo-secret",
		},
	}
	if err := k8sClient.Create(ctx, badDecl); err != nil {
		t.Fatalf("Create badDecl: %v", err)
	}
	badDeadline := time.Now().Add(5 * time.Second)
	var gotBad computev1alpha1.RepositoryToken
	for time.Now().Before(badDeadline) {
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(badDecl), &gotBad); err == nil {
			if cond := meta.FindStatusCondition(gotBad.Status.Conditions, "Ready"); cond != nil && cond.Status == metav1.ConditionFalse {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	cond := meta.FindStatusCondition(gotBad.Status.Conditions, "Ready")
	if cond == nil || cond.Status != metav1.ConditionFalse || !strings.Contains(cond.Reason, "AppNotInstalled") {
		t.Fatalf("expected Ready=False AppNotInstalled for uninstalled repo, got %+v", gotBad.Status.Conditions)
	}
	if _, err := clientset.CoreV1().Secrets("default").Get(ctx, "bad-repo-secret", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no Secret for uninstalled repo, got err=%v", err)
	}

	// 6. StartTokenRenewers (called by ApplyConfig) must not deadlock while StartRepoTokenReconciler is running.
	if err := ghSrv.StartTokenRenewers(ctx, clientset, cfg); err != nil {
		t.Fatalf("StartTokenRenewers while StartRepoTokenReconciler active: %v", err)
	}
}
