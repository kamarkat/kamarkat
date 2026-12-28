package githubtoken

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	computev1alpha1 "github.com/kamarkat/kamarkat/internal/platform/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const minRenewalLead = 5 * time.Minute

// MintError carries a structured Kubernetes condition reason when token minting fails.
type MintError struct {
	Reason  string
	Message string
}

func (e *MintError) Error() string { return e.Message }

// TokenMinter mints a repository-scoped GitHub App installation token.
type TokenMinter interface {
	MintRepoToken(ctx context.Context, owner, repo, contentsPerm string) (token string, installationID int64, expiresAt time.Time, err error)
}

// GitHubAppMinter mints installation tokens via the GitHub REST API using a GitHub App private key.
type GitHubAppMinter struct {
	APIBaseURL string
	AppID      string
	PrivateKey *rsa.PrivateKey
	HTTPClient *http.Client
}

// ParseRSAPrivateKeyPEM parses PKCS#1 or PKCS#8 RSA private key PEM bytes.
func ParseRSAPrivateKeyPEM(pemBytes []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("missing PEM block in GitHub App private key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	if anyKey, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rsaKey, ok := anyKey.(*rsa.PrivateKey); ok {
			return rsaKey, nil
		}
	}
	return nil, fmt.Errorf("unsupported GitHub App private key format (expected RSA)")
}

func (m *GitHubAppMinter) signAppJWT() (string, error) {
	if m.AppID == "" || m.PrivateKey == nil {
		return "", &MintError{Reason: "AppNotConfigured", Message: "GitHub App ID and private key are required"}
	}
	now := time.Now().UTC()
	hdrJSON, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsJSON, _ := json.Marshal(map[string]any{
		"iat": now.Add(-60 * time.Second).Unix(),
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": m.AppID,
	})
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(claimsJSON)
	sum := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, m.PrivateKey, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// MintRepoToken resolves the repository's GitHub App installation and requests an
// installation token restricted to that single repository and `contents: read|write`.
func (m *GitHubAppMinter) MintRepoToken(ctx context.Context, owner, repo, contentsPerm string) (string, int64, time.Time, error) {
	appJWT, err := m.signAppJWT()
	if err != nil {
		return "", 0, time.Time{}, err
	}
	hc := m.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	base := strings.TrimRight(m.APIBaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}

	instReq, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/repos/%s/%s/installation", base, owner, repo), nil)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	instReq.Header.Set("Authorization", "Bearer "+appJWT)
	instReq.Header.Set("Accept", "application/vnd.github+json")
	instResp, err := hc.Do(instReq)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	instBody, _ := io.ReadAll(instResp.Body)
	_ = instResp.Body.Close()
	if instResp.StatusCode == http.StatusNotFound {
		return "", 0, time.Time{}, &MintError{Reason: "AppNotInstalled", Message: fmt.Sprintf("GitHub App %s is not installed on %s/%s", m.AppID, owner, repo)}
	}
	if instResp.StatusCode < 200 || instResp.StatusCode >= 300 {
		return "", 0, time.Time{}, &MintError{Reason: "InstallationLookupFailed", Message: fmt.Sprintf("GET installation returned HTTP %d: %s", instResp.StatusCode, strings.TrimSpace(string(instBody)))}
	}
	var instOut struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(instBody, &instOut); err != nil || instOut.ID <= 0 {
		return "", 0, time.Time{}, &MintError{Reason: "InstallationLookupFailed", Message: "invalid installation response"}
	}

	payload, _ := json.Marshal(map[string]any{
		"repositories": []string{repo},
		"permissions":  map[string]string{"contents": contentsPerm},
	})
	tokReq, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", base, instOut.ID), bytes.NewReader(payload))
	if err != nil {
		return "", 0, time.Time{}, err
	}
	tokReq.Header.Set("Authorization", "Bearer "+appJWT)
	tokReq.Header.Set("Accept", "application/vnd.github+json")
	tokReq.Header.Set("Content-Type", "application/json")
	tokResp, err := hc.Do(tokReq)
	if err != nil {
		return "", 0, time.Time{}, err
	}
	tokBody, _ := io.ReadAll(tokResp.Body)
	_ = tokResp.Body.Close()
	if tokResp.StatusCode == http.StatusNotFound || tokResp.StatusCode == http.StatusUnprocessableEntity || tokResp.StatusCode == http.StatusForbidden {
		return "", 0, time.Time{}, &MintError{Reason: "AppNotInstalled", Message: fmt.Sprintf("GitHub App cannot access %s/%s (HTTP %d)", owner, repo, tokResp.StatusCode)}
	}
	if tokResp.StatusCode < 200 || tokResp.StatusCode >= 300 {
		return "", 0, time.Time{}, &MintError{Reason: "TokenMintFailed", Message: fmt.Sprintf("access_tokens returned HTTP %d: %s", tokResp.StatusCode, strings.TrimSpace(string(tokBody)))}
	}
	var tokOut struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(tokBody, &tokOut); err != nil || tokOut.Token == "" {
		return "", 0, time.Time{}, &MintError{Reason: "TokenMintFailed", Message: "empty installation token response"}
	}
	expAt, err := time.Parse(time.RFC3339, tokOut.ExpiresAt)
	if err != nil {
		expAt = time.Now().UTC().Add(time.Hour)
	}
	return tokOut.Token, instOut.ID, expAt, nil
}

type trackedToken struct {
	Namespace    string
	SecretName   string
	Owner        string
	Repo         string
	ContentsPerm string
	ExpiresAt    time.Time
}

// Reconciler reconciles RepositoryToken CRDs in Kubernetes clusters.
type Reconciler struct {
	K8s       client.Client
	Clientset kubernetes.Interface
	Minter    TokenMinter
	Namespace string
	Interval  time.Duration

	mu     sync.Mutex
	active map[string]*trackedToken
}

// Run polls and renews RepositoryToken resources until ctx is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	interval := r.Interval
	if interval <= 0 {
		interval = 15 * time.Second
	}
	_ = r.ReconcileOnce(ctx)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = r.ReconcileOnce(ctx)
		}
	}
}

