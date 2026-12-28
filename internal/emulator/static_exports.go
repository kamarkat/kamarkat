package emulator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"

	"github.com/kamarkat/kamarkat/internal/platform/objectstore"
	ejoembedded "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/pkg/embedded"
)

// staticExports reads published app exports (ADR-108 amendment 2026-12-25, published apps) from the instance's
// own object storage, the store a product's publish writes to.
type staticExports struct{ c *objectstore.Client }

func newStaticExports(s3 *S3Supervisor, caPEM []byte) (*staticExports, error) {
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the instance CA certificate does not parse")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	c, err := objectstore.NewWithTransport(s3.URL, s3.Region, s3.AccessKeyID, s3.SecretKey, transport)
	if err != nil {
		return nil, fmt.Errorf("reading published exports from object storage: %w", err)
	}
	return &staticExports{c: c}, nil
}

func (s *staticExports) Open(ctx context.Context, bucket, key string) (ejoembedded.StaticObject, error) {
	o, err := s.c.Get(ctx, bucket, key)
	if errors.Is(err, objectstore.ErrNoObject) {
		return ejoembedded.StaticObject{}, ejoembedded.ErrNoObject
	}
	if err != nil {
		return ejoembedded.StaticObject{}, err
	}
	return ejoembedded.StaticObject{Body: o.Body, ContentType: o.ContentType, Size: o.Size, ETag: o.ETag}, nil
}
