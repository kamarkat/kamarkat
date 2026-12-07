package slot

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeSlotEnsurer struct {
	state   SlotState
	steps   *[]string
	failErr error
}

func (f *fakeSlotEnsurer) InspectSlot(_ context.Context, _ string) (SlotState, error) {
	return f.state, nil
}

func (f *fakeSlotEnsurer) DropSlot(_ context.Context, _ string) error {
	*f.steps = append(*f.steps, "drop-slot")
	f.state = SlotState{}
	return f.failErr
}

func (f *fakeSlotEnsurer) EnsureOLakeSlotAndPublication(_ context.Context, _, _ string, _ []string) (bool, error) {
	if f.failErr != nil {
		return false, f.failErr
	}
	*f.steps = append(*f.steps, "ensure-slot-and-pub")
	wasMissing := !f.state.Exists
	f.state = SlotState{Exists: true}
	return wasMissing, nil
}

type fakeWorker struct {
	steps *[]string
}

func (w *fakeWorker) StopWorker(_ context.Context) error {
	*w.steps = append(*w.steps, "stop-worker")
	return nil
}

func (w *fakeWorker) ClearOLakeState(_ context.Context) error {
	*w.steps = append(*w.steps, "clear-olake-state")
	return nil
}

func (w *fakeWorker) StartWorker(_ context.Context) error {
	*w.steps = append(*w.steps, "start-worker")
	return nil
}

func newTestScheme() *runtime.Scheme {
	s := runtime.NewScheme()
	utilruntime.Must(coordinationv1.AddToScheme(s))
	return s
}

func TestSlotLeaseHeldExitsZeroWithoutChanges(t *testing.T) {
	ctx := context.Background()
	k8s := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	var steps []string
	ensurer := &fakeSlotEnsurer{steps: &steps}

	holderA, err := New(Config{
		K8s:         k8s,
		Namespace:   "platform-lakehouse",
		HolderID:    "job-a",
		LeaseTTL:    30 * time.Second,
		SlotEnsurer: ensurer,
		PubName:     "proj_olake_pub",
		SlotName:    "proj_olake_slot",
	})
	if err != nil {
		t.Fatal(err)
	}
	holderB, err := New(Config{
		K8s:         k8s,
		Namespace:   "platform-lakehouse",
		HolderID:    "job-b",
		LeaseTTL:    30 * time.Second,
		SlotEnsurer: ensurer,
		PubName:     "proj_olake_pub",
		SlotName:    "proj_olake_slot",
	})
	if err != nil {
		t.Fatal(err)
	}

	acquired, _, err := holderA.TryAcquireLease(ctx, "job-a")
	if err != nil || !acquired {
		t.Fatalf("holderA TryAcquireLease = (%v, %v)", acquired, err)
	}

	// holderB must exit 0 cleanly with SkippedLeaseHeld=true and zero DB/worker mutations.
	res, err := holderB.Reconcile(ctx, "job-b")
	if err != nil {
		t.Fatalf("expected held lease to exit 0 cleanly, got %v", err)
	}
	if !res.SkippedLeaseHeld || res.LeaseHolder != "job-a" || !res.IdempotentNoOp || len(steps) != 0 {
		t.Fatalf("expected skipped no-op when lease held, got res=%+v steps=%v", res, steps)
	}
}

func TestSlotInvalidatedRecoveryOrderAndRedaction(t *testing.T) {
	ctx := context.Background()
	k8s := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
	var steps []string
	ensurer := &fakeSlotEnsurer{
		state: SlotState{Exists: true, Invalidated: true, InvalidationReason: "wal_removed"},
		steps: &steps,
	}
	worker := &fakeWorker{steps: &steps}

	rec, err := New(Config{
		K8s:              k8s,
		Namespace:        "platform-lakehouse",
		HolderID:         "job-a",
		LeaseTTL:         10 * time.Second,
		SlotEnsurer:      ensurer,
		WorkerController: worker,
		PubName:          "proj_olake_pub",
		SlotName:         "proj_olake_slot",
		ExtraSecrets:     []string{"pg-secret-999"},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := rec.Reconcile(ctx, "job-a")
	if err != nil {
		t.Fatalf("Reconcile invalidated slot: %v", err)
	}
	wantOrder := []string{"stop-worker", "drop-slot", "ensure-slot-and-pub", "clear-olake-state", "start-worker"}
	if !reflect.DeepEqual(steps, wantOrder) {
		t.Fatalf("recovery sequence = %v, want %v", steps, wantOrder)
	}
	if !res.RecoveredSlot || res.IdempotentNoOp {
		t.Fatalf("expected RecoveredSlot=true, IdempotentNoOp=false, got %+v", res)
	}

	// Idempotent second pass runs inspect + ensure cleanly with no worker stop/restart.
	steps = nil
	res2, err := rec.Reconcile(ctx, "job-a")
	if err != nil || !res2.IdempotentNoOp || !reflect.DeepEqual(steps, []string{"ensure-slot-and-pub"}) {
		t.Fatalf("second run mismatch: err=%v res=%+v steps=%v", err, res2, steps)
	}

	// Verify secrets are scrubbed from DB connection errors.
	ensurer.failErr = errors.New("connect postgres://olake:pg-secret-999@analytics-cnpg:5432/proj failed")
	_, err = rec.Reconcile(ctx, "job-a")
	if err == nil || strings.Contains(err.Error(), "pg-secret-999") {
		t.Fatalf("slot error leaked credential: %v", err)
	}
}
