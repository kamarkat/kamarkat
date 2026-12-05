package lakehouse

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaseName is the Kubernetes Lease held during ADR-118 §3 lakehouse reconciliation.
const LeaseName = "lakehouse-reconciler"

// DataDeclaration declares an application data product/domain replicated into _raw.
type DataDeclaration struct {
	Domain                  string   `yaml:"domain" json:"domain"`
	Dataset                 string   `yaml:"dataset" json:"dataset"`
	Tables                  []string `yaml:"tables,omitempty" json:"tables,omitempty"`
	ResolutionWindowMinutes int      `yaml:"resolutionWindowMinutes,omitempty" json:"resolutionWindowMinutes,omitempty"`
}

// TokenProvider returns a short-lived admin Bearer token for Lakekeeper calls.
type TokenProvider func(ctx context.Context) (string, error)

// Result reports what an ADR-118 §3 reconciliation pass converged, strictly redacted.
type Result struct {
	Catalog          string    `json:"catalog"`
	ProjectID        string    `json:"projectId,omitempty"`
	WarehouseID      string    `json:"warehouseId,omitempty"`
	ManagedAccess    bool      `json:"managedAccess"`
	Namespaces       []string  `json:"namespaces"`
	OLakePublication string    `json:"olakePublication,omitempty"`
	OLakeSlot        string    `json:"olakeSlot,omitempty"`
	DriftRepaired    []string  `json:"driftRepaired,omitempty"`
	IdempotentNoOp   bool      `json:"idempotentNoOp"`
	CompletedAt      time.Time `json:"completedAt"`
}

// Config configures the shared ADR-118 §3 platform Reconciler used by both
// production Kubernetes Jobs and `kakt emu`.
type Config struct {
	K8s           client.Client
	Namespace     string
	HolderID      string
	LeaseTTL      time.Duration
	LakekeeperURL string
	TokenProvider TokenProvider
	SlotEnsurer   SlotEnsurer
	S3Endpoint    string
	S3Region      string
	S3AccessKey   string
	S3SecretKey   string
	Bucket        string
	CatalogName   string
	PubName       string
	SlotName      string
	Domains       []DataDeclaration
	HTTPClient    *http.Client
	OnEvent       func(target, message string)
}

// Reconciler implements ADR-118 §3: a Kubernetes Lease-locked idempotent
// control-plane reconciler converging Lakekeeper Project/Warehouse, Managed
// Access disabled, `_raw`/`tenants` namespaces, baseline grants, and OLake's
// logical replication slot, repairing any drift cleanly without leaking credentials.
type Reconciler struct {
	mu            sync.Mutex
	k8s           client.Client
	namespace     string
	holderID      string
	leaseTTL      time.Duration
	lakekeeperURL string
	tokenProvider TokenProvider
	slotEnsurer   SlotEnsurer
	s3Endpoint    string
	s3Region      string
	s3AccessKey   string
	s3SecretKey   string
	bucket        string
	catalogName   string
	pubName       string
	slotName      string
	domains       []DataDeclaration
	httpClient    *http.Client
	onEvent       func(target, message string)

	lastResult *Result
}

