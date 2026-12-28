package artefacttrust

import (
	"fmt"
	"strings"
)

// The artefact-trust service's wire contract (Kamarkat ADR-123 §4a), shared by every declared builder whatever
// the artefact: analytics models and business releases alike. The audience keeps the name ADR-123 published.
const (
	SigningAudience = "analytics-signing"
	SignPath        = "/v1/sign"

	HeaderAuthorization = "Authorization"
	BearerPrefix        = "Bearer "
	HeaderContentType   = "Content-Type"
	MediaTypeJSON       = "application/json"

	ServiceAccountUserPrefix = "system:serviceaccount:"

	BuildTypeBuilderWorkload = "https://kamarkat.io/analytics/builder-workload/v1"
)

// Fetched is an artefact as fetched by digest, with its attestation.
type Fetched struct {
	Digest      string
	Files       map[string][]byte
	Attestation Envelope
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

// DigestHex returns the hex of a sha256:<hex> digest, refusing anything else.
func DigestHex(digest string) (string, error) {
	const p = "sha256:"
	if !strings.HasPrefix(digest, p) || len(digest) != len(p)+64 {
		return "", fmt.Errorf("digest %q is not sha256:<64 hex>", digest)
	}
	h := digest[len(p):]
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", fmt.Errorf("digest %q is not lowercase hex", digest)
		}
	}
	return h, nil
}
