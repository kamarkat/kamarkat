package analytics

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrArtefactNotFound is a store miss.
var ErrArtefactNotFound = errors.New("not found")

// ArtefactStore holds the platform registry's content (ADR-123 §4), separated
// per application: a builder writes and reads only its own application's.
// Blobs are content-addressed per application; a manifest is stored under its
// digest and, when pushed by tag, under the tag as well.
type ArtefactStore interface {
	PutBlob(ctx context.Context, app, digest string, b []byte) error
	Blob(ctx context.Context, app, digest string) ([]byte, error)
	PutManifest(ctx context.Context, app, repo, reference string, b []byte) error
	Manifest(ctx context.Context, app, repo, reference string) ([]byte, error)
}

// FetchStored fetches an artefact and its attestation from a store, with the
// same checks as FetchArtefact.
func FetchStored(ctx context.Context, s ArtefactStore, app, repo, digest string) (Fetched, error) {
	return fetchArtefact(ctx, storeReader{s: s, app: app}, repo, digest)
}

type storeReader struct {
	s   ArtefactStore
	app string
}

func (r storeReader) manifestBytes(ctx context.Context, repo, reference string) ([]byte, error) {
	b, err := r.s.Manifest(ctx, r.app, repo, reference)
	if err != nil {
		return nil, fmt.Errorf("manifest %s:%s: %w", repo, reference, err)
	}
	return b, nil
}

func (r storeReader) blobBytes(ctx context.Context, _ string, digest string) ([]byte, error) {
	b, err := r.s.Blob(ctx, r.app, digest)
	if err != nil {
		return nil, fmt.Errorf("blob %s: %w", digest, err)
	}
	return b, nil
}

// hasStoredManifest reports whether repo holds a manifest with exactly digest.
func hasStoredManifest(ctx context.Context, s ArtefactStore, app, repo, digest string) error {
	b, err := s.Manifest(ctx, app, repo, digest)
	if err != nil {
		return err
	}
	if DigestOf(b) != digest {
		return fmt.Errorf("digest mismatch: %s@%s", repo, digest)
	}
	return nil
}

// MemStore is an in-memory ArtefactStore: `kakt emu`'s, whose state ends with
// the instance.
type MemStore struct {
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string][]byte
}

// NewMemStore returns an empty MemStore.
func NewMemStore() *MemStore {
	return &MemStore{blobs: map[string][]byte{}, manifests: map[string][]byte{}}
}

func (m *MemStore) PutBlob(_ context.Context, app, digest string, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[app+"\x00"+digest] = append([]byte(nil), b...)
	return nil
}

func (m *MemStore) Blob(_ context.Context, app, digest string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blobs[app+"\x00"+digest]
	if !ok {
		return nil, ErrArtefactNotFound
	}
	return b, nil
}

func (m *MemStore) PutManifest(_ context.Context, app, repo, reference string, b []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.manifests[app+"\x00"+repo+"\x00"+reference] = append([]byte(nil), b...)
	m.manifests[app+"\x00"+repo+"\x00"+DigestOf(b)] = append([]byte(nil), b...)
	return nil
}

func (m *MemStore) Manifest(_ context.Context, app, repo, reference string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.manifests[app+"\x00"+repo+"\x00"+reference]
	if !ok {
		return nil, ErrArtefactNotFound
	}
	return b, nil
}

// MemStoreSnapshot holds deep-copied OCI blobs and manifests for persistence and
// disk snapshots.
type MemStoreSnapshot struct {
	Blobs     map[string][]byte `json:"blobs,omitempty"`
	Manifests map[string][]byte `json:"manifests,omitempty"`
}

// Snapshot returns an isolated copy of all stored blobs and manifests.
func (m *MemStore) Snapshot() MemStoreSnapshot {
	if m == nil {
		return MemStoreSnapshot{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := MemStoreSnapshot{
		Blobs:     make(map[string][]byte, len(m.blobs)),
		Manifests: make(map[string][]byte, len(m.manifests)),
	}
	for k, v := range m.blobs {
		out.Blobs[k] = append([]byte(nil), v...)
	}
	for k, v := range m.manifests {
		out.Manifests[k] = append([]byte(nil), v...)
	}
	return out
}

// Restore replaces m's contents with a previously captured snapshot.
func (m *MemStore) Restore(snap MemStoreSnapshot) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs = make(map[string][]byte, len(snap.Blobs))
	for k, v := range snap.Blobs {
		m.blobs[k] = append([]byte(nil), v...)
	}
	m.manifests = make(map[string][]byte, len(snap.Manifests))
	for k, v := range snap.Manifests {
		m.manifests[k] = append([]byte(nil), v...)
	}
}

// ArtefactRetention is how long an artefact no model set names is kept before
// the platform removes it, with its attestation (ADR-123 §4).
const ArtefactRetention = 7 * 24 * time.Hour
