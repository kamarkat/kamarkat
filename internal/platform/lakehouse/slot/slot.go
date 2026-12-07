// Package slot owns OLake's Lease-locked analytics logical replication slot
// and projection publication (ADR-118 §3 / §5). It holds no Lakekeeper catalog logic.
package slot

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/kamarkat/kamarkat/internal/platform/lakehouse"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// SlotState describes OLake's replication slot state on analytics-cnpg.
type SlotState struct {
	Exists             bool
	Invalidated        bool
	InvalidationReason string
}

// SlotEnsurer manages OLake's analytics publication and logical replication slot.
type SlotEnsurer interface {
	InspectSlot(ctx context.Context, slotName string) (SlotState, error)
	DropSlot(ctx context.Context, slotName string) error
	EnsureOLakeSlotAndPublication(ctx context.Context, pubName, slotName string, tables []string) (slotRecreated bool, err error)
}

// WorkerController coordinates the OLake worker pod lifecycle and checkpoint state
// during step-by-step recovery of an invalidated replication slot.
type WorkerController interface {
	StopWorker(ctx context.Context) error
	ClearOLakeState(ctx context.Context) error
	StartWorker(ctx context.Context) error
}

// PGSlotEnsurer manages OLake's publication and pgoutput logical slot directly on
// a PostgreSQL 18 analytics projection database.
type PGSlotEnsurer struct {
	AnalyticsDBURL string
}

// NewPGSlotEnsurer constructs a PGSlotEnsurer targeting analyticsDBURL.
func NewPGSlotEnsurer(analyticsDBURL string) *PGSlotEnsurer {
	return &PGSlotEnsurer{AnalyticsDBURL: analyticsDBURL}
}

// InspectSlot queries pg_replication_slots for slotName existence and WAL invalidation.
func (p *PGSlotEnsurer) InspectSlot(ctx context.Context, slotName string) (SlotState, error) {
	conn, err := pgx.Connect(ctx, p.AnalyticsDBURL)
	if err != nil {
		return SlotState{}, err
	}
	defer conn.Close(ctx)

	var exists bool
	var invalidReason *string
	err = conn.QueryRow(ctx, "SELECT true, invalidation_reason FROM pg_replication_slots WHERE slot_name = $1", slotName).Scan(&exists, &invalidReason)
	if err == pgx.ErrNoRows {
		return SlotState{Exists: false}, nil
	}
	if err != nil {
		return SlotState{}, err
	}
	if invalidReason != nil && *invalidReason != "" {
		return SlotState{Exists: true, Invalidated: true, InvalidationReason: *invalidReason}, nil
	}
	return SlotState{Exists: true}, nil
}

// DropSlot drops an existing PostgreSQL replication slot.
func (p *PGSlotEnsurer) DropSlot(ctx context.Context, slotName string) error {
	conn, err := pgx.Connect(ctx, p.AnalyticsDBURL)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	_, err = conn.Exec(ctx, "SELECT pg_drop_replication_slot($1)", slotName)
	return err
}

