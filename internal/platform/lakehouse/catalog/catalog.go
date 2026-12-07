// Package catalog implements Lakekeeper catalog reconciliation, deactivation,
// purge, and restore orphan-removal safeguards for hub-operator and kakt emu
// (ADR-118 §3, §6, §10). It holds no Kubernetes Lease or database slot logic.
package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/lakehouse"
)

// DefaultSoftDeleteExpirationSeconds matches Lakekeeper's 7-day soft-delete retention window.
const DefaultSoftDeleteExpirationSeconds int64 = 7 * 24 * 60 * 60

// TokenProvider returns a short-lived admin Bearer token for Lakekeeper API calls.
type TokenProvider func(ctx context.Context) (string, error)

// PrefixDeleter removes all objects under an app's Warehouse storage prefix during purge.
type PrefixDeleter interface {
	DeletePrefix(ctx context.Context, bucket, prefix string) error
}

// Principals identifies the declared Lakekeeper actors for one application/warehouse.
// Every field comes from declaration; none is defaulted silently.
type Principals struct {
	Reconciler  string
	Executor    string
	OLake       string
	Maintenance string
}

// Validate ensures every declared principal identity is present.
func (p Principals) Validate() error {
	for field, val := range map[string]string{
		"principals.reconciler":  p.Reconciler,
		"principals.executor":    p.Executor,
		"principals.olake":       p.OLake,
		"principals.maintenance": p.Maintenance,
	} {
		if strings.TrimSpace(val) == "" {
			return &lakehouse.MissingFieldError{Field: field}
		}
	}
	return nil
}

// Config configures the lease-free Lakekeeper catalog reconciler (ADR-118 §3).
type Config struct {
	LakekeeperURL               string
	TokenProvider               TokenProvider
	HTTPClient                  *http.Client
	ProjectName                 string
	WarehouseName               string
	StoragePrefix               string
	S3Endpoint                  string
	S3Region                    string
	S3AccessKey                 string
	S3SecretKey                 string
	Bucket                      string
	SoftDeleteExpirationSeconds int64
	Principals                  Principals
	PrefixDeleter               PrefixDeleter
	OrphanMarkStore             OrphanSuspensionStore
	ExtraSecrets                []string
	OnEvent                     func(target, message string)
}

// Result reports converged Lakekeeper catalog state, strictly redacted.
type Result struct {
	ProjectName    string                `json:"projectName"`
	WarehouseName  string                `json:"warehouseName"`
	ProjectID      string                `json:"projectId,omitempty"`
	WarehouseID    string                `json:"warehouseId,omitempty"`
	ManagedAccess  bool                  `json:"managedAccess"`
	DeleteProfile  string                `json:"deleteProfile"`
	Namespaces     []string              `json:"namespaces"`
	DriftRepaired  []string              `json:"driftRepaired,omitempty"`
	Conditions     []lakehouse.Condition `json:"conditions,omitempty"`
	IdempotentNoOp bool                  `json:"idempotentNoOp"`
	CompletedAt    time.Time             `json:"completedAt"`
}

// DeactivateResult reports warehouse deactivation and grant revocation.
type DeactivateResult struct {
	ProjectID      string                `json:"projectId"`
	WarehouseID    string                `json:"warehouseId"`
	Protected      bool                  `json:"protected"`
	Deactivated    bool                  `json:"deactivated"`
	RevokedTargets []string              `json:"revokedTargets,omitempty"`
	Conditions     []lakehouse.Condition `json:"conditions,omitempty"`
	CompletedAt    time.Time             `json:"completedAt"`
}

// PurgeResult reports ordered purge steps (tables -> warehouse -> prefix -> project).
type PurgeResult struct {
	ProjectID        string                `json:"projectId,omitempty"`
	WarehouseID      string                `json:"warehouseId,omitempty"`
	DroppedTables    []string              `json:"droppedTables,omitempty"`
	DroppedViews     []string              `json:"droppedViews,omitempty"`
	WarehouseDeleted bool                  `json:"warehouseDeleted"`
	PrefixDeleted    bool                  `json:"prefixDeleted"`
	ProjectDeleted   bool                  `json:"projectDeleted"`
	Conditions       []lakehouse.Condition `json:"conditions,omitempty"`
	CompletedAt      time.Time             `json:"completedAt"`
}

