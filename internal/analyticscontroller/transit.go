package analyticscontroller

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// OpenBao paths and names (ADR-117 §4, ADR-123 §4a).
const (
	// OpenBaoAudience is the audience of the token the controller logs in with.
	OpenBaoAudience = "openbao"
	// OpenBaoRole is the controller's role on its cluster's auth mount.
	OpenBaoRole = "analytics"
	// TransitMount is OpenBao's transit engine.
	TransitMount = "transit"
	// transitSignaturePrefix precedes every transit signature: vault:v<n>:.
	transitSignaturePrefix = "vault:v"
)

// TransitKeyName is the per-application signing key: analytics-<cluster>-<app>.
// hub-operator creates it; the controller only signs with it and reads its
// public half.
func TransitKeyName(cluster, app string) string { return "analytics-" + cluster + "-" + app }

// OpenBao is the controller's client for its cluster's OpenBao role.
type OpenBao struct {
	Addr      string // https://openbao.<hubDomain>
	Mount     string // spoke-<cluster>
	TokenFile string // projected token, audience openbao
	HTTP      *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
}

// NewOpenBao builds a client trusting caFile in addition to the system roots.
func NewOpenBao(addr, mount, tokenFile, caFile string) (*OpenBao, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("read OpenBao CA: %w", err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("OpenBao CA %s holds no certificate", caFile)
		}
	}
	return &OpenBao{Addr: strings.TrimRight(addr, "/"), Mount: mount, TokenFile: tokenFile,
		HTTP: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}}, nil
}

func (o *OpenBao) call(ctx context.Context, method, path, token string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, o.Addr+"/v1/"+path, rd)
	if err != nil {
		return err
	}
	if token != "" {
		req.Header.Set("X-Vault-Token", token)
	}
	res, err := o.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("OpenBao %s: %w", path, err)
	}
	defer res.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode/100 != 2 {
		return fmt.Errorf("OpenBao %s: HTTP %d: %s", path, res.StatusCode, strings.TrimSpace(string(rb)))
	}
	return json.Unmarshal(rb, out)
}

// login returns a valid client token, logging in again before expiry.
func (o *OpenBao) login(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.token != "" && time.Now().Before(o.expires) {
		return o.token, nil
	}
	jwt, err := os.ReadFile(o.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read the OpenBao login token: %w", err)
	}
	var out struct {
		Auth struct {
			ClientToken   string `json:"client_token"`
			LeaseDuration int    `json:"lease_duration"`
		} `json:"auth"`
	}
	if err := o.call(ctx, http.MethodPost, "auth/"+o.Mount+"/login", "",
		map[string]string{"role": OpenBaoRole, "jwt": strings.TrimSpace(string(jwt))}, &out); err != nil {
		return "", err
	}
	if out.Auth.ClientToken == "" {
		return "", fmt.Errorf("OpenBao login on %s returned no token", o.Mount)
	}
	o.token = out.Auth.ClientToken
	// Renewed at half its lease, so a request never carries an expiring token.
	o.expires = time.Now().Add(time.Duration(out.Auth.LeaseDuration) * time.Second / 2)
	return o.token, nil
}

// PublicKey reads the latest version of a transit key's public half.
func (o *OpenBao) PublicKey(ctx context.Context, key string) (*ecdsa.PublicKey, error) {
	tok, err := o.login(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Type          string `json:"type"`
			LatestVersion int    `json:"latest_version"`
			Keys          map[string]struct {
				PublicKey string `json:"public_key"`
			} `json:"keys"`
		} `json:"data"`
	}
	if err := o.call(ctx, http.MethodGet, TransitMount+"/keys/"+key, tok, nil, &out); err != nil {
		return nil, err
	}
	if out.Data.Type != "ecdsa-p256" {
		return nil, fmt.Errorf("transit key %s is %q, not ecdsa-p256", key, out.Data.Type)
	}
	v, ok := out.Data.Keys[strconv.Itoa(out.Data.LatestVersion)]
	if !ok {
		return nil, fmt.Errorf("transit key %s has no version %d", key, out.Data.LatestVersion)
	}
	return artefacttrust.ParsePublicKey([]byte(v.PublicKey))
}

// TransitSigner signs with one application's transit key. Its key id is the
// public half's, so an envelope names the key that verifies it.
type TransitSigner struct {
	Bao *OpenBao
	Key string
	ID  string
}

// Sign signs a SHA-256 digest; the signature is ASN.1 DER, as DSSE verification expects.
func (t TransitSigner) Sign(ctx context.Context, sum []byte) ([]byte, error) {
	tok, err := t.Bao.login(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data struct {
			Signature string `json:"signature"`
		} `json:"data"`
	}
	if err := t.Bao.call(ctx, http.MethodPost, TransitMount+"/sign/"+t.Key, tok, map[string]any{
		"input": base64.StdEncoding.EncodeToString(sum), "prehashed": true,
		"hash_algorithm": "sha2-256", "marshaling_algorithm": "asn1",
	}, &out); err != nil {
		return nil, err
	}
	rest, ok := strings.CutPrefix(out.Data.Signature, transitSignaturePrefix)
	if !ok {
		return nil, fmt.Errorf("transit returned an unrecognised signature")
	}
	_, enc, ok := strings.Cut(rest, ":")
	if !ok {
		return nil, fmt.Errorf("transit returned an unrecognised signature")
	}
	return base64.StdEncoding.DecodeString(enc)
}

func (t TransitSigner) KeyID() string { return t.ID }
