package analytics

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// OCI media types of the artefact and its attestation (ADR-123 §4, §4a).
const (
	OCIManifestMediaType = "application/vnd.oci.image.manifest.v1+json"
	ociEmptyMediaType    = "application/vnd.oci.empty.v1+json"
	ociBlobMediaType     = "application/octet-stream"
	maxManifestBytes     = 1 << 20
	maxLayerBytes        = 64 << 20
)

// AttestationTag is the tag an artefact's attestation is published under,
// next to it in the same repository: sha256-<hex>.att.
func AttestationTag(digest string) (string, error) {
	h, err := digestHex(digest)
	if err != nil {
		return "", err
	}
	return "sha256-" + h + ".att", nil
}

type ociDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type ociManifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	ArtifactType  string          `json:"artifactType,omitempty"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
}

// OCI distribution API paths (distribution-spec v1.1).
func ociBlobUploadsPath(repo string) string   { return "/v2/" + repo + "/blobs/uploads/" }
func ociManifestPath(repo, ref string) string { return "/v2/" + repo + "/manifests/" + ref }
func ociBlobPath(repo, digest string) string  { return "/v2/" + repo + "/blobs/" + digest }

// emptyConfig is the OCI empty descriptor's content.
var emptyConfig = []byte("{}")

// OCIClient speaks the OCI distribution API to one registry.
type OCIClient struct {
	// Base is the registry's scheme and host, e.g. http://127.0.0.1:5000.
	Base string
	HTTP *http.Client
}

func digestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func (c OCIClient) pushBlob(ctx context.Context, repo string, b []byte) (ociDescriptor, error) {
	d := digestOf(b)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+ociBlobUploadsPath(repo), nil)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return ociDescriptor{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return ociDescriptor{}, fmt.Errorf("starting a blob upload to %s: HTTP %d", repo, res.StatusCode)
	}
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		return ociDescriptor{}, err
	}
	base, _ := url.Parse(c.Base)
	loc = base.ResolveReference(loc)
	q := loc.Query()
	q.Set("digest", d)
	loc.RawQuery = q.Encode()
	req, _ = http.NewRequestWithContext(ctx, http.MethodPut, loc.String(), bytes.NewReader(b))
	req.Header.Set(HeaderContentType, ociBlobMediaType)
	res, err = c.HTTP.Do(req)
	if err != nil {
		return ociDescriptor{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return ociDescriptor{}, fmt.Errorf("uploading blob %s to %s: HTTP %d", d, repo, res.StatusCode)
	}
	return ociDescriptor{Digest: d, Size: int64(len(b))}, nil
}

func (c OCIClient) pushManifest(ctx context.Context, repo, reference string, m ociManifest) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, c.Base+ociManifestPath(repo, reference), bytes.NewReader(b))
	req.Header.Set(HeaderContentType, OCIManifestMediaType)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("pushing manifest %s:%s: HTTP %d", repo, reference, res.StatusCode)
	}
	return digestOf(b), nil
}

func (c OCIClient) pushSingleLayer(ctx context.Context, repo, reference, artifactType, configType, layerType string, layer []byte) (string, error) {
	cfg, err := c.pushBlob(ctx, repo, emptyConfig)
	if err != nil {
		return "", err
	}
	cfg.MediaType = configType
	l, err := c.pushBlob(ctx, repo, layer)
	if err != nil {
		return "", err
	}
	l.MediaType = layerType
	m := ociManifest{SchemaVersion: 2, MediaType: OCIManifestMediaType, ArtifactType: artifactType, Config: cfg, Layers: []ociDescriptor{l}}
	if reference == "" {
		b, _ := json.Marshal(m)
		reference = digestOf(b)
	}
	return c.pushManifest(ctx, repo, reference, m)
}

// PushArtefact publishes an artefact layer (PackLayer's output) and returns its
// manifest digest. The manifest is deterministic: the same layer always has
// the same digest.
func (c OCIClient) PushArtefact(ctx context.Context, repo string, layer []byte) (string, error) {
	return c.pushSingleLayer(ctx, repo, "", ArtefactConfigMediaType, ArtefactConfigMediaType, ArtefactLayerMediaType, layer)
}

// PushAttestation publishes a signed envelope for digest under AttestationTag.
func (c OCIClient) PushAttestation(ctx context.Context, repo, digest string, env Envelope) error {
	tag, err := AttestationTag(digest)
	if err != nil {
		return err
	}
	b, err := json.Marshal(env)
	if err != nil {
		return err
	}
	_, err = c.pushSingleLayer(ctx, repo, tag, AttestationMediaType, ociEmptyMediaType, AttestationMediaType, b)
	return err
}

func (c OCIClient) get(ctx context.Context, path, accept string, limit int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s: HTTP %d", http.MethodGet, path, res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s %s: larger than %d bytes", http.MethodGet, path, limit)
	}
	return b, nil
}

func (c OCIClient) manifest(ctx context.Context, repo, reference string) (ociManifest, string, error) {
	b, err := c.get(ctx, ociManifestPath(repo, reference), OCIManifestMediaType, maxManifestBytes)
	if err != nil {
		return ociManifest{}, "", err
	}
	var m ociManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return ociManifest{}, "", fmt.Errorf("manifest %s:%s: %w", repo, reference, err)
	}
	return m, digestOf(b), nil
}

func (c OCIClient) singleLayer(ctx context.Context, repo string, m ociManifest, layerType string) ([]byte, error) {
	if len(m.Layers) != 1 || m.Layers[0].MediaType != layerType {
		return nil, fmt.Errorf("admission: %s must have exactly one %s layer", repo, layerType)
	}
	b, err := c.get(ctx, ociBlobPath(repo, m.Layers[0].Digest), "", maxLayerBytes)
	if err != nil {
		return nil, err
	}
	if digestOf(b) != m.Layers[0].Digest {
		return nil, fmt.Errorf("digest mismatch: layer %s does not hash to its digest", m.Layers[0].Digest)
	}
	return b, nil
}

// SplitArtefactRef splits <host>/<repository>@sha256:<hex>.
func SplitArtefactRef(ref string) (host, repo, digest string, err error) {
	repository, digest, err := ParseArtefactRef(ref)
	if err != nil {
		return "", "", "", err
	}
	i := strings.Index(repository, "/")
	if i <= 0 || i == len(repository)-1 {
		return "", "", "", fmt.Errorf("artefact %q has no registry host", ref)
	}
	return repository[:i], repository[i+1:], digest, nil
}

// FetchArtefact fetches an artefact and its attestation by digest. The digest
// is recomputed from the manifest bytes, never taken from the registry.
func (c OCIClient) FetchArtefact(ctx context.Context, repo, digest string) (Fetched, error) {
	m, got, err := c.manifest(ctx, repo, digest)
	if err != nil {
		return Fetched{}, fmt.Errorf("admission: fetching %s@%s: %w", repo, digest, err)
	}
	if got != digest {
		return Fetched{Digest: got}, nil
	}
	if m.Config.MediaType != ArtefactConfigMediaType {
		return Fetched{}, fmt.Errorf("admission: %s@%s is not an analytics artefact (config %q)", repo, digest, m.Config.MediaType)
	}
	layer, err := c.singleLayer(ctx, repo, m, ArtefactLayerMediaType)
	if err != nil {
		return Fetched{}, err
	}
	files, err := ReadLayer(bytes.NewReader(layer))
	if err != nil {
		return Fetched{}, err
	}
	tag, _ := AttestationTag(digest)
	am, _, err := c.manifest(ctx, repo, tag)
	if err != nil {
		return Fetched{}, fmt.Errorf("admission: %s@%s has no attestation (%s): %w", repo, digest, tag, err)
	}
	ab, err := c.singleLayer(ctx, repo, am, AttestationMediaType)
	if err != nil {
		return Fetched{}, err
	}
	var env Envelope
	if err := json.Unmarshal(ab, &env); err != nil {
		return Fetched{}, fmt.Errorf("admission: attestation of %s is not a DSSE envelope: %w", digest, err)
	}
	return Fetched{Digest: digest, Files: files, Attestation: env}, nil
}

// HasManifest reports whether repo holds a manifest with exactly digest.
func (c OCIClient) HasManifest(ctx context.Context, repo, digest string) error {
	_, got, err := c.manifest(ctx, repo, digest)
	if err != nil {
		return err
	}
	if got != digest {
		return fmt.Errorf("digest mismatch: %s@%s", repo, digest)
	}
	return nil
}