// Reconciler converges Lakekeeper projects, warehouses, namespaces, baseline grants,
// deactivation, purge, and restore orphan-removal suspensions without acquiring any Lease.
type Reconciler struct {
	mu         sync.Mutex
	cfg        Config
	httpClient *http.Client
	lastResult *Result
}

// New constructs a catalog Reconciler and validates required declaration fields.
func New(cfg Config) (*Reconciler, error) {
	if err := validateConfig(&cfg); err != nil {
		return nil, err
	}
	return &Reconciler{
		cfg:        cfg,
		httpClient: cfg.HTTPClient,
	}, nil
}

func validateConfig(cfg *Config) error {
	if strings.TrimSpace(cfg.LakekeeperURL) == "" {
		return &lakehouse.MissingFieldError{Field: "lakekeeperURL"}
	}
	cfg.LakekeeperURL = strings.TrimRight(strings.TrimSpace(cfg.LakekeeperURL), "/")
	if strings.TrimSpace(cfg.ProjectName) == "" {
		return &lakehouse.MissingFieldError{Field: "projectName"}
	}
	if strings.TrimSpace(cfg.WarehouseName) == "" {
		return &lakehouse.MissingFieldError{Field: "warehouseName"}
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return &lakehouse.MissingFieldError{Field: "bucket"}
	}
	if strings.TrimSpace(cfg.S3Endpoint) == "" {
		return &lakehouse.MissingFieldError{Field: "s3Endpoint"}
	}
	if strings.TrimSpace(cfg.S3Region) == "" {
		return &lakehouse.MissingFieldError{Field: "s3Region"}
	}
	if strings.TrimSpace(cfg.S3AccessKey) == "" {
		return &lakehouse.MissingFieldError{Field: "s3AccessKey"}
	}
	if strings.TrimSpace(cfg.S3SecretKey) == "" {
		return &lakehouse.MissingFieldError{Field: "s3SecretKey"}
	}
	if cfg.SoftDeleteExpirationSeconds <= 0 {
		return &lakehouse.MissingFieldError{Field: "softDeleteExpirationSeconds"}
	}
	if err := cfg.Principals.Validate(); err != nil {
		return err
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return nil
}

// LastResult returns a redacted copy of the last converged Result.
func (r *Reconciler) LastResult() *Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastResult == nil {
		return nil
	}
	cp := *r.lastResult
	cp.DriftRepaired = append([]string(nil), r.lastResult.DriftRepaired...)
	cp.Namespaces = append([]string(nil), r.lastResult.Namespaces...)
	cp.Conditions = append([]lakehouse.Condition(nil), r.lastResult.Conditions...)
	return &cp
}

