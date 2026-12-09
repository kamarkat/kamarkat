package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// PublishRequest is what a builder workload publishes: a source directory
// holding dbt/ and cube/, the repository to push it to, and the source it was
// built from.
type PublishRequest struct {
	Dir        string
	Repository string
	SourceURI  string
	GitCommit  string
	// Registry is host:port; SigningURL the platform signing endpoint;
	// TokenFile the builder's projected token for the signing audience.
	Registry   string
	SigningURL string
	TokenFile  string
}

// PublishResult names what was published.
type PublishResult struct {
	Artefact    string `json:"artefact"`
	Digest      string `json:"digest"`
	Attestation string `json:"attestation"`
	Builder     string `json:"builder"`
}

// Publish packs the directory deterministically (PackDir), pushes it, and asks
// the platform to sign its provenance as the calling builder workload.
func Publish(ctx context.Context, r PublishRequest) (PublishResult, error) {
	for name, v := range map[string]string{"dir": r.Dir, "repository": r.Repository, "source URI": r.SourceURI, "git commit": r.GitCommit,
		"registry": r.Registry, "signing URL": r.SigningURL, "signing token file": r.TokenFile} {
		if strings.TrimSpace(v) == "" {
			return PublishResult{}, fmt.Errorf("publish: %s is required", name)
		}
	}
	layer, err := PackDir(r.Dir)
	if err != nil {
		return PublishResult{}, err
	}
	client := &http.Client{Timeout: 2 * time.Minute}
	oci := OCIClient{Base: "http://" + r.Registry, HTTP: client, TokenFile: r.TokenFile}
	digest, err := oci.PushArtefact(ctx, r.Repository, layer)
	if err != nil {
		return PublishResult{}, err
	}
	token, err := os.ReadFile(r.TokenFile)
	if err != nil {
		return PublishResult{}, fmt.Errorf("publish: reading the signing token: %w", err)
	}
	var body SignBody
	body.Repository, body.Digest = r.Repository, digest
	body.Source.URI, body.Source.GitCommit = r.SourceURI, r.GitCommit
	b, _ := json.Marshal(body)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.SigningURL, "/")+SignPath, bytes.NewReader(b))
	req.Header.Set(HeaderAuthorization, BearerPrefix+strings.TrimSpace(string(token)))
	req.Header.Set(HeaderContentType, MediaTypeJSON)
	res, err := client.Do(req)
	if err != nil {
		return PublishResult{}, err
	}
	defer res.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK {
		return PublishResult{}, fmt.Errorf("publish: signing refused: HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out PublishResult
	if err := json.Unmarshal(rb, &out); err != nil {
		return PublishResult{}, err
	}
	out.Digest = digest
	return out, nil
}

// SignBody is the signing endpoint's request: an artefact already in the
// registry, and the source it was built from. The builder identity is the
// authenticated caller, never a field.
type SignBody struct {
	Repository string `json:"repository"`
	Digest     string `json:"digest"`
	Source     struct {
		URI       string `json:"uri"`
		GitCommit string `json:"gitCommit"`
	} `json:"source"`
}