// EnsureOLakeSlotAndPublication creates the analytics projection publication
// (insert/update/delete only, never truncate) and logical replication slot (`pgoutput`).
func (p *PGSlotEnsurer) EnsureOLakeSlotAndPublication(ctx context.Context, pubName, slotName string, tables []string) (slotRecreated bool, err error) {
	conn, err := pgx.Connect(ctx, p.AnalyticsDBURL)
	if err != nil {
		return false, err
	}
	defer conn.Close(ctx)

	var existingTables []string
	for _, t := range tables {
		var reg *string
		if qErr := conn.QueryRow(ctx, "SELECT to_regclass($1)::text", t).Scan(&reg); qErr == nil && reg != nil && *reg != "" {
			existingTables = append(existingTables, t)
		}
	}
	var pubExists bool
	if err := conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_publication WHERE pubname = $1)", pubName).Scan(&pubExists); err != nil {
		return false, err
	}
	if !pubExists {
		var pubSQL string
		switch {
		case len(tables) == 0:
			pubSQL = fmt.Sprintf("CREATE PUBLICATION %s FOR ALL TABLES WITH (publish = 'insert, update, delete')", QuotePGIdent(pubName))
		case len(existingTables) > 0:
			quoted := make([]string, 0, len(existingTables))
			for _, t := range existingTables {
				quoted = append(quoted, QuotePGQualifiedTable(t))
			}
			pubSQL = fmt.Sprintf(
				"CREATE PUBLICATION %s FOR TABLE %s WITH (publish = 'insert, update, delete', publish_via_partition_root = true)",
				QuotePGIdent(pubName), strings.Join(quoted, ", "),
			)
		default:
			pubSQL = fmt.Sprintf(
				"CREATE PUBLICATION %s WITH (publish = 'insert, update, delete', publish_via_partition_root = true)",
				QuotePGIdent(pubName),
			)
		}
		if _, err := conn.Exec(ctx, pubSQL); err != nil {
			return false, err
		}
	} else if len(existingTables) > 0 {
		for _, t := range existingTables {
			var inPub bool
			if qErr := conn.QueryRow(ctx,
				"SELECT EXISTS(SELECT 1 FROM pg_publication_tables WHERE pubname = $1 AND (schemaname || '.' || tablename = $2 OR (schemaname = 'public' AND tablename = $2)))",
				pubName, strings.TrimPrefix(t, "public."),
			).Scan(&inPub); qErr == nil && !inPub {
				_, _ = conn.Exec(ctx, fmt.Sprintf("ALTER PUBLICATION %s ADD TABLE %s", QuotePGIdent(pubName), QuotePGQualifiedTable(t)))
			}
		}
	}

	var exists bool
	err = conn.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_replication_slots WHERE slot_name = $1)", slotName).Scan(&exists)
	if err != nil {
		return false, err
	}
	if !exists {
		if _, err := conn.Exec(ctx, "SELECT pg_create_logical_replication_slot($1, 'pgoutput')", slotName); err != nil {
			return false, fmt.Errorf("creating OLake slot %s: %w", slotName, err)
		}
		return true, nil
	}
	return false, nil
}

// Config configures the Lease-locked OLake slot reconciler (ADR-118 §3 / §5).
type Config struct {
	K8s              client.Client
	Namespace        string
	HolderID         string
	LeaseTTL         time.Duration
	SlotEnsurer      SlotEnsurer
	WorkerController WorkerController
	PubName          string
	SlotName         string
	Tables           []string
	ExtraSecrets     []string
	OnEvent          func(target, message string)
}

// Result reports OLake slot reconciliation state, strictly redacted.
type Result struct {
	Publication      string                `json:"publication"`
	Slot             string                `json:"slot"`
	SkippedLeaseHeld bool                  `json:"skippedLeaseHeld"`
	LeaseHolder      string                `json:"leaseHolder,omitempty"`
	RecoveredSlot    bool                  `json:"recoveredSlot"`
	IdempotentNoOp   bool                  `json:"idempotentNoOp"`
	Conditions       []lakehouse.Condition `json:"conditions,omitempty"`
	CompletedAt      time.Time             `json:"completedAt"`
}

// Reconciler ensures OLake's replication slot and publication under a single
// Kubernetes Lease attempt: if another runner holds the Lease, Reconcile exits 0
// cleanly with no changes.
type Reconciler struct {
	cfg Config
}

// New constructs a slot Reconciler and validates required fields without fallbacks.
func New(cfg Config) (*Reconciler, error) {
	if cfg.K8s == nil {
		return nil, &lakehouse.MissingFieldError{Field: "k8s"}
	}
	if strings.TrimSpace(cfg.Namespace) == "" {
		return nil, &lakehouse.MissingFieldError{Field: "namespace"}
	}
	if strings.TrimSpace(cfg.HolderID) == "" {
		return nil, &lakehouse.MissingFieldError{Field: "holderID"}
	}
	if cfg.SlotEnsurer == nil {
		return nil, &lakehouse.MissingFieldError{Field: "slotEnsurer"}
	}
	if strings.TrimSpace(cfg.PubName) == "" {
		return nil, &lakehouse.MissingFieldError{Field: "pubName"}
	}
	if strings.TrimSpace(cfg.SlotName) == "" {
		return nil, &lakehouse.MissingFieldError{Field: "slotName"}
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = 30 * time.Second
	}
	return &Reconciler{cfg: cfg}, nil
}