// Reconcile converges Project, Warehouse (soft-delete + Managed Access disabled),
// `_raw` and `tenants` root namespaces, and baseline grants on declared principals only.
func (r *Reconciler) Reconcile(ctx context.Context) (Result, error) {
	token, err := r.bearerToken(ctx)
	if err != nil {
		return Result{}, r.redactErr(err)
	}
	if err := r.ensureBootstrapped(ctx, token); err != nil {
		return Result{}, r.redactErr(err)
	}

	var drift []string
	projID, projDrift, err := r.ensureProject(ctx, token)
	if err != nil {
		return Result{}, r.redactErr(err)
	}
	drift = append(drift, projDrift...)

	whID, whDrift, err := r.ensureWarehouse(ctx, token, projID)
	if err != nil {
		return Result{}, r.redactErr(err)
	}
	drift = append(drift, whDrift...)

	namespaces := []string{"_raw", "tenants"}
	nsIDs, nsDrift, err := r.ensureNamespaces(ctx, token, whID, namespaces)
	if err != nil {
		return Result{}, r.redactErr(err)
	}
	drift = append(drift, nsDrift...)

	grantDrift, err := r.ensureBaselineGrants(ctx, token, projID, whID, nsIDs)
	if err != nil {
		return Result{}, r.redactErr(err)
	}
	drift = append(drift, grantDrift...)

	secrets := r.secretValues()
	redactedDrift := lakehouse.RedactStrings(drift, secrets...)
	conds := lakehouse.RedactConditions([]lakehouse.Condition{{
		Type:    "CatalogReady",
		Status:  "True",
		Reason:  "Reconciled",
		Message: fmt.Sprintf("project=%s warehouse=%s drift=%d", r.cfg.ProjectName, r.cfg.WarehouseName, len(redactedDrift)),
	}}, secrets...)

	res := Result{
		ProjectName:    r.cfg.ProjectName,
		WarehouseName:  r.cfg.WarehouseName,
		ProjectID:      projID,
		WarehouseID:    whID,
		ManagedAccess:  false,
		DeleteProfile:  "soft",
		Namespaces:     namespaces,
		DriftRepaired:  redactedDrift,
		Conditions:     conds,
		IdempotentNoOp: len(redactedDrift) == 0,
		CompletedAt:    time.Now().UTC(),
	}

	r.mu.Lock()
	r.lastResult = &res
	r.mu.Unlock()

	r.emit("catalog/"+r.cfg.WarehouseName, fmt.Sprintf("lakehouse catalog reconciled warehouse=%s noop=%v drift=%d", r.cfg.WarehouseName, res.IdempotentNoOp, len(redactedDrift)))
	return res, nil
}

// Deactivate marks the Warehouse protected and inactive while preserving Project,
// Warehouse, and storage prefixes, and revokes reconciler and executor baseline grants.
func (r *Reconciler) Deactivate(ctx context.Context) (DeactivateResult, error) {
	token, err := r.bearerToken(ctx)
	if err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}
	projID, err := r.findProjectID(ctx, token)
	if err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}
	if projID == "" {
		return DeactivateResult{}, r.redactErr(fmt.Errorf("cannot deactivate warehouse %q: project %q not found", r.cfg.WarehouseName, r.cfg.ProjectName))
	}
	whID, err := r.findWarehouseID(ctx, token, projID)
	if err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}
	if whID == "" {
		return DeactivateResult{}, r.redactErr(fmt.Errorf("cannot deactivate warehouse %q: not found in project %q", r.cfg.WarehouseName, r.cfg.ProjectName))
	}

	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/warehouse/"+whID+"/protection", map[string]any{"protected": true}, nil); err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/warehouse/"+whID+"/deactivate", nil, nil); err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}

	var revoked []string
	revokeFrom := func(path, target string, candidates []map[string]any) error {
		present, err := r.listAssignments(ctx, token, path)
		if err != nil {
			return err
		}
		var deletes []map[string]any
		for _, c := range candidates {
			u, _ := c["user"].(string)
			t, _ := c["type"].(string)
			if present[u+"|"+t] {
				deletes = append(deletes, c)
			}
		}
		if len(deletes) == 0 {
			return nil
		}
		if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, path, map[string]any{"deletes": deletes}, nil); err != nil {
			return err
		}
		revoked = append(revoked, target)
		return nil
	}

	if err := revokeFrom("/management/v1/permissions/project/"+projID+"/assignments", "project/"+r.cfg.ProjectName, []map[string]any{
		{"user": r.cfg.Principals.Reconciler, "type": "role_creator"},
	}); err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}

	nsIDs, err := r.listNamespaceIDs(ctx, token, whID)
	if err != nil {
		return DeactivateResult{}, r.redactErr(err)
	}
	if uid := nsIDs["_raw"]; uid != "" {
		if err := revokeFrom("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/_raw", []map[string]any{
			{"user": r.cfg.Principals.Reconciler, "type": "describe"},
			{"user": r.cfg.Principals.Executor, "type": "select"},
			{"user": r.cfg.Principals.Executor, "type": "describe"},
		}); err != nil {
			return DeactivateResult{}, r.redactErr(err)
		}
	}
	if uid := nsIDs["tenants"]; uid != "" {
		if err := revokeFrom("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/tenants", []map[string]any{
			{"user": r.cfg.Principals.Reconciler, "type": "create"},
			{"user": r.cfg.Principals.Reconciler, "type": "describe"},
			{"user": r.cfg.Principals.Executor, "type": "select"},
			{"user": r.cfg.Principals.Executor, "type": "describe"},
		}); err != nil {
			return DeactivateResult{}, r.redactErr(err)
		}
	}

	conds := lakehouse.RedactConditions([]lakehouse.Condition{{
		Type:    "WarehouseDeactivated",
		Status:  "True",
		Reason:  "Deactivated",
		Message: fmt.Sprintf("deactivated warehouse=%s revoked=%d", r.cfg.WarehouseName, len(revoked)),
	}}, r.secretValues()...)
	res := DeactivateResult{
		ProjectID:      projID,
		WarehouseID:    whID,
		Protected:      true,
		Deactivated:    true,
		RevokedTargets: lakehouse.RedactStrings(revoked, r.secretValues()...),
		Conditions:     conds,
		CompletedAt:    time.Now().UTC(),
	}
	r.emit("catalog/"+r.cfg.WarehouseName, fmt.Sprintf("deactivated warehouse=%s protected=true revoked=%d", r.cfg.WarehouseName, len(revoked)))
	return res, nil
}

