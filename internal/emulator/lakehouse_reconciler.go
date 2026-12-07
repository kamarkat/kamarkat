package emulator

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	plakehouse "github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/catalog"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse/slot"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const lakehouseReconcileLeaseName = plakehouse.LeaseName

// LakehouseReconcileResult combines catalog and slot convergence results for kakt emu.
type LakehouseReconcileResult struct {
	ProjectName      string                 `json:"projectName"`
	WarehouseName    string                 `json:"warehouseName"`
	ProjectID        string                 `json:"projectId,omitempty"`
	WarehouseID      string                 `json:"warehouseId,omitempty"`
	ManagedAccess    bool                   `json:"managedAccess"`
	DeleteProfile    string                 `json:"deleteProfile,omitempty"`
	Namespaces       []string               `json:"namespaces,omitempty"`
	Publication      string                 `json:"publication,omitempty"`
	Slot             string                 `json:"slot,omitempty"`
	SkippedLeaseHeld bool                   `json:"skippedLeaseHeld"`
	HeldBy           string                 `json:"heldBy,omitempty"`
	RecoveredSlot    bool                   `json:"recoveredSlot"`
	DriftRepaired    []string               `json:"driftRepaired,omitempty"`
	Conditions       []plakehouse.Condition `json:"conditions,omitempty"`
	IdempotentNoOp   bool                   `json:"idempotentNoOp"`
	CompletedAt      time.Time              `json:"completedAt"`
}

// LakehouseReconciler composes the shared internal/platform/lakehouse/catalog and
// internal/platform/lakehouse/slot reconcilers for kakt emu parity.
type LakehouseReconciler struct {
	cat     *catalog.Reconciler
	slotRec *slot.Reconciler
	initErr error

	mu         sync.RWMutex
	lastResult *LakehouseReconcileResult
}

// LakehouseReconcilerConfig provides inputs for the shared platform catalog and slot
// reconcilers in emulator contexts.
type LakehouseReconcilerConfig struct {
	K8s                         client.Client
	Namespace                   string
	Events                      *EventLog
	HolderID                    string
	LeaseTTL                    time.Duration
	LakekeeperURL               string
	OIDCServer                  *OIDCServer
	CNPG                        *LakehouseCNPGManager
	SlotEnsurer                 slot.SlotEnsurer
	S3Endpoint                  string
	S3Region                    string
	S3AccessKey                 string
	S3SecretKey                 string
	Bucket                      string
	CatalogName                 string
	PubName                     string
	SlotName                    string
	SoftDeleteExpirationSeconds int64
	Principals                  catalog.Principals
	Domains                     []DataDeclaration
	HTTPClient                  *http.Client
}

// NewLakehouseReconciler wraps internal/platform/lakehouse/{catalog,slot}.New.
func NewLakehouseReconciler(cfg LakehouseReconcilerConfig) *LakehouseReconciler {
	var tokProvider catalog.TokenProvider
	if cfg.OIDCServer != nil {
		oidc := cfg.OIDCServer
		tokProvider = func(_ context.Context) (string, error) {
			return oidc.MintToken(TokenRequest{
				Subject: "lakekeeper-admin",
				Azp:     "lakehouse-reconciler",
				Roles:   []string{"admin", "lakekeeper"},
			})
		}
	}
	slotEnsurer := cfg.SlotEnsurer
	if slotEnsurer == nil && cfg.CNPG != nil {
		slotEnsurer = slot.NewPGSlotEnsurer(cfg.CNPG.AnalyticsDBURL())
	}
	var onEvent func(target, msg string)
	if cfg.Events != nil {
		evLog := cfg.Events
		ns := cfg.Namespace
		onEvent = func(target, msg string) {
			evLog.Record(EventRecord{
				Kind:      "workload",
				Namespace: ns,
				Target:    target,
				Message:   msg,
			})
		}
	}

	var tables []string
	for _, d := range cfg.Domains {
		tables = append(tables, d.Tables...)
	}

	catRec, catErr := catalog.New(catalog.Config{
		LakekeeperURL:               cfg.LakekeeperURL,
		TokenProvider:               tokProvider,
		HTTPClient:                  cfg.HTTPClient,
		ProjectName:                 cfg.CatalogName,
		WarehouseName:               cfg.CatalogName,
		S3Endpoint:                  cfg.S3Endpoint,
		S3Region:                    cfg.S3Region,
		S3AccessKey:                 cfg.S3AccessKey,
		S3SecretKey:                 cfg.S3SecretKey,
		Bucket:                      cfg.Bucket,
		SoftDeleteExpirationSeconds: cfg.SoftDeleteExpirationSeconds,
		Principals:                  cfg.Principals,
		OnEvent:                     onEvent,
	})
	if catErr != nil {
		return &LakehouseReconciler{initErr: catErr}
	}

	slotRec, slotErr := slot.New(slot.Config{
		K8s:          cfg.K8s,
		Namespace:    cfg.Namespace,
		HolderID:     cfg.HolderID,
		LeaseTTL:     cfg.LeaseTTL,
		SlotEnsurer:  slotEnsurer,
		PubName:      cfg.PubName,
		SlotName:     cfg.SlotName,
		Tables:       tables,
		ExtraSecrets: []string{cfg.S3AccessKey, cfg.S3SecretKey},
		OnEvent:      onEvent,
	})
	if slotErr != nil {
		return &LakehouseReconciler{initErr: slotErr}
	}

	return &LakehouseReconciler{
		cat:     catRec,
		slotRec: slotRec,
	}
}

