package emulator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	ejoembedded "github.com/kamarkat/kamarkat/operators/ephemeral-job-operator/pkg/embedded"
)

// kagentActorRoutes reaches a Substrate Actor's port for the embedded
// preview-access service, through this emulator's atenet-router (Kamarkat
// ADR-108 amendment 2026-12-25). The service is an allowed router caller: it
// presents the caller credential, which never reaches the browser or the Actor.
type kagentActorRoutes struct{ emu *Emulator }

func (r kagentActorRoutes) Route(ctx context.Context, atespace, name string, port int32) (ejoembedded.PreviewTarget, bool, error) {
	k := r.emu.Kagent
	if k == nil || k.bridge == nil || k.RouterURL == "" {
		return ejoembedded.PreviewTarget{}, false, errors.New("capabilities.kagent is not running: no Actor router")
	}
	if _, err := k.bridge.GetActor(ctx, &ateapipb.GetActorRequest{Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: name}}); err != nil {
		if status.Code(err) == codes.NotFound {
			return ejoembedded.PreviewTarget{}, false, nil
		}
		return ejoembedded.PreviewTarget{}, false, err
	}
	raw, err := os.ReadFile(k.CallerTokenFile)
	if err != nil {
		return ejoembedded.PreviewTarget{}, false, fmt.Errorf("reading the router caller token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return ejoembedded.PreviewTarget{}, false, errors.New("the router caller token is empty")
	}
	u, err := url.Parse(k.RouterURL)
	if err != nil {
		return ejoembedded.PreviewTarget{}, false, fmt.Errorf("router URL %q: %w", k.RouterURL, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(k.pki.CACertPEM) {
		return ejoembedded.PreviewTarget{}, false, errors.New("the kagent CA certificate does not parse")
	}
	return ejoembedded.PreviewTarget{
		Scheme: u.Scheme,
		Addr:   u.Host,
		Header: http.Header{
			"Ate-Target-Actor":  {atespace + "/" + name},
			"X-Ate-Target-Port": {strconv.Itoa(int(port))},
			"Authorization":     {"Bearer " + token},
		},
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}, true, nil
}