// Purge deletes catalog tables/views, deletes the Warehouse, deletes the storage prefix,
// and deletes the parent Project only when no Warehouses remain in it (ADR-118 §10).
func (r *Reconciler) Purge(ctx context.Context) (PurgeResult, error) {
	if r.cfg.PrefixDeleter == nil {
		return PurgeResult{}, &lakehouse.MissingFieldError{Field: "prefixDeleter"}
	}
	token, err := r.bearerToken(ctx)
	if err != nil {
		return PurgeResult{}, r.redactErr(err)
	}

	var res PurgeResult
	projID, err := r.findProjectID(ctx, token)
	if err != nil {
		return PurgeResult{}, r.redactErr(err)
	}
	res.ProjectID = projID

	if projID != "" {
		whID, err := r.findWarehouseID(ctx, token, projID)
		if err != nil {
			return PurgeResult{}, r.redactErr(err)
		}
		res.WarehouseID = whID
		if whID != "" {
			droppedTables, droppedViews, err := r.purgeWarehouseObjects(ctx, token, whID)
			if err != nil {
				return PurgeResult{}, r.redactErr(err)
			}
			res.DroppedTables = droppedTables
			res.DroppedViews = droppedViews

			if _, err := r.lakekeeperDo(ctx, token, http.MethodDelete, "/management/v1/warehouse/"+whID+"?force=true", nil, nil); err != nil {
				return PurgeResult{}, r.redactErr(err)
			}
			res.WarehouseDeleted = true
		}
	}

	prefix := strings.TrimLeft(r.cfg.StoragePrefix, "/")
	if prefix == "" {
		prefix = strings.ReplaceAll(r.cfg.ProjectName, "_", "/") + "/"
	}
	if err := r.cfg.PrefixDeleter.DeletePrefix(ctx, r.cfg.Bucket, prefix); err != nil {
		return PurgeResult{}, r.redactErr(err)
	}
	res.PrefixDeleted = true

	if projID != "" {
		remaining, err := r.listProjectWarehouses(ctx, token, projID)
		if err != nil {
			return PurgeResult{}, r.redactErr(err)
		}
		if len(remaining) == 0 {
			if _, err := r.lakekeeperDoHeaders(ctx, token, map[string]string{"x-project-id": projID}, http.MethodDelete, "/management/v1/project", nil, nil); err != nil {
				return PurgeResult{}, r.redactErr(err)
			}
			res.ProjectDeleted = true
		}
	}

	res.CompletedAt = time.Now().UTC()
	res.Conditions = lakehouse.RedactConditions([]lakehouse.Condition{{
		Type:    "WarehousePurged",
		Status:  "True",
		Reason:  "Purged",
		Message: fmt.Sprintf("purged warehouse=%s tables=%d prefixDeleted=%v projectDeleted=%v", r.cfg.WarehouseName, len(res.DroppedTables), res.PrefixDeleted, res.ProjectDeleted),
	}}, r.secretValues()...)
	r.emit("catalog/"+r.cfg.WarehouseName, res.Conditions[0].Message)
	return res, nil
}

