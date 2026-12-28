package artefacttrust

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	h, err := DigestHex(digest)
	if err != nil {
		return "", err
	}
	return "sha256-" + h + ".att", nil
}

type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	ArtifactType  string       `json:"artifactType,omitempty"`
	Config        Descriptor   `json:"config"`
	Layers        []Descriptor `json:"layers"`
}

// OCI distribution API paths (distribution-spec v1.1).
func ociBlobUploadsPath(repo string) string   { return "/v2/" + repo + "/blobs/uploads/" }
func ociManifestPath(repo, ref string) string { return "/v2/" + repo + "/manifests/" + ref }
func ociBlobPath(repo, digest string) string  { return "/v2/" + repo + "/blobs/" + digest }

// EmptyConfig is the OCI empty descriptor's content.
var EmptyConfig = []byte("{}")

// OCIClient speaks the OCI distribution API to one registry.
type OCIClient struct {
	// Base is the registry's scheme and host, e.g. http://127.0.0.1:5000.
	Base string
	HTTP *http.Client
	// TokenFile holds the builder's projected token (audience
	// analytics-signing), sent as a bearer on every request and re-read each
	// time, since the kubelet rewrites it.
	TokenFile string
}

// do sends req with the builder's bearer token.
func (c OCIClient) do(req *http.Request) (*http.Response, error) {
	if strings.TrimSpace(c.TokenFile) == "" {
		return nil, fmt.Errorf("the analytics registry needs the builder's token file")
	}
	tok, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, fmt.Errorf("reading the builder's token: %w", err)
	}
	req.Header.Set(HeaderAuthorization, BearerPrefix+strings.TrimSpace(string(tok)))
	return c.HTTP.Do(req)
}

// DigestOf is the OCI digest of b: sha256:<hex>.
func DigestOf(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func (c OCIClient) pushBlob(ctx context.Context, repo string, b []byte) (Descriptor, error) {
	d := DigestOf(b)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.Base+ociBlobUploadsPath(repo), nil)
	res, err := c.do(req)
	if err != nil {
		return Descriptor{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		return Descriptor{}, fmt.Errorf("starting a blob upload to %s: HTTP %d", repo, res.StatusCode)
	}
	loc, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		return Descriptor{}, err
	}
	base, _ := url.Parse(c.Base)
	loc = base.ResolveReference(loc)
	q := loc.Query()
	q.Set("digest", d)
	loc.RawQuery = q.Encode()
	req, _ = http.NewRequestWithContext(ctx, http.MethodPut, loc.String(), bytes.NewReader(b))
	req.Header.Set(HeaderContentType, ociBlobMediaType)
	res, err = c.do(req)
	if err != nil {
		return Descriptor{}, err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return Descriptor{}, fmt.Errorf("uploading blob %s to %s: HTTP %d", d, repo, res.StatusCode)
	}
	return Descriptor{Digest: d, Size: int64(len(b))}, nil
}

func (c OCIClient) pushManifest(ctx context.Context, repo, reference string, m Manifest) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, c.Base+ociManifestPath(repo, reference), bytes.NewReader(b))
	req.Header.Set(HeaderContentType, OCIManifestMediaType)
	res, err := c.do(req)
	if err != nil {
		return "", err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("pushing manifest %s:%s: HTTP %d", repo, reference, res.StatusCode)
	}
	return DigestOf(b), nil
}

func (c OCIClient) PushSingleLayer(ctx context.Context, repo, reference, artifactType, configType, layerType string, layer []byte) (string, error) {
	cfg, err := c.pushBlob(ctx, repo, EmptyConfig)
	if err != nil {
		return "", err
	}
	cfg.MediaType = configType
	l, err := c.pushBlob(ctx, repo, layer)
	if err != nil {
		return "", err
	}
	l.MediaType = layerType
	m := Manifest{SchemaVersion: 2, MediaType: OCIManifestMediaType, ArtifactType: artifactType, Config: cfg, Layers: []Descriptor{l}}
	if reference == "" {
		b, _ := json.Marshal(m)
		reference = DigestOf(b)
	}
	return c.pushManifest(ctx, repo, reference, m)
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
	_, err = c.PushSingleLayer(ctx, repo, tag, AttestationMediaType, ociEmptyMediaType, AttestationMediaType, b)
	return err
}

func (c OCIClient) get(ctx context.Context, path, accept string, limit int64) ([]byte, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.Base+path, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	res, err := c.do(req)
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

// Reader reads manifests and blobs: an OCIClient over HTTP, or a store.
type Reader interface {
	ManifestBytes(ctx context.Context, repo, reference string) ([]byte, error)
	BlobBytes(ctx context.Context, repo, digest string) ([]byte, error)
}

func (c OCIClient) ManifestBytes(ctx context.Context, repo, reference string) ([]byte, error) {
	return c.get(ctx, ociManifestPath(repo, reference), OCIManifestMediaType, maxManifestBytes)
}

func (c OCIClient) BlobBytes(ctx context.Context, repo, digest string) ([]byte, error) {
	return c.get(ctx, ociBlobPath(repo, digest), "", maxLayerBytes)
}

func ReadManifest(ctx context.Context, r Reader, repo, reference string) (Manifest, string, error) {
	b, err := r.ManifestBytes(ctx, repo, reference)
	if err != nil {
		return Manifest{}, "", err
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("manifest %s:%s: %w", repo, reference, err)
	}
	return m, DigestOf(b), nil
}

func SingleLayer(ctx context.Context, r Reader, repo string, m Manifest, layerType string) ([]byte, error) {
	if len(m.Layers) != 1 || m.Layers[0].MediaType != layerType {
		return nil, fmt.Errorf("admission: %s must have exactly one %s layer", repo, layerType)
	}
	b, err := r.BlobBytes(ctx, repo, m.Layers[0].Digest)
	if err != nil {
		return nil, err
	}
	if DigestOf(b) != m.Layers[0].Digest {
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

// ParseArtefactRef splits <repository>@sha256:<hex>.
func ParseArtefactRef(ref string) (repository, digest string, err error) {
	i := strings.LastIndex(ref, "@")
	if i <= 0 {
		return "", "", fmt.Errorf("artefact %q is not <repository>@sha256:<hex>: a tag is not an immutable reference", ref)
	}
	repository, digest = ref[:i], ref[i+1:]
	if _, err := DigestHex(digest); err != nil {
		return "", "", err
	}
	return repository, digest, nil
}
