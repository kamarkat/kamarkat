package emulator

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// A RepositoryToken on `gitea` is a deploy token of its repository (ADR-126 §3): one per declaration, in the
// declared mode, written to the declared Secret. The reconciler keeps no memory of its own: the issued key's id is
// in the declaration's status and on its Secret, so it resumes after a restart and finds orphans by label.
const (
	giteaTokenSecretLabel = "kamarkat.io/repository-token"
	giteaKeyIDAnnotation  = "kamarkat.io/gitea-deploy-key-id"
	giteaKeyRepoAnnot     = "kamarkat.io/gitea-repository"
	giteaKeyGenAnnotation = "kamarkat.io/declaration-generation"
)

type giteaDeployKey struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	Token    string `json:"token"`
	ReadOnly bool   `json:"read_only"`
}

// StartRepoTokenReconciler serves `gitea` RepositoryTokens until ctx ends.
func (g *GiteaServer) StartRepoTokenReconciler(ctx context.Context, k8sClient client.Client, clientset kubernetes.Interface) {
	if g == nil || k8sClient == nil || clientset == nil {
		return
	}
	_ = g.ReconcileRepoTokensOnce(ctx, k8sClient, clientset)
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = g.ReconcileRepoTokensOnce(ctx, k8sClient, clientset)
			}
		}
	}()
}

// ReconcileRepoTokensOnce issues each `gitea` declaration's deploy token, rotates it on a spec change, and revokes
// the tokens of declarations that are gone.
func (g *GiteaServer) ReconcileRepoTokensOnce(ctx context.Context, k8sClient client.Client, clientset kubernetes.Interface) error {
	var list computev1alpha1.RepositoryTokenList
	if err := k8sClient.List(ctx, &list); err != nil {
		return err
	}
	live := map[string]bool{}
	for i := range list.Items {
		item := &list.Items[i]
		if item.Spec.Host != RepositoryHostGitea {
			continue
		}
		live[item.Namespace+"/"+item.Name] = true
		if err := g.reconcileRepoToken(ctx, k8sClient, clientset, item); err != nil {
			setRepoTokenReady(ctx, k8sClient, item, metav1.ConditionFalse, "IssueFailed", err.Error(), 0)
		}
	}
	secrets, err := clientset.CoreV1().Secrets("").List(ctx, metav1.ListOptions{LabelSelector: giteaTokenSecretLabel})
	if err != nil {
		return err
	}
	for i := range secrets.Items {
		sec := &secrets.Items[i]
		if live[sec.Namespace+"/"+sec.Labels[giteaTokenSecretLabel]] {
			continue
		}
		// Revocation: the key first, so the token stops working before its Secret goes.
		if id, perr := strconv.ParseInt(sec.Annotations[giteaKeyIDAnnotation], 10, 64); perr == nil {
			if err := g.deleteDeployKey(ctx, sec.Annotations[giteaKeyRepoAnnot], id); err != nil {
				continue
			}
		}
		_ = clientset.CoreV1().Secrets(sec.Namespace).Delete(ctx, sec.Name, metav1.DeleteOptions{})
	}
	return nil
}

func (g *GiteaServer) reconcileRepoToken(ctx context.Context, k8sClient client.Client, clientset kubernetes.Interface, item *computev1alpha1.RepositoryToken) error {
	repo := item.Spec.Repository.Owner + "/" + item.Spec.Repository.Name
	gen := strconv.FormatInt(item.Generation, 10)
	sec, err := clientset.CoreV1().Secrets(item.Namespace).Get(ctx, item.Spec.SecretName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	current := err == nil && len(sec.Data["token"]) > 0 && sec.Annotations[giteaKeyGenAnnotation] == gen &&
		sec.Annotations[giteaKeyRepoAnnot] == repo && item.Status.DeployKeyID != 0
	if current {
		setRepoTokenReady(ctx, k8sClient, item, metav1.ConditionTrue, "Issued", "deploy token current", item.Status.DeployKeyID)
		return nil
	}
	var previous int64
	var previousRepo string
	if err == nil {
		previous, _ = strconv.ParseInt(sec.Annotations[giteaKeyIDAnnotation], 10, 64)
		previousRepo = sec.Annotations[giteaKeyRepoAnnot]
	}
	// Rotation: create the replacement, switch the Secret to it, then delete the old key (Gitea 28.5.0 offers
	// regeneration only in its web UI).
	title := fmt.Sprintf("kakt-%s-%s-%s", item.Namespace, item.Name, gen)
	if len(title) > 50 {
		title = title[len(title)-50:]
	}
	var key giteaDeployKey
	if err := g.api(ctx, "POST", "/api/v1/repos/"+repo+"/keys/tokens", "", map[string]any{
		"title":     title,
		"read_only": item.Spec.Permissions.Contents != "write",
	}, &key); err != nil {
		return fmt.Errorf("issuing a deploy token for %s: %w", repo, err)
	}
	if key.Token == "" || key.ID == 0 {
		return fmt.Errorf("gitea returned no deploy token for %s", repo)
	}
	want := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      item.Spec.SecretName,
			Namespace: item.Namespace,
			Labels:    map[string]string{giteaTokenSecretLabel: item.Name},
			Annotations: map[string]string{
				giteaKeyIDAnnotation:  strconv.FormatInt(key.ID, 10),
				giteaKeyRepoAnnot:     repo,
				giteaKeyGenAnnotation: gen,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"token": []byte(key.Token),
			"basic": []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + key.Token))),
		},
	}
	if _, err := clientset.CoreV1().Secrets(item.Namespace).Update(ctx, want, metav1.UpdateOptions{}); apierrors.IsNotFound(err) {
		_, err = clientset.CoreV1().Secrets(item.Namespace).Create(ctx, want, metav1.CreateOptions{})
		if err != nil {
			_ = g.deleteDeployKey(ctx, repo, key.ID)
			return err
		}
	} else if err != nil {
		_ = g.deleteDeployKey(ctx, repo, key.ID)
		return err
	}
	if previous != 0 {
		if err := g.deleteDeployKey(ctx, previousRepo, previous); err != nil {
			return fmt.Errorf("revoking the replaced deploy token of %s: %w", previousRepo, err)
		}
	}
	setRepoTokenReady(ctx, k8sClient, item, metav1.ConditionTrue, "Issued", "deploy token issued", key.ID)
	return nil
}

func (g *GiteaServer) deleteDeployKey(ctx context.Context, repo string, id int64) error {
	err := g.api(ctx, "DELETE", fmt.Sprintf("/api/v1/repos/%s/keys/%d", repo, id), "", nil, nil)
	var ge *giteaError
	if errors.As(err, &ge) && ge.status == 404 {
		return nil
	}
	return err
}

func setRepoTokenReady(ctx context.Context, k8sClient client.Client, item *computev1alpha1.RepositoryToken, status metav1.ConditionStatus, reason, msg string, keyID int64) {
	cur := item.DeepCopy()
	now := metav1.Now()
	cur.Status.ObservedGeneration = item.Generation
	if keyID != 0 {
		cur.Status.DeployKeyID = keyID
	}
	if status == metav1.ConditionTrue && (item.Status.DeployKeyID != keyID || !meta.IsStatusConditionTrue(item.Status.Conditions, "Ready")) {
		cur.Status.LastRenewedAt = &now
	}
	meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: status, Reason: reason, Message: msg, ObservedGeneration: item.Generation,
	})
	_ = k8sClient.Status().Update(ctx, cur)
}