func (r *Reconciler) purgeWarehouseObjects(ctx context.Context, token, whID string) ([]string, []string, error) {
	allNS, err := r.collectNamespacesDepthFirst(ctx, token, whID, nil)
	if err != nil {
		return nil, nil, err
	}

	var droppedTables, droppedViews []string
	// Drop tables/views first, then empty child namespaces from deepest to root.
	for i := len(allNS) - 1; i >= 0; i-- {
		nsParts := allNS[i]
		nsEscaped := encodeNamespaceParts(nsParts)
		nsLabel := strings.Join(nsParts, ".")

		var viewResp struct {
			Identifiers []struct {
				Name string `json:"name"`
			} `json:"identifiers"`
		}
		if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/catalog/v1/"+whID+"/namespaces/"+nsEscaped+"/views", nil, &viewResp); err != nil {
			return nil, nil, err
		}
		for _, v := range viewResp.Identifiers {
			if _, err := r.lakekeeperDo(ctx, token, http.MethodDelete, "/catalog/v1/"+whID+"/namespaces/"+nsEscaped+"/views/"+url.PathEscape(v.Name), nil, nil); err != nil {
				return nil, nil, err
			}
			droppedViews = append(droppedViews, nsLabel+"."+v.Name)
		}

		var tblResp struct {
			Identifiers []struct {
				Name string `json:"name"`
			} `json:"identifiers"`
		}
		if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/catalog/v1/"+whID+"/namespaces/"+nsEscaped+"/tables", nil, &tblResp); err != nil {
			return nil, nil, err
		}
		for _, tbl := range tblResp.Identifiers {
			if _, err := r.lakekeeperDo(ctx, token, http.MethodDelete, "/catalog/v1/"+whID+"/namespaces/"+nsEscaped+"/tables/"+url.PathEscape(tbl.Name)+"?purgeRequested=true", nil, nil); err != nil {
				return nil, nil, err
			}
			droppedTables = append(droppedTables, nsLabel+"."+tbl.Name)
		}

		if _, err := r.lakekeeperDo(ctx, token, http.MethodDelete, "/catalog/v1/"+whID+"/namespaces/"+nsEscaped, nil, nil); err != nil {
			return nil, nil, err
		}
	}
	return droppedTables, droppedViews, nil
}

func (r *Reconciler) collectNamespacesDepthFirst(ctx context.Context, token, whID string, parent []string) ([][]string, error) {
	return r.collectNamespacesDepthFirstSeen(ctx, token, whID, parent, map[string]bool{})
}

func (r *Reconciler) collectNamespacesDepthFirstSeen(ctx context.Context, token, whID string, parent []string, seen map[string]bool) ([][]string, error) {
	path := "/catalog/v1/" + whID + "/namespaces"
	if len(parent) > 0 {
		path += "?parent=" + url.QueryEscape(strings.Join(parent, "\x1f"))
	}
	var resp struct {
		Namespaces [][]string `json:"namespaces"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	sort.Slice(resp.Namespaces, func(i, j int) bool {
		return strings.Join(resp.Namespaces[i], ".") < strings.Join(resp.Namespaces[j], ".")
	})
	var out [][]string
	for _, ns := range resp.Namespaces {
		if len(ns) == 0 {
			continue
		}
		key := strings.Join(ns, "\x1f")
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, ns)
		children, err := r.collectNamespacesDepthFirstSeen(ctx, token, whID, ns, seen)
		if err != nil {
			return nil, err
		}
		out = append(out, children...)
	}
	return out, nil
}

func encodeNamespaceParts(parts []string) string {
	return url.PathEscape(strings.Join(parts, "\x1f"))
}

func (r *Reconciler) bearerToken(ctx context.Context) (string, error) {
	if r.cfg.TokenProvider == nil {
		return "", nil
	}
	return r.cfg.TokenProvider(ctx)
}

func (r *Reconciler) lakekeeperDo(ctx context.Context, token, method, path string, reqBody, respOut any) (int, error) {
	return r.lakekeeperDoHeaders(ctx, token, nil, method, path, reqBody, respOut)
}

func (r *Reconciler) lakekeeperDoHeaders(ctx context.Context, token string, headers map[string]string, method, path string, reqBody, respOut any) (int, error) {
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return 0, err
		}
		bodyReader = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, r.cfg.LakekeeperURL+path, bodyReader)
	if err != nil {
		return 0, err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return resp.StatusCode, fmt.Errorf("lakekeeper %s %s -> HTTP %d: %s", method, path, resp.StatusCode, lakehouse.RedactSecrets(string(raw), r.secretValues()...))
	}
	if respOut != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

func (r *Reconciler) ensureBootstrapped(ctx context.Context, token string) error {
	var info struct {
		Bootstrapped bool `json:"bootstrapped"`
	}
	if code, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/management/v1/info", nil, &info); err == nil && code < 400 && info.Bootstrapped {
		return nil
	}
	_, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/bootstrap", map[string]any{
		"accept-terms-of-use": true,
		"is-operator":         true,
	}, nil)
	return err
}

func (r *Reconciler) findProjectID(ctx context.Context, token string) (string, error) {
	var listResp struct {
		Projects []struct {
			ProjectID   string `json:"project-id"`
			ProjectName string `json:"project-name"`
		} `json:"projects"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/management/v1/project-list", nil, &listResp); err != nil {
		return "", err
	}
	for _, p := range listResp.Projects {
		if p.ProjectName == r.cfg.ProjectName {
			return p.ProjectID, nil
		}
	}
	return "", nil
}