// TryAcquireLease performs one non-blocking attempt to take the slot Lease.
// If another holder currently owns an unexpired Lease (or wins a concurrent race),
// acquired is false and err is nil so callers exit 0 with no changes.
func (r *Reconciler) TryAcquireLease(ctx context.Context, holder string) (acquired bool, heldBy string, err error) {
	if strings.TrimSpace(holder) == "" {
		holder = r.cfg.HolderID
	}
	ttlSecs := int32(r.cfg.LeaseTTL.Seconds())
	if ttlSecs < 5 {
		ttlSecs = 5
	}
	key := client.ObjectKey{Namespace: r.cfg.Namespace, Name: lakehouse.LeaseName}
	var lease coordinationv1.Lease
	getErr := r.cfg.K8s.Get(ctx, key, &lease)
	now := metav1.NewMicroTime(time.Now().UTC())

	if apierrors.IsNotFound(getErr) {
		newLease := coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Namespace: r.cfg.Namespace, Name: lakehouse.LeaseName},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity:       &holder,
				LeaseDurationSeconds: &ttlSecs,
				AcquireTime:          &now,
				RenewTime:            &now,
			},
		}
		if cErr := r.cfg.K8s.Create(ctx, &newLease); cErr == nil {
			return true, holder, nil
		} else if apierrors.IsAlreadyExists(cErr) {
			var cur coordinationv1.Lease
			if r.cfg.K8s.Get(ctx, key, &cur) == nil && cur.Spec.HolderIdentity != nil {
				return false, *cur.Spec.HolderIdentity, nil
			}
			return false, "", nil
		} else {
			return false, "", lakehouse.RedactErr(cErr, r.cfg.ExtraSecrets...)
		}
	}
	if getErr != nil {
		return false, "", lakehouse.RedactErr(getErr, r.cfg.ExtraSecrets...)
	}

	if lease.Spec.HolderIdentity != nil {
		heldBy = *lease.Spec.HolderIdentity
	}
	expired := true
	if lease.Spec.RenewTime != nil && lease.Spec.LeaseDurationSeconds != nil {
		exp := lease.Spec.RenewTime.Time.Add(time.Duration(*lease.Spec.LeaseDurationSeconds) * time.Second)
		expired = time.Now().UTC().After(exp)
	}
	if heldBy != "" && heldBy != holder && !expired {
		return false, heldBy, nil
	}

	lease.Spec.HolderIdentity = &holder
	lease.Spec.LeaseDurationSeconds = &ttlSecs
	if heldBy != holder {
		lease.Spec.AcquireTime = &now
	}
	lease.Spec.RenewTime = &now
	if uErr := r.cfg.K8s.Update(ctx, &lease); uErr != nil {
		if apierrors.IsConflict(uErr) {
			var cur coordinationv1.Lease
			if r.cfg.K8s.Get(ctx, key, &cur) == nil && cur.Spec.HolderIdentity != nil {
				return false, *cur.Spec.HolderIdentity, nil
			}
			return false, heldBy, nil
		}
		return false, "", lakehouse.RedactErr(uErr, r.cfg.ExtraSecrets...)
	}
	return true, holder, nil
}

