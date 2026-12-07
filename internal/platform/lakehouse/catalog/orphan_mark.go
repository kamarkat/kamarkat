package catalog

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

// OrphanRemovalSuspendedError indicates a maintenance job attempted orphan-file
// removal on a Warehouse still suspended following a lakekeeper-db restore (ADR-118 §10).
type OrphanRemovalSuspendedError struct {
	WarehouseID string
	Reason      string
}

func (e *OrphanRemovalSuspendedError) Error() string {
	return fmt.Sprintf("orphan-file removal is suspended on warehouse %q (%s) until catalog-to-storage comparison completes", e.WarehouseID, e.Reason)
}

// OrphanSuspensionMark records why a Warehouse's orphan-file removal is suspended.
type OrphanSuspensionMark struct {
	WarehouseID string    `json:"warehouseId"`
	Reason      string    `json:"reason"`
	MarkedAt    time.Time `json:"markedAt"`
}

// OrphanSuspensionStore persists "orphan removal suspended" marks per Warehouse.
type OrphanSuspensionStore interface {
	MarkOrphanRemovalSuspended(ctx context.Context, warehouseID, reason string) error
	ClearOrphanRemovalSuspended(ctx context.Context, warehouseID string) error
	GetOrphanRemovalSuspension(ctx context.Context, warehouseID string) (*OrphanSuspensionMark, error)
}

// MemoryOrphanStore is an in-memory OrphanSuspensionStore for tests and local sandboxes.
type MemoryOrphanStore struct {
	mu    sync.RWMutex
	marks map[string]OrphanSuspensionMark
}

// NewMemoryOrphanStore constructs an in-memory orphan suspension mark store.
func NewMemoryOrphanStore() *MemoryOrphanStore {
	return &MemoryOrphanStore{marks: map[string]OrphanSuspensionMark{}}
}

func (m *MemoryOrphanStore) MarkOrphanRemovalSuspended(_ context.Context, warehouseID, reason string) error {
	if strings.TrimSpace(warehouseID) == "" {
		return fmt.Errorf("warehouseID is required to mark orphan removal suspended")
	}
	if strings.TrimSpace(reason) == "" {
		return fmt.Errorf("reason is required to mark orphan removal suspended")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.marks[warehouseID] = OrphanSuspensionMark{
		WarehouseID: warehouseID,
		Reason:      reason,
		MarkedAt:    time.Now().UTC(),
	}
	return nil
}

func (m *MemoryOrphanStore) ClearOrphanRemovalSuspended(_ context.Context, warehouseID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.marks, warehouseID)
	return nil
}

func (m *MemoryOrphanStore) GetOrphanRemovalSuspension(_ context.Context, warehouseID string) (*OrphanSuspensionMark, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	mark, ok := m.marks[warehouseID]
	if !ok {
		return nil, nil
	}
	cp := mark
	return &cp, nil
}

// SuspendOrphanRemovalForAll marks every Warehouse suspended after a lakekeeper-db restore.
func SuspendOrphanRemovalForAll(ctx context.Context, store OrphanSuspensionStore, warehouseIDs []string, reason string) error {
	if store == nil {
		return fmt.Errorf("orphan suspension store is required")
	}
	for _, whID := range warehouseIDs {
		if err := store.MarkOrphanRemovalSuspended(ctx, whID, reason); err != nil {
			return err
		}
	}
	return nil
}

// AssertOrphanRemovalAllowed refuses orphan-file removal when the Warehouse carries a suspension mark.
func AssertOrphanRemovalAllowed(ctx context.Context, store OrphanSuspensionStore, warehouseID string) error {
	if store == nil {
		return fmt.Errorf("orphan suspension store is required")
	}
	mark, err := store.GetOrphanRemovalSuspension(ctx, warehouseID)
	if err != nil {
		return err
	}
	if mark != nil {
		return &OrphanRemovalSuspendedError{WarehouseID: warehouseID, Reason: mark.Reason}
	}
	return nil
}

// CatalogStorageComparator reconciles restored Lakekeeper catalog entries against
// actual object-store data keys before allowing orphan removal to resume.
type CatalogStorageComparator func(ctx context.Context, warehouseID string) error

// CompleteCatalogComparison runs compare for warehouseID and clears its suspension
// mark only when comparison succeeds; errors keep orphan removal suspended.
func CompleteCatalogComparison(ctx context.Context, store OrphanSuspensionStore, warehouseID string, compare CatalogStorageComparator) error {
	if store == nil {
		return fmt.Errorf("orphan suspension store is required")
	}
	if compare == nil {
		return fmt.Errorf("catalog-to-storage comparator is required")
	}
	if err := compare(ctx, warehouseID); err != nil {
		return err
	}
	return store.ClearOrphanRemovalSuspended(ctx, warehouseID)
}