func (r *Reconciler) ensureProject(ctx context.Context, token string) (string, []string, error) {
	id, err := r.findProjectID(ctx, token)
	if err == nil && id != "" {
		return id, nil, nil
	}
	var createResp struct {
		ProjectID string `json:"project-id"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/project", map[string]any{
		"project-name": r.cfg.ProjectName,
	}, &createResp); err != nil {
		return "", nil, err
	}
	return createResp.ProjectID, []string{"created project " + r.cfg.ProjectName}, nil
}

type warehouseEntry struct {
	WarehouseID   string `json:"warehouse-id"`
	ID            string `json:"id"`
	Name          string `json:"name"`
	DeleteProfile *struct {
		Type              string `json:"type"`
		ExpirationSeconds int64  `json:"expiration-seconds,omitempty"`
	} `json:"delete-profile,omitempty"`
}

func (r *Reconciler) listProjectWarehouses(ctx context.Context, token, projID string) ([]warehouseEntry, error) {
	var listResp struct {
		Warehouses []warehouseEntry `json:"warehouses"`
	}
	var hdrs map[string]string
	if projID != "" {
		hdrs = map[string]string{"x-project-id": projID}
	}
	if _, err := r.lakekeeperDoHeaders(ctx, token, hdrs, http.MethodGet, "/management/v1/warehouse", nil, &listResp); err != nil {
		return nil, err
	}
	return listResp.Warehouses, nil
}

func (r *Reconciler) findWarehouseID(ctx context.Context, token, projID string) (string, error) {
	whs, err := r.listProjectWarehouses(ctx, token, projID)
	if err != nil {
		return "", err
	}
	for _, w := range whs {
		if w.Name == r.cfg.WarehouseName {
			if w.WarehouseID != "" {
				return w.WarehouseID, nil
			}
			return w.ID, nil
		}
	}
	return "", nil
}

func (r *Reconciler) ensureWarehouse(ctx context.Context, token, projID string) (string, []string, error) {
	var drift []string
	if whs, err := r.listProjectWarehouses(ctx, token, projID); err == nil {
		for _, w := range whs {
			if w.Name == r.cfg.WarehouseName {
				whID := w.WarehouseID
				if whID == "" {
					whID = w.ID
				}
				if maDrift := r.ensureManagedAccessDisabled(ctx, token, whID, "warehouse "+w.Name); maDrift != "" {
					drift = append(drift, maDrift)
				}
				if w.DeleteProfile != nil && (w.DeleteProfile.Type != "soft" || w.DeleteProfile.ExpirationSeconds != r.cfg.SoftDeleteExpirationSeconds) {
					if dpDrift := r.ensureSoftDeleteProfile(ctx, token, whID, w.Name); dpDrift != "" {
						drift = append(drift, dpDrift)
					}
				}
				return whID, drift, nil
			}
		}
	}

	var createResp struct {
		WarehouseID string `json:"warehouse-id"`
	}
	storageProfile := map[string]any{
		"type":                        "s3",
		"bucket":                      r.cfg.Bucket,
		"endpoint":                    r.cfg.S3Endpoint,
		"region":                      r.cfg.S3Region,
		"path-style-access":           true,
		"sts-enabled":                 false,
		"flavor":                      "s3-compat",
		"allow-alternative-protocols": true,
	}
	if p := strings.Trim(r.cfg.StoragePrefix, "/"); p != "" {
		storageProfile["key-prefix"] = p
	}
	payload := map[string]any{
		"warehouse-name":  r.cfg.WarehouseName,
		"project-id":      projID,
		"storage-profile": storageProfile,
		"delete-profile": map[string]any{
			"type":               "soft",
			"expiration-seconds": r.cfg.SoftDeleteExpirationSeconds,
		},
		"storage-credential": map[string]any{
			"type":              "s3",
			"credential-type":   "access-key",
			"access-key-id":     r.cfg.S3AccessKey,
			"secret-access-key": r.cfg.S3SecretKey,
		},
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/warehouse", payload, &createResp); err != nil {
		return "", nil, err
	}
	drift = append(drift, "created warehouse "+r.cfg.WarehouseName)
	_ = r.ensureManagedAccessDisabled(ctx, token, createResp.WarehouseID, "warehouse "+r.cfg.WarehouseName)
	return createResp.WarehouseID, drift, nil
}

func (r *Reconciler) ensureSoftDeleteProfile(ctx context.Context, token, whID, name string) string {
	_, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/warehouse/"+whID+"/delete-profile", map[string]any{
		"delete-profile": map[string]any{
			"type":               "soft",
			"expiration-seconds": r.cfg.SoftDeleteExpirationSeconds,
		},
	}, nil)
	if err != nil {
		return ""
	}
	return "repaired delete-profile=soft on warehouse " + name
}

func (r *Reconciler) ensureManagedAccessDisabled(ctx context.Context, token, whID, label string) string {
	var state struct {
		ManagedAccess bool `json:"managed-access"`
	}
	getPath := "/management/v1/permissions/warehouse/" + whID
	postPath := getPath + "/managed-access"
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, getPath, nil, &state); err == nil && state.ManagedAccess {
		if _, pErr := r.lakekeeperDo(ctx, token, http.MethodPost, postPath, map[string]any{"managed-access": false}, nil); pErr == nil {
			return "repaired managed-access=false on " + label
		}
	}
	return ""
}

func (r *Reconciler) listNamespaceIDs(ctx context.Context, token, whID string) (map[string]string, error) {
	var existing struct {
		Namespaces     [][]string `json:"namespaces"`
		NamespaceUUIDs []string   `json:"namespace-uuids"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/catalog/v1/"+whID+"/namespaces?returnUuids=true", nil, &existing); err != nil {
		return nil, err
	}
	have := map[string]string{}
	for i, parts := range existing.Namespaces {
		if len(parts) > 0 {
			uid := ""
			if i < len(existing.NamespaceUUIDs) {
				uid = existing.NamespaceUUIDs[i]
			}
			have[strings.Join(parts, ".")] = uid
		}
	}
	return have, nil
}

