package githubtoken

import (
	"context"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type stubMinter struct {
	seq int
	err error
	ttl time.Duration
}

func (s *stubMinter) MintRepoToken(_ context.Context, owner, repo, contentsPerm string) (string, int64, time.Time, error) {
	if s.err != nil {
		return "", 0, time.Time{}, s.err
	}
	s.seq++
	ttl := s.ttl
	if ttl <= 0 {
		ttl = time.Hour
	}
	return fmt.Sprintf("ghs_tok_%d_%s_%s_%s", s.seq, owner, repo, contentsPerm), 1001, time.Now().UTC().Add(ttl), nil
}

func TestClusterReconcilerLifecycle(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	if err := computev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	k8sClient := ctrlfake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&computev1alpha1.RepositoryToken{}).
		Build()
	clientset := k8sfake.NewSimpleClientset()

	minter := &stubMinter{ttl: 3 * time.Minute} // <= 5m renewal lead triggers renewal on next pass
	rec := &Reconciler{K8s: k8sClient, Clientset: clientset, Minter: minter}

	decl := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "biz-tok", Namespace: "ns1", Generation: 1},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "biz"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "write"},
			SecretName:  "biz-secret",
		},
	}
	if err := k8sClient.Create(ctx, decl); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := rec.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce #1: %v", err)
	}
	sec, err := clientset.CoreV1().Secrets("ns1").Get(ctx, "biz-secret", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get secret: %v", err)
	}
	tok1 := string(sec.Data["token"])
	if tok1 == "" || string(sec.Data["basic"]) != base64.StdEncoding.EncodeToString([]byte("x-access-token:"+tok1)) {
		t.Fatalf("unexpected secret data: %+v", sec.Data)
	}

	// Second reconcile within 5m lead renews token automatically.
	if err := rec.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce #2: %v", err)
	}
	sec2, _ := clientset.CoreV1().Secrets("ns1").Get(ctx, "biz-secret", metav1.GetOptions{})
	if string(sec2.Data["token"]) == tok1 {
		t.Fatalf("expected token renewal within 5m lead")
	}

	// Delete declaration removes Secret.
	if err := k8sClient.Delete(ctx, decl); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := rec.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce #3: %v", err)
	}
	if _, err := clientset.CoreV1().Secrets("ns1").Get(ctx, "biz-secret", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected secret deleted after declaration removal, got err=%v", err)
	}

	// AppNotInstalled reports Ready=False and writes no Secret.
	minter.err = &MintError{Reason: "AppNotInstalled", Message: "not installed"}
	bad := &computev1alpha1.RepositoryToken{
		ObjectMeta: metav1.ObjectMeta{Name: "bad-tok", Namespace: "ns1", Generation: 1},
		Spec: computev1alpha1.RepositoryTokenSpec{
			Host:        "github",
			Repository:  computev1alpha1.RepositoryRef{Owner: "acme", Name: "missing"},
			Permissions: computev1alpha1.RepositoryTokenPermissions{Contents: "read"},
			SecretName:  "bad-secret",
		},
	}
	if err := k8sClient.Create(ctx, bad); err != nil {
		t.Fatalf("Create bad: %v", err)
	}
	if err := rec.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce #4: %v", err)
	}
	var gotBad computev1alpha1.RepositoryToken
	_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(bad), &gotBad)
	if cond := meta.FindStatusCondition(gotBad.Status.Conditions, "Ready"); cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != "AppNotInstalled" {
		t.Fatalf("expected Ready=False AppNotInstalled, got %+v", gotBad.Status.Conditions)
	}
	if _, err := clientset.CoreV1().Secrets("ns1").Get(ctx, "bad-secret", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expected no secret on failure, got err=%v", err)
	}
}