// AcquireLease attempts once to claim the OLake slot Lease for holder.
func (r *LakehouseReconciler) AcquireLease(ctx context.Context, holder string) error {
	if r.initErr != nil {
		return r.initErr
	}
	acquired, heldBy, err := r.slotRec.TryAcquireLease(ctx, holder)
	if err != nil {
		return err
	}
	if !acquired {
		return fmt.Errorf("lease held by %q", heldBy)
	}
	return nil
}

// ReleaseLease releases the OLake slot Lease if currently held by holder.
func (r *LakehouseReconciler) ReleaseLease(ctx context.Context, holder string) error {
	if r.initErr != nil {
		return r.initErr
	}
	return r.slotRec.ReleaseLease(ctx, holder)
}

// Reconcile executes slot reconciliation (exiting cleanly on a held Lease without
// mutating Lakekeeper) and Lakekeeper catalog reconciliation.
func (r *LakehouseReconciler) Reconcile(ctx context.Context, callerHolder string) (LakehouseReconcileResult, error) {
	if r.initErr != nil {
		return LakehouseReconcileResult{}, r.initErr
	}
	slotRes, err := r.slotRec.Reconcile(ctx, callerHolder)
	if err != nil {
		return LakehouseReconcileResult{}, err
	}
	if slotRes.SkippedLeaseHeld {
		res := LakehouseReconcileResult{
			SkippedLeaseHeld: true,
			HeldBy:           slotRes.LeaseHolder,
			Publication:      slotRes.Publication,
			Slot:             slotRes.Slot,
			Conditions:       slotRes.Conditions,
			IdempotentNoOp:   true,
			CompletedAt:      slotRes.CompletedAt,
		}
		return res, nil
	}

	catRes, err := r.cat.Reconcile(ctx)
	if err != nil {
		return LakehouseReconcileResult{}, err
	}
	conds := append([]plakehouse.Condition(nil), catRes.Conditions...)
	conds = append(conds, slotRes.Conditions...)
	res := LakehouseReconcileResult{
		ProjectName:    catRes.ProjectName,
		WarehouseName:  catRes.WarehouseName,
		ProjectID:      catRes.ProjectID,
		WarehouseID:    catRes.WarehouseID,
		ManagedAccess:  catRes.ManagedAccess,
		DeleteProfile:  catRes.DeleteProfile,
		Namespaces:     catRes.Namespaces,
		Publication:    slotRes.Publication,
		Slot:           slotRes.Slot,
		RecoveredSlot:  slotRes.RecoveredSlot,
		DriftRepaired:  catRes.DriftRepaired,
		Conditions:     conds,
		IdempotentNoOp: catRes.IdempotentNoOp && slotRes.IdempotentNoOp,
		CompletedAt:    catRes.CompletedAt,
	}
	r.mu.Lock()
	r.lastResult = &res
	r.mu.Unlock()
	return res, nil
}

// LastResult returns a copy of the last converged LakehouseReconcileResult.
func (r *LakehouseReconciler) LastResult() *LakehouseReconcileResult {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.lastResult == nil {
		return nil
	}
	cp := *r.lastResult
	cp.Namespaces = append([]string(nil), r.lastResult.Namespaces...)
	cp.DriftRepaired = append([]string(nil), r.lastResult.DriftRepaired...)
	cp.Conditions = append([]plakehouse.Condition(nil), r.lastResult.Conditions...)
	return &cp
}

// RedactSecrets delegates to internal/platform/lakehouse.RedactSecrets.
func RedactSecrets(msg string, extraSecrets ...string) string {
	return plakehouse.RedactSecrets(msg, extraSecrets...)
}

// RedactErr delegates to internal/platform/lakehouse.RedactErr.
func RedactErr(err error, extraSecrets ...string) error {
	return plakehouse.RedactErr(err, extraSecrets...)
}
