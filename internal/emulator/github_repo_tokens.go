package emulator

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ghActiveRepoToken struct {
	Key            string
	Namespace      string
	Name           string
	Owner          string
	Repo           string
	ContentsPerm   string
	SecretName     string
	InstallationID int64
	Token          string
	ExpiresAt      time.Time
	LastRenewedAt  time.Time
}

// StartRepoTokenReconciler watches RepositoryToken CRDs and mints/renews
// repository-scoped GitHub App installation tokens into Kubernetes Secrets.
func (g *GitHubServer) StartRepoTokenReconciler(ctx context.Context, k8sClient client.Client, clientset kubernetes.Interface) {
	if g == nil || k8sClient == nil || clientset == nil {
		return
	}
	rctx, rcancel := context.WithCancel(ctx)
	g.repoTokenCancel = rcancel
	_ = g.ReconcileRepoTokensOnce(rctx, k8sClient, clientset)
	poll := g.repoTokenPoll
	if poll <= 0 {
		poll = 500 * time.Millisecond
	}
	g.repoTokenWG.Add(1)
	go func() {
		defer g.repoTokenWG.Done()
		ticker := time.NewTicker(poll)
		defer ticker.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-ticker.C:
				_ = g.ReconcileRepoTokensOnce(rctx, k8sClient, clientset)
			}
		}
	}()
}

// ReconcileRepoTokensOnce reconciles all RepositoryToken resources once.
func (g *GitHubServer) ReconcileRepoTokensOnce(ctx context.Context, k8sClient client.Client, clientset kubernetes.Interface) error {
	if g == nil || k8sClient == nil || clientset == nil {
		return nil
	}
	var list computev1alpha1.RepositoryTokenList
	if err := k8sClient.List(ctx, &list); err != nil {
		return err
	}

	g.tokenMu.Lock()
	if g.activeRepoTokens == nil {
		g.activeRepoTokens = map[string]*ghActiveRepoToken{}
	}
	seen := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		// The stand-in serves its own host's declarations; Gitea's serves `gitea` (ADR-126 §3).
		if item.Spec.Host != RepositoryHostGitHub {
			continue
		}
		key := item.Namespace + "/" + item.Name
		seen[key] = true
		g.reconcileOneRepoTokenLocked(ctx, k8sClient, clientset, &item, key)
	}
	for key, active := range g.activeRepoTokens {
		if seen[key] {
			continue
		}
		g.revokeAndDeleteRepoTokenLocked(ctx, clientset, active)
		delete(g.activeRepoTokens, key)
	}
	g.tokenMu.Unlock()
	return nil
}

func (g *GitHubServer) revokeAndDeleteRepoTokenLocked(ctx context.Context, clientset kubernetes.Interface, active *ghActiveRepoToken) {
	if active == nil {
		return
	}
	if active.Token != "" {
		g.mu.Lock()
		delete(g.tokens, active.Token)
		g.mu.Unlock()
	}
	if active.SecretName != "" && clientset != nil {
		_ = clientset.CoreV1().Secrets(active.Namespace).Delete(ctx, active.SecretName, metav1.DeleteOptions{})
	}
}