func (r *Reconciler) ensureNamespaces(ctx context.Context, token, whID string, namespaces []string) (map[string]string, []string, error) {
	var drift []string
	have, err := r.listNamespaceIDs(ctx, token, whID)
	if err != nil {
		return nil, nil, err
	}
	createdAny := false
	for _, ns := range namespaces {
		if _, ok := have[ns]; ok {
			continue
		}
		var createResp struct {
			Properties map[string]string `json:"properties"`
		}
		if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/catalog/v1/"+whID+"/namespaces", map[string]any{
			"namespace":  []string{ns},
			"properties": map[string]string{},
		}, &createResp); err != nil {
			return nil, nil, err
		}
		if uid := createResp.Properties["namespace_id"]; uid != "" {
			have[ns] = uid
		}
		createdAny = true
		drift = append(drift, "created namespace "+ns)
	}
	if createdAny {
		if refreshed, err := r.listNamespaceIDs(ctx, token, whID); err == nil {
			have = refreshed
		}
	}
	return have, drift, nil
}

func (r *Reconciler) listAssignments(ctx context.Context, token, targetPath string) (map[string]bool, error) {
	var cur struct {
		Assignments []struct {
			User string `json:"user"`
			Role string `json:"role"`
			Type string `json:"type"`
		} `json:"assignments"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, targetPath, nil, &cur); err != nil {
		return nil, err
	}
	have := make(map[string]bool, len(cur.Assignments))
	for _, a := range cur.Assignments {
		have[a.User+"|"+a.Type] = true
	}
	return have, nil
}

// ensureBaselineGrants enforces ADR-118 §6 baseline grants exclusively on the
// Project, Warehouse, _raw, and tenants root using declared principals only.
func (r *Reconciler) ensureBaselineGrants(ctx context.Context, token, projID, whID string, nsIDs map[string]string) ([]string, error) {
	var drift []string
	applyAssign := func(targetPath, label string, writes []map[string]any) error {
		have, err := r.listAssignments(ctx, token, targetPath)
		if err != nil {
			return err
		}
		var missing []map[string]any
		for _, w := range writes {
			u, _ := w["user"].(string)
			t, _ := w["type"].(string)
			if !have[u+"|"+t] {
				missing = append(missing, w)
			}
		}
		if len(missing) == 0 {
			return nil
		}
		if _, pErr := r.lakekeeperDo(ctx, token, http.MethodPost, targetPath, map[string]any{"writes": missing}, nil); pErr != nil {
			return pErr
		}
		drift = append(drift, "restored baseline grants on "+label)
		return nil
	}

	p := r.cfg.Principals
	if err := applyAssign("/management/v1/permissions/project/"+projID+"/assignments", "project/"+r.cfg.ProjectName, []map[string]any{
		{"user": p.Reconciler, "type": "role_creator"},
	}); err != nil {
		return nil, err
	}
	if err := applyAssign("/management/v1/permissions/warehouse/"+whID+"/assignments", "warehouse/"+r.cfg.WarehouseName, []map[string]any{
		{"user": p.Maintenance, "type": "create"},
		{"user": p.Maintenance, "type": "modify"},
		{"user": p.Maintenance, "type": "select"},
		{"user": p.Maintenance, "type": "describe"},
	}); err != nil {
		return nil, err
	}
	if uid := nsIDs["_raw"]; uid != "" {
		if err := applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/_raw", []map[string]any{
			{"user": p.OLake, "type": "create"},
			{"user": p.OLake, "type": "modify"},
			{"user": p.OLake, "type": "select"},
			{"user": p.OLake, "type": "describe"},
			{"user": p.Executor, "type": "select"},
			{"user": p.Executor, "type": "describe"},
			{"user": p.Reconciler, "type": "describe"},
		}); err != nil {
			return nil, err
		}
	}
	if uid := nsIDs["tenants"]; uid != "" {
		if err := applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/tenants", []map[string]any{
			{"user": p.Reconciler, "type": "create"},
			{"user": p.Reconciler, "type": "describe"},
			{"user": p.Executor, "type": "select"},
			{"user": p.Executor, "type": "describe"},
		}); err != nil {
			return nil, err
		}
	}
	return drift, nil
}

func (r *Reconciler) secretValues() []string {
	out := make([]string, 0, 2+len(r.cfg.ExtraSecrets))
	for _, s := range []string{r.cfg.S3SecretKey, r.cfg.S3AccessKey} {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	for _, s := range r.cfg.ExtraSecrets {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func (r *Reconciler) redactErr(err error) error {
	return lakehouse.RedactErr(err, r.secretValues()...)
}

func (r *Reconciler) emit(target, msg string) {
	if r.cfg.OnEvent != nil {
		r.cfg.OnEvent(target, lakehouse.RedactSecrets(msg, r.secretValues()...))
	}
}