// ReconcileOnce reconciles all RepositoryToken resources once.
func (r *Reconciler) ReconcileOnce(ctx context.Context) error {
	if r == nil || r.K8s == nil || r.Clientset == nil || r.Minter == nil {
		return nil
	}
	var opts []client.ListOption
	if r.Namespace != "" {
		opts = append(opts, client.InNamespace(r.Namespace))
	}
	var list computev1alpha1.RepositoryTokenList
	if err := r.K8s.List(ctx, &list, opts...); err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[string]*trackedToken{}
	}
	seen := make(map[string]bool, len(list.Items))
	for i := range list.Items {
		item := list.Items[i]
		// This controller mints GitHub App tokens: it serves `github` declarations only (ADR-126 §3).
		if item.Spec.Host != "github" {
			continue
		}
		key := item.Namespace + "/" + item.Name
		seen[key] = true
		r.reconcileOneLocked(ctx, &item, key)
	}
	for key, prev := range r.active {
		if !seen[key] {
			_ = r.Clientset.CoreV1().Secrets(prev.Namespace).Delete(ctx, prev.SecretName, metav1.DeleteOptions{})
			delete(r.active, key)
		}
	}
	return nil
}

func (r *Reconciler) reconcileOneLocked(ctx context.Context, decl *computev1alpha1.RepositoryToken, key string) {
	ns := decl.Namespace
	if ns == "" {
		ns = "default"
	}
	owner := strings.TrimSpace(decl.Spec.Repository.Owner)
	repo := strings.TrimSpace(decl.Spec.Repository.Name)
	perm := strings.ToLower(strings.TrimSpace(decl.Spec.Permissions.Contents))
	secretName := strings.TrimSpace(decl.Spec.SecretName)
	prev := r.active[key]

	setFailure := func(reason, msg string) {
		if prev != nil {
			_ = r.Clientset.CoreV1().Secrets(prev.Namespace).Delete(ctx, prev.SecretName, metav1.DeleteOptions{})
			delete(r.active, key)
		}
		cp := decl.DeepCopy()
		cp.Status.ObservedGeneration = decl.Generation
		cp.Status.ExpiresAt = nil
		meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
			Type:               "Ready",
			Status:             metav1.ConditionFalse,
			ObservedGeneration: decl.Generation,
			Reason:             reason,
			Message:            msg,
		})
		_ = r.K8s.Status().Update(ctx, cp)
	}

	if owner == "" || repo == "" || secretName == "" {
		setFailure("InvalidSpec", "repository.owner, repository.name, and secretName are required")
		return
	}
	if perm != "read" && perm != "write" {
		setFailure("InvalidPermissions", fmt.Sprintf("permissions.contents must be 'read' or 'write', got %q", perm))
		return
	}

	needsMint := prev == nil ||
		prev.Owner != owner ||
		prev.Repo != repo ||
		prev.ContentsPerm != perm ||
		prev.SecretName != secretName ||
		time.Until(prev.ExpiresAt) <= minRenewalLead
	if !needsMint {
		return
	}

	if prev != nil && prev.SecretName != "" && prev.SecretName != secretName {
		_ = r.Clientset.CoreV1().Secrets(ns).Delete(ctx, prev.SecretName, metav1.DeleteOptions{})
	}

	tok, instID, expAt, err := r.Minter.MintRepoToken(ctx, owner, repo, perm)
	if err != nil {
		reason := "TokenMintFailed"
		var me *MintError
		if errors.As(err, &me) && me.Reason != "" {
			reason = me.Reason
		}
		setFailure(reason, err.Error())
		return
	}

	if err := r.upsertSecret(ctx, decl, secretName, tok); err != nil {
		setFailure("SecretWriteFailed", err.Error())
		return
	}

	now := time.Now().UTC()
	r.active[key] = &trackedToken{
		Namespace:    ns,
		SecretName:   secretName,
		Owner:        owner,
		Repo:         repo,
		ContentsPerm: perm,
		ExpiresAt:    expAt,
	}

	cp := decl.DeepCopy()
	cp.Status.ObservedGeneration = decl.Generation
	cp.Status.InstallationID = instID
	cp.Status.ExpiresAt = &metav1.Time{Time: expAt}
	cp.Status.LastRenewedAt = &metav1.Time{Time: now}
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type:               "Ready",
		Status:             metav1.ConditionTrue,
		ObservedGeneration: decl.Generation,
		Reason:             "TokenReady",
		Message:            fmt.Sprintf("Installation token for %s/%s (%s) is current", owner, repo, perm),
	})
	_ = r.K8s.Status().Update(ctx, cp)
}

func (r *Reconciler) upsertSecret(ctx context.Context, decl *computev1alpha1.RepositoryToken, secretName, tok string) error {
	ns := decl.Namespace
	if ns == "" {
		ns = "default"
	}
	basicVal := []byte(base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok)))
	ownerRef := metav1.OwnerReference{
		APIVersion: computev1alpha1.GroupVersion.String(),
		Kind:       "RepositoryToken",
		Name:       decl.Name,
		UID:        decl.UID,
	}
	existing, err := r.Clientset.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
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
		_, updErr := r.Clientset.CoreV1().Secrets(ns).Update(ctx, cp, metav1.UpdateOptions{})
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
	_, createErr := r.Clientset.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{})
	return createErr
}