func (g *GitHubServer) reconcileOneRepoTokenLocked(
	ctx context.Context,
	k8sClient client.Client,
	clientset kubernetes.Interface,
	decl *computev1alpha1.RepositoryToken,
	key string,
) {
	ns := decl.Namespace
	if ns == "" {
		ns = "default"
	}
	owner := strings.TrimSpace(decl.Spec.Repository.Owner)
	repoName := strings.TrimSpace(decl.Spec.Repository.Name)
	perm := strings.ToLower(strings.TrimSpace(decl.Spec.Permissions.Contents))
	secretName := strings.TrimSpace(decl.Spec.SecretName)
	existing := g.activeRepoTokens[key]

	setFailure := func(reason, msg string) {
		if existing != nil {
			g.revokeAndDeleteRepoTokenLocked(ctx, clientset, existing)
			delete(g.activeRepoTokens, key)
		}
		updated := decl.DeepCopy()
		updated.Status.ObservedGeneration = decl.Generation
		updated.Status.ExpiresAt = nil
		meta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: decl.Generation,
			Reason:             reason,
			Message:            msg,
		})
		_ = k8sClient.Status().Update(ctx, updated)
	}

	if owner == "" || repoName == "" || secretName == "" {
		setFailure("InvalidSpec", "repository.owner, repository.name, and secretName are required")
		return
	}
	if perm != "read" && perm != "write" {
		setFailure("InvalidPermissions", fmt.Sprintf("permissions.contents must be 'read' or 'write', got %q", perm))
		return
	}

	g.mu.RLock()
	fullKey := strings.ToLower(owner + "/" + repoName)
	rp := g.repos[fullKey]
	var instOK bool
	var allowedOK bool
	var instID int64
	var repoID int64
	if rp != nil {
		instID = rp.InstallationID
		repoID = rp.ID
		instOK = instID > 0 && g.installations[instID] != nil
		allowedOK = g.isRepoAllowedForAppLocked(g.appID, rp)
	}
	ttl := g.defaultTokenTTL
	if ttl <= 0 {
		ttl = time.Hour
	}
	g.mu.RUnlock()

	if rp == nil {
		setFailure("RepositoryNotFound", fmt.Sprintf("repository %s/%s not found", owner, repoName))
		return
	}
	if !instOK || !allowedOK {
		setFailure("AppNotInstalled", fmt.Sprintf("GitHub App %s does not have access to %s/%s", g.appID, owner, repoName))
		return
	}

	lead := tokenLeadDuration(ttl)
	needsMint := existing == nil ||
		existing.Owner != owner ||
		existing.Repo != repoName ||
		existing.ContentsPerm != perm ||
		existing.SecretName != secretName ||
		time.Until(existing.ExpiresAt) <= lead

	if !needsMint {
		return
	}

	if existing != nil && existing.SecretName != "" && existing.SecretName != secretName {
		_ = clientset.CoreV1().Secrets(ns).Delete(ctx, existing.SecretName, metav1.DeleteOptions{})
	}

	g.mu.Lock()
	tok, expAt := g.mintInstallationTokenLocked(instID, g.appID, true, []int64{repoID}, map[string]string{"contents": perm}, ttl)
	g.mu.Unlock()

	if err := g.upsertRepoTokenSecret(ctx, clientset, decl, secretName, tok); err != nil {
		g.mu.Lock()
		delete(g.tokens, tok)
		g.mu.Unlock()
		setFailure("SecretWriteFailed", err.Error())
		return
	}

	now := time.Now().UTC()
	g.activeRepoTokens[key] = &ghActiveRepoToken{
		Key:            key,
		Namespace:      ns,
		Name:           decl.Name,
		Owner:          owner,
		Repo:           repoName,
		ContentsPerm:   perm,
		SecretName:     secretName,
		InstallationID: instID,
		Token:          tok,
		ExpiresAt:      expAt,
		LastRenewedAt:  now,
	}

	updated := decl.DeepCopy()
	updated.Status.ObservedGeneration = decl.Generation
	updated.Status.InstallationID = instID
	updated.Status.ExpiresAt = &metav1.Time{Time: expAt}
	updated.Status.LastRenewedAt = &metav1.Time{Time: now}
	meta.SetStatusCondition(&updated.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: decl.Generation,
		Reason:             "TokenReady",
		Message:            fmt.Sprintf("Installation token for %s/%s (%s) is current", owner, repoName, perm),
	})
	_ = k8sClient.Status().Update(ctx, updated)
}

func (g *GitHubServer) upsertRepoTokenSecret(
	ctx context.Context,
	clientset kubernetes.Interface,
	decl *computev1alpha1.RepositoryToken,
	secretName, tok string,
) error {
	ns := decl.Namespace
	if ns == "" {
		ns = "default"
	}
	g.secretMu.Lock()
	defer g.secretMu.Unlock()

	basicVal := []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))
	ownerRef := metav1.OwnerReference{
		APIVersion: computev1alpha1.GroupVersion.String(),
		Kind:       "RepositoryToken",
		Name:       decl.Name,
		UID:        decl.UID,
	}
	existing, err := clientset.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
	if err == nil {
		cp := existing.DeepCopy()
		if cp.Data == nil {
			cp.Data = map[string][]byte{}
		}
		cp.Data["token"] = []byte(tok)
		cp.Data["basic"] = basicVal
		if len(cp.OwnerReferences) == 0 && decl.UID != "" {
			cp.OwnerReferences = []metav1.OwnerReference{ownerRef}
		}
		_, updErr := clientset.CoreV1().Secrets(ns).Update(ctx, cp, metav1.UpdateOptions{})
		return updErr
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: ns,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"token": []byte(tok),
			"basic": basicVal,
		},
	}
	if decl.UID != "" {
		sec.OwnerReferences = []metav1.OwnerReference{ownerRef}
	}
	_, createErr := clientset.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{})
	return createErr
}

// The repository hosts a RepositoryToken names (ADR-126 §1).
const (
	RepositoryHostGitHub = "github"
	RepositoryHostGitea  = "gitea"
)