// ReleaseLease releases the Lease if currently held by holder.
func (r *Reconciler) ReleaseLease(ctx context.Context, holder string) error {
	if strings.TrimSpace(holder) == "" {
		holder = r.cfg.HolderID
	}
	key := client.ObjectKey{Namespace: r.cfg.Namespace, Name: lakehouse.LeaseName}
	var lease coordinationv1.Lease
	if err := r.cfg.K8s.Get(ctx, key, &lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == holder {
		empty := ""
		lease.Spec.HolderIdentity = &empty
		return r.cfg.K8s.Update(ctx, &lease)
	}
	return nil
}

// Reconcile tries to take the Lease, ensures OLake's slot and publication, and recovers
// any invalidated slot step-by-step (stop worker -> recreate slot -> clear state -> start worker).
func (r *Reconciler) Reconcile(ctx context.Context, callerHolder string) (Result, error) {
	if strings.TrimSpace(callerHolder) == "" {
		callerHolder = r.cfg.HolderID
	}
	acquired, heldBy, err := r.TryAcquireLease(ctx, callerHolder)
	if err != nil {
		return Result{}, err
	}
	if !acquired {
		conds := lakehouse.RedactConditions([]lakehouse.Condition{{
			Type:    "SlotReady",
			Status:  "True",
			Reason:  "LeaseHeld",
			Message: fmt.Sprintf("lease held by %q; skipping without changes", heldBy),
		}}, r.cfg.ExtraSecrets...)
		return Result{
			Publication:      r.cfg.PubName,
			Slot:             r.cfg.SlotName,
			SkippedLeaseHeld: true,
			LeaseHolder:      lakehouse.RedactSecrets(heldBy, r.cfg.ExtraSecrets...),
			IdempotentNoOp:   true,
			Conditions:       conds,
			CompletedAt:      time.Now().UTC(),
		}, nil
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = r.ReleaseLease(relCtx, callerHolder)
	}()

	state, err := r.cfg.SlotEnsurer.InspectSlot(ctx, r.cfg.SlotName)
	if err != nil {
		return Result{}, lakehouse.RedactErr(err, r.cfg.ExtraSecrets...)
	}

	recovered := false
	recreated := false
	if state.Exists && state.Invalidated {
		if r.cfg.WorkerController == nil {
			return Result{}, &lakehouse.MissingFieldError{Field: "workerController (required to recover invalidated slot)"}
		}
		if err := r.cfg.WorkerController.StopWorker(ctx); err != nil {
			return Result{}, lakehouse.RedactErr(fmt.Errorf("stopping OLake worker for invalidated slot %s: %w", r.cfg.SlotName, err), r.cfg.ExtraSecrets...)
		}
		if err := r.cfg.SlotEnsurer.DropSlot(ctx, r.cfg.SlotName); err != nil {
			return Result{}, lakehouse.RedactErr(fmt.Errorf("dropping invalidated OLake slot %s: %w", r.cfg.SlotName, err), r.cfg.ExtraSecrets...)
		}
		if _, err := r.cfg.SlotEnsurer.EnsureOLakeSlotAndPublication(ctx, r.cfg.PubName, r.cfg.SlotName, r.cfg.Tables); err != nil {
			return Result{}, lakehouse.RedactErr(fmt.Errorf("recreating OLake slot %s: %w", r.cfg.SlotName, err), r.cfg.ExtraSecrets...)
		}
		if err := r.cfg.WorkerController.ClearOLakeState(ctx); err != nil {
			return Result{}, lakehouse.RedactErr(fmt.Errorf("clearing OLake state after slot %s recovery: %w", r.cfg.SlotName, err), r.cfg.ExtraSecrets...)
		}
		if err := r.cfg.WorkerController.StartWorker(ctx); err != nil {
			return Result{}, lakehouse.RedactErr(fmt.Errorf("restarting OLake worker after slot %s recovery: %w", r.cfg.SlotName, err), r.cfg.ExtraSecrets...)
		}
		recovered = true
		recreated = true
	} else {
		recreated, err = r.cfg.SlotEnsurer.EnsureOLakeSlotAndPublication(ctx, r.cfg.PubName, r.cfg.SlotName, r.cfg.Tables)
		if err != nil {
			return Result{}, lakehouse.RedactErr(err, r.cfg.ExtraSecrets...)
		}
	}

	noop := !recreated && !recovered
	conds := lakehouse.RedactConditions([]lakehouse.Condition{{
		Type:    "SlotReady",
		Status:  "True",
		Reason:  "Reconciled",
		Message: fmt.Sprintf("slot=%s pub=%s recovered=%v noop=%v", r.cfg.SlotName, r.cfg.PubName, recovered, noop),
	}}, r.cfg.ExtraSecrets...)
	res := Result{
		Publication:    r.cfg.PubName,
		Slot:           r.cfg.SlotName,
		RecoveredSlot:  recovered,
		IdempotentNoOp: noop,
		Conditions:     conds,
		CompletedAt:    time.Now().UTC(),
	}
	if r.cfg.OnEvent != nil {
		r.cfg.OnEvent("lease/"+lakehouse.LeaseName, lakehouse.RedactSecrets(conds[0].Message, r.cfg.ExtraSecrets...))
	}
	return res, nil
}

var nonPGIdentRe = regexp.MustCompile(`[^a-zA-Z0-9_]+`)

// SanitizePGIdent converts a name into a valid lowercase PostgreSQL identifier.
func SanitizePGIdent(s string) string {
	cleaned := strings.ToLower(nonPGIdentRe.ReplaceAllString(strings.TrimSpace(s), "_"))
	cleaned = strings.Trim(cleaned, "_")
	if cleaned == "" {
		return "emu"
	}
	if len(cleaned) > 48 {
		cleaned = cleaned[:48]
	}
	return cleaned
}

// QuotePGIdent safely double-quotes a PostgreSQL identifier.
func QuotePGIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

// QuotePGLiteral safely single-quotes a PostgreSQL string literal.
func QuotePGLiteral(val string) string {
	return "'" + strings.ReplaceAll(val, "'", "''") + "'"
}

// QuotePGQualifiedTable quotes schema.table safely (defaulting schema to public).
func QuotePGQualifiedTable(t string) string {
	if s, tbl, ok := strings.Cut(t, "."); ok {
		return QuotePGIdent(strings.TrimSpace(s)) + "." + QuotePGIdent(strings.TrimSpace(tbl))
	}
	return QuotePGIdent("public") + "." + QuotePGIdent(strings.TrimSpace(t))
}