// NewReconciler constructs the shared ADR-118 §3 platform reconciler.
func NewReconciler(cfg Config) *Reconciler {
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 30 * time.Second
	}
	if cfg.CatalogName == "" {
		cfg.CatalogName = "lakehouse"
	}
	if cfg.PubName == "" {
		cfg.PubName = SanitizePGIdent(cfg.CatalogName + "_olake_pub")
	}
	if cfg.SlotName == "" {
		cfg.SlotName = SanitizePGIdent(cfg.CatalogName + "_olake_slot")
	}
	if cfg.S3Region == "" {
		cfg.S3Region = "us-east-1"
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &Reconciler{
		k8s:           cfg.K8s,
		namespace:     cfg.Namespace,
		holderID:      cfg.HolderID,
		leaseTTL:      cfg.LeaseTTL,
		lakekeeperURL: strings.TrimRight(cfg.LakekeeperURL, "/"),
		tokenProvider: cfg.TokenProvider,
		slotEnsurer:   cfg.SlotEnsurer,
		s3Endpoint:    cfg.S3Endpoint,
		s3Region:      cfg.S3Region,
		s3AccessKey:   cfg.S3AccessKey,
		s3SecretKey:   cfg.S3SecretKey,
		bucket:        cfg.Bucket,
		catalogName:   cfg.CatalogName,
		pubName:       cfg.PubName,
		slotName:      cfg.SlotName,
		domains:       cfg.Domains,
		httpClient:    cfg.HTTPClient,
		onEvent:       cfg.OnEvent,
	}
}

// LastResult returns the most recent reconciliation result.
func (r *Reconciler) LastResult() *Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastResult == nil {
		return nil
	}
	cp := *r.lastResult
	return &cp
}

