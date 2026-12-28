package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
)

// PushArtefact publishes an analytics artefact layer (PackLayer's output) and returns its manifest digest. The
// manifest is deterministic: the same layer always has the same digest.
func PushArtefact(ctx context.Context, c artefacttrust.OCIClient, repo string, layer []byte) (string, error) {
	return c.PushSingleLayer(ctx, repo, "", ArtefactConfigMediaType, ArtefactConfigMediaType, ArtefactLayerMediaType, layer)
}

// FetchArtefact fetches an analytics artefact and its attestation by digest. The digest is recomputed from the
// manifest bytes, never taken from the registry.
func FetchArtefact(ctx context.Context, c artefacttrust.OCIClient, repo, digest string) (artefacttrust.Fetched, error) {
	return fetchArtefact(ctx, c, repo, digest)
}

// FetchStored fetches an analytics artefact and its attestation from a store, with FetchArtefact's checks.
func FetchStored(ctx context.Context, s artefacttrust.ArtefactStore, app, repo, digest string) (artefacttrust.Fetched, error) {
	return fetchArtefact(ctx, artefacttrust.StoreReader{S: s, App: app}, repo, digest)
}

func fetchArtefact(ctx context.Context, r artefacttrust.Reader, repo, digest string) (artefacttrust.Fetched, error) {
	m, got, err := artefacttrust.ReadManifest(ctx, r, repo, digest)
	if err != nil {
		return artefacttrust.Fetched{}, fmt.Errorf("admission: fetching %s@%s: %w", repo, digest, err)
	}
	if got != digest {
		return artefacttrust.Fetched{Digest: got}, nil
	}
	if m.Config.MediaType != ArtefactConfigMediaType {
		return artefacttrust.Fetched{}, fmt.Errorf("admission: %s@%s is not an analytics artefact (config %q)", repo, digest, m.Config.MediaType)
	}
	layer, err := artefacttrust.SingleLayer(ctx, r, repo, m, ArtefactLayerMediaType)
	if err != nil {
		return artefacttrust.Fetched{}, err
	}
	files, err := ReadLayer(bytes.NewReader(layer))
	if err != nil {
		return artefacttrust.Fetched{}, err
	}
	tag, _ := artefacttrust.AttestationTag(digest)
	am, _, err := artefacttrust.ReadManifest(ctx, r, repo, tag)
	if err != nil {
		return artefacttrust.Fetched{}, fmt.Errorf("admission: %s@%s has no attestation (%s): %w", repo, digest, tag, err)
	}
	ab, err := artefacttrust.SingleLayer(ctx, r, repo, am, artefacttrust.AttestationMediaType)
	if err != nil {
		return artefacttrust.Fetched{}, err
	}
	var env artefacttrust.Envelope
	if err := json.Unmarshal(ab, &env); err != nil {
		return artefacttrust.Fetched{}, fmt.Errorf("admission: attestation of %s is not a DSSE envelope: %w", digest, err)
	}
	return artefacttrust.Fetched{Digest: digest, Files: files, Attestation: env}, nil
}