// AcquireLease acquires (or waits for expiration/release of) the Kubernetes
// coordination.k8s.io/v1 Lease for holder.
func (r *Reconciler) AcquireLease(ctx context.Context, holder string) error {
	if holder == "" {
		holder = r.holderID
	}
	ttlSecs := int32(r.leaseTTL.Seconds())
	if ttlSecs < 5 {
		ttlSecs = 5
	}
	key := client.ObjectKey{Namespace: r.namespace, Name: LeaseName}
	for {
		var lease coordinationv1.Lease
		err := r.k8s.Get(ctx, key, &lease)
		now := metav1.NewMicroTime(time.Now().UTC())
		if apierrors.IsNotFound(err) {
			newLease := coordinationv1.Lease{
				ObjectMeta: metav1.ObjectMeta{Namespace: r.namespace, Name: LeaseName},
				Spec: coordinationv1.LeaseSpec{
					HolderIdentity:       &holder,
					LeaseDurationSeconds: &ttlSecs,
					AcquireTime:          &now,
					RenewTime:            &now,
				},
			}
			if cErr := r.k8s.Create(ctx, &newLease); cErr == nil {
				return nil
			} else if !apierrors.IsAlreadyExists(cErr) {
				return cErr
			}
		} else if err != nil {
			return err
		} else {
			heldBy := ""
			if lease.Spec.HolderIdentity != nil {
				heldBy = *lease.Spec.HolderIdentity
			}
			expired := true
			if lease.Spec.RenewTime != nil && lease.Spec.LeaseDurationSeconds != nil {
				exp := lease.Spec.RenewTime.Time.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
				expired = time.Now().UTC().After(exp)
			}
			if heldBy == "" || heldBy == holder || expired {
				lease.Spec.HolderIdentity = &holder
				lease.Spec.LeaseDurationSeconds = &ttlSecs
				if heldBy != holder {
					lease.Spec.AcquireTime = &now
				}
				lease.Spec.RenewTime = &now
				if uErr := r.k8s.Update(ctx, &lease); uErr == nil {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// ReleaseLease clears HolderIdentity if still held by holder.
func (r *Reconciler) ReleaseLease(ctx context.Context, holder string) error {
	if holder == "" {
		holder = r.holderID
	}
	key := client.ObjectKey{Namespace: r.namespace, Name: LeaseName}
	var lease coordinationv1.Lease
	if err := r.k8s.Get(ctx, key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == holder {
		empty := ""
		lease.Spec.HolderIdentity = &empty
		return r.k8s.Update(ctx, &lease)
	}
	return nil
}

// Reconcile acquires the Kubernetes Lease, converges all lakehouse objects and
// OLake's replication slot, repairs any drift, and releases the Lease.
func (r *Reconciler) Reconcile(ctx context.Context, callerHolder string) (Result, error) {
	if callerHolder == "" {
		callerHolder = r.holderID
	}
	if err := r.AcquireLease(ctx, callerHolder); err != nil {
		return Result{}, fmt.Errorf("acquiring reconciler lease: %w", RedactErr(err, r.secretValues()...))
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.ReleaseLease(relCtx, callerHolder)
	}()

	var drift []string

	// 1. Ensure OLake publication & logical replication slot on analytics PG.
	if r.slotEnsurer != nil {
		var tables []string
		for _, d := range r.domains {
			tables = append(tables, d.Tables...)
		}
		recreated, err := r.slotEnsurer.EnsureOLakeSlotAndPublication(ctx, r.pubName, r.slotName, tables)
		if err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		if recreated {
			drift = append(drift, "recreated OLake replication slot/publication "+r.slotName)
		}
	}

	// 2. Converge Lakekeeper Project, Warehouse (Managed Access off), and namespaces.
	namespaces := []string{"_raw", "tenants"}
	for _, d := range r.domains {
		if d.Domain != "" {
			namespaces = append(namespaces, d.Domain, d.Domain+"_inputs", d.Domain+"_staging")
		}
	}

	var projID, whID string
	if r.lakekeeperURL != "" {
		var token string
		if r.tokenProvider != nil {
			var err error
			token, err = r.tokenProvider(ctx)
			if err != nil {
				return Result{}, RedactErr(err, r.secretValues()...)
			}
		}
		if err := r.ensureBootstrapped(ctx, token); err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		var projDrift []string
		var err error
		projID, projDrift, err = r.ensureProject(ctx, token)
		if err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		drift = append(drift, projDrift...)

		var whDrift []string
		whID, whDrift, err = r.ensureWarehouse(ctx, token, projID)
		if err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		drift = append(drift, whDrift...)

		nsIDs, nsDrift, err := r.ensureNamespaces(ctx, token, whID, namespaces)
		if err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		drift = append(drift, nsDrift...)

		grantDrift, err := r.ensureBaselineGrants(ctx, token, projID, whID, nsIDs)
		if err != nil {
			return Result{}, RedactErr(err, r.secretValues()...)
		}
		drift = append(drift, grantDrift...)
	}

	res := Result{
		Catalog:          r.catalogName,
		ProjectID:        projID,
		WarehouseID:      whID,
		ManagedAccess:    false,
		Namespaces:       namespaces,
		OLakePublication: r.pubName,
		OLakeSlot:        r.slotName,
		DriftRepaired:    drift,
		IdempotentNoOp:   len(drift) == 0,
		CompletedAt:      time.Now().UTC(),
	}

	r.mu.Lock()
	r.lastResult = &res
	r.mu.Unlock()

	if r.onEvent != nil {
		msg := RedactSecrets(fmt.Sprintf("lakehouse reconciled catalog=%s noop=%v drift=%d", r.catalogName, res.IdempotentNoOp, len(drift)), r.secretValues()...)
		r.onEvent("lease/"+LeaseName, msg)
	}
	return res, nil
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
	req, err := http.NewRequestWithContext(ctx, method, r.lakekeeperURL+path, bodyReader)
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
		return resp.StatusCode, fmt.Errorf("lakekeeper %s %s -> HTTP %d: %s", method, path, resp.StatusCode, string(raw))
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

func (r *Reconciler) ensureProject(ctx context.Context, token string) (string, []string, error) {
	var drift []string
	var listResp struct {
		Projects []struct {
			ProjectID   string `json:"project-id"`
			ProjectName string `json:"project-name"`
		} `json:"projects"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, "/management/v1/project-list", nil, &listResp); err == nil {
		for _, p := range listResp.Projects {
			if p.ProjectName == r.catalogName {
				return p.ProjectID, nil, nil
			}
		}
	}
	var createResp struct {
		ProjectID string `json:"project-id"`
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/project", map[string]any{
		"project-name": r.catalogName,
	}, &createResp); err != nil {
		return "", nil, err
	}
	drift = append(drift, "created project "+r.catalogName)
	return createResp.ProjectID, drift, nil
}

func (r *Reconciler) ensureWarehouse(ctx context.Context, token, projID string) (string, []string, error) {
	var drift []string
	var listResp struct {
		Warehouses []struct {
			WarehouseID string `json:"warehouse-id"`
			ID          string `json:"id"`
			Name        string `json:"name"`
		} `json:"warehouses"`
	}
	var hdrs map[string]string
	if projID != "" {
		hdrs = map[string]string{"x-project-id": projID}
	}
	if _, err := r.lakekeeperDoHeaders(ctx, token, hdrs, http.MethodGet, "/management/v1/warehouse", nil, &listResp); err == nil {
		for _, w := range listResp.Warehouses {
			if w.Name == r.catalogName {
				whID := w.WarehouseID
				if whID == "" {
					whID = w.ID
				}
				if maDrift := r.ensureManagedAccessDisabled(ctx, token, whID, "warehouse "+w.Name); maDrift != "" {
					drift = append(drift, maDrift)
				}
				return whID, drift, nil
			}
		}
	}

	var createResp struct {
		WarehouseID string `json:"warehouse-id"`
	}
	payload := map[string]any{
		"warehouse-name": r.catalogName,
		"project-id":     projID,
		"storage-profile": map[string]any{
			"type":                        "s3",
			"bucket":                      r.bucket,
			"endpoint":                    r.s3Endpoint,
			"region":                      r.s3Region,
			"path-style-access":           true,
			"sts-enabled":                 false,
			"flavor":                      "s3-compat",
			"allow-alternative-protocols": true,
		},
		"delete-profile": map[string]any{
			"type": "hard",
		},
		"storage-credential": map[string]any{
			"type":              "s3",
			"credential-type":   "access-key",
			"access-key-id":     r.s3AccessKey,
			"secret-access-key": r.s3SecretKey,
		},
	}
	if _, err := r.lakekeeperDo(ctx, token, http.MethodPost, "/management/v1/warehouse", payload, &createResp); err != nil {
		return "", nil, err
	}
	drift = append(drift, "created warehouse "+r.catalogName)
	_ = r.ensureManagedAccessDisabled(ctx, token, createResp.WarehouseID, "warehouse "+r.catalogName)
	return createResp.WarehouseID, drift, nil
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

func (r *Reconciler) ensureNamespaces(ctx context.Context, token, whID string, namespaces []string) (map[string]string, []string, error) {
	var drift []string
	listNamespaces := func() (map[string]string, error) {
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
	have, err := listNamespaces()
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
		if refreshed, err := listNamespaces(); err == nil {
			have = refreshed
		}
	}
	return have, drift, nil
}

func (r *Reconciler) ensureBaselineGrants(ctx context.Context, token, projID, whID string, nsIDs map[string]string) ([]string, error) {
	var drift []string
	applyAssign := func(targetPath, label string, writes []map[string]any) {
		var cur struct {
			Assignments []struct {
				User string `json:"user"`
				Role string `json:"role"`
				Type string `json:"type"`
			} `json:"assignments"`
		}
		if _, err := r.lakekeeperDo(ctx, token, http.MethodGet, targetPath, nil, &cur); err == nil {
			have := map[string]bool{}
			for _, a := range cur.Assignments {
				have[a.User+"|"+a.Type] = true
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
				return
			}
			if _, pErr := r.lakekeeperDo(ctx, token, http.MethodPost, targetPath, map[string]any{"writes": missing}, nil); pErr == nil {
				drift = append(drift, "restored baseline grants on "+label)
			}
		}
	}

	if projID != "" {
		applyAssign("/management/v1/permissions/project/"+projID+"/assignments", "project/"+r.catalogName, []map[string]any{
			{"user": "oidc~reconciler", "type": "role_creator"},
		})
	}
	if whID != "" {
		applyAssign("/management/v1/permissions/warehouse/"+whID+"/assignments", "warehouse/"+r.catalogName, []map[string]any{
			{"user": "oidc~maintenance", "type": "create"},
			{"user": "oidc~maintenance", "type": "modify"},
			{"user": "oidc~maintenance", "type": "select"},
			{"user": "oidc~maintenance", "type": "describe"},
		})
	}
	if uid := nsIDs["_raw"]; uid != "" {
		applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/_raw", []map[string]any{
			{"user": "oidc~olake", "type": "create"},
			{"user": "oidc~olake", "type": "modify"},
			{"user": "oidc~olake", "type": "select"},
			{"user": "oidc~olake", "type": "describe"},
			{"user": "oidc~executor", "type": "select"},
			{"user": "oidc~executor", "type": "describe"},
			{"user": "oidc~reconciler", "type": "describe"},
		})
	}
	if uid := nsIDs["tenants"]; uid != "" {
		applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/tenants", []map[string]any{
			{"user": "oidc~reconciler", "type": "create"},
			{"user": "oidc~reconciler", "type": "describe"},
		})
	}
	for ns, uid := range nsIDs {
		if uid == "" {
			continue
		}
		switch {
		case strings.HasSuffix(ns, "_inputs"):
			applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/"+ns, []map[string]any{
				{"user": "oidc~reconciler", "type": "create"},
				{"user": "oidc~reconciler", "type": "modify"},
				{"user": "oidc~reconciler", "type": "select"},
				{"user": "oidc~reconciler", "type": "describe"},
				{"user": "oidc~executor", "type": "select"},
				{"user": "oidc~executor", "type": "describe"},
			})
		case strings.HasSuffix(ns, "_staging"):
			applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/"+ns, []map[string]any{
				{"user": "oidc~executor", "type": "create"},
				{"user": "oidc~executor", "type": "modify"},
				{"user": "oidc~executor", "type": "select"},
				{"user": "oidc~executor", "type": "describe"},
			})
		default:
			if ns == "_raw" || ns == "tenants" {
				continue
			}
			// Curated domain namespace: executor may CTAS/MERGE/DELETE (DDL/views blocked by OPA platform.rego).
			applyAssign("/management/v1/permissions/namespace/"+uid+"/assignments", "namespace/"+ns, []map[string]any{
				{"user": "oidc~executor", "type": "create"},
				{"user": "oidc~executor", "type": "modify"},
				{"user": "oidc~executor", "type": "select"},
				{"user": "oidc~executor", "type": "describe"},
				{"user": "oidc~reconciler", "type": "select"},
				{"user": "oidc~reconciler", "type": "describe"},
			})
		}
	}
	return drift, nil
}

func (r *Reconciler) secretValues() []string {
	var out []string
	for _, s := range []string{r.s3SecretKey, r.s3AccessKey} {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

var urlPasswordRe = regexp.MustCompile(`://([^/:@\s]+):([^/@\s]+)@`)
var kvPasswordRe = regexp.MustCompile(`(?i)(password|secret|token|client_secret|access_key)=([^\s&"']+)`)

// RedactSecrets masks passwords, bearer tokens, S3 secret keys, and explicit
// secret literals before any message is recorded in logs, events, or K8s status.
func RedactSecrets(msg string, extraSecrets ...string) string {
	out := urlPasswordRe.ReplaceAllString(msg, "://$1:REDACTED@")
	out = kvPasswordRe.ReplaceAllString(out, "$1=REDACTED")
	for _, s := range extraSecrets {
		if len(s) >= 4 {
			out = strings.ReplaceAll(out, s, "REDACTED")
		}
	}
	return out
}

// RedactErr wraps err with a redacted message.
func RedactErr(err error, extraSecrets ...string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", RedactSecrets(err.Error(), extraSecrets...))
}
