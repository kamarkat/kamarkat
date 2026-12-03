package emulator

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// OIDCServer provides an in-process RS256 OpenID Connect & JWKS provider
// matching Kamarkat's Zitadel/zero-ops-auth contract and previewaccess.Verifier.
type OIDCServer struct {
	Issuer     string
	KeyID      string
	PrivateKey *rsa.PrivateKey
	Events     *EventLog
}

// NewOIDCServer generates a fresh per-instance 2048-bit RSA signing keypair.
func NewOIDCServer(events *EventLog) (*OIDCServer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generating OIDC RSA key: %w", err)
	}
	return &OIDCServer{
		KeyID:      "kakt-emu-key-1",
		PrivateKey: key,
		Events:     events,
	}, nil
}

// TokenRequest specifies claims for a minted RS256 JWT.
type TokenRequest struct {
	Subject  string   `json:"sub"`
	Audience []string `json:"aud,omitempty"`
	Azp      string   `json:"azp,omitempty"`
	TenantID string   `json:"tenant_id,omitempty"`
	Email    string   `json:"email,omitempty"`
	Roles    []string `json:"roles,omitempty"`
	TTLSec   int64    `json:"ttlSeconds,omitempty"`
}

// MintToken signs a genuine RS256 JWT carrying kid in its header.
func (o *OIDCServer) MintToken(req TokenRequest) (string, error) {
	if req.Subject == "" {
		req.Subject = "emu-user-1"
	}
	if req.Azp == "" {
		req.Azp = "waypoint-bff"
	}
	if req.TenantID == "" {
		req.TenantID = "local"
	}
	ttl := time.Hour
	if req.TTLSec > 0 {
		ttl = time.Duration(req.TTLSec) * time.Second
	}
	now := time.Now()
	claims := jwt.MapClaims{
		"iss":       o.Issuer,
		"sub":       req.Subject,
		"azp":       req.Azp,
		"tenant_id": req.TenantID,
		"iat":       now.Unix(),
		"nbf":       now.Unix(),
		"exp":       now.Add(ttl).Unix(),
	}
	if len(req.Audience) > 0 {
		claims["aud"] = req.Audience
	} else {
		claims["aud"] = []string{"waypoint", req.Azp}
	}
	if req.Email != "" {
		claims["email"] = req.Email
	}
	if len(req.Roles) > 0 {
		claims["roles"] = req.Roles
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = o.KeyID
	return tok.SignedString(o.PrivateKey)
}

// Verify checks a bearer token against this OIDCServer's public key and issuer.
func (o *OIDCServer) Verify(raw string) (jwt.MapClaims, error) {
	tok, err := jwt.Parse(raw, func(t *jwt.Token) (any, error) {
		if t.Method.Alg() != jwt.SigningMethodRS256.Alg() {
			return nil, fmt.Errorf("unexpected alg %q", t.Method.Alg())
		}
		return &o.PrivateKey.PublicKey, nil
	}, jwt.WithIssuer(o.Issuer))
	if err != nil {
		return nil, err
	}
	claims, ok := tok.Claims.(jwt.MapClaims)
	if !ok || !tok.Valid {
		return nil, fmt.Errorf("invalid token")
	}
	return claims, nil
}

// Handler returns the HTTP mux for discovery, JWKS, OAuth2 token, and minting.
func (o *OIDCServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResp(w, http.StatusOK, map[string]any{
			"issuer":                                o.Issuer,
			"jwks_uri":                              strings.TrimRight(o.Issuer, "/") + "/jwks.json",
			"token_endpoint":                        strings.TrimRight(o.Issuer, "/") + "/oauth/v2/token",
			"authorization_endpoint":                strings.TrimRight(o.Issuer, "/") + "/oauth/v2/authorize",
			"id_token_signing_alg_values_supported": []string{"RS256"},
			"response_types_supported":              []string{"code", "token", "id_token"},
			"subject_types_supported":               []string{"public"},
		})
	})
	mux.HandleFunc("GET /jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		pub := &o.PrivateKey.PublicKey
		n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
		e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
		writeJSONResp(w, http.StatusOK, map[string]any{
			"keys": []map[string]string{{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": o.KeyID,
				"n":   n,
				"e":   e,
			}},
		})
	})
	mux.HandleFunc("POST /oauth/v2/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		clientID := r.FormValue("client_id")
		if clientID == "" {
			if u, _, ok := r.BasicAuth(); ok {
				clientID = u
			}
		}
		if clientID == "" {
			clientID = "emu-service-client"
		}
		tok, err := o.MintToken(TokenRequest{
			Subject: "sa:" + clientID,
			Azp:     clientID,
			TTLSec:  3600,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"access_token": tok,
			"token_type":   "Bearer",
			"expires_in":   3600,
		})
	})
	mux.HandleFunc("POST /__emu/auth/token", func(w http.ResponseWriter, r *http.Request) {
		var req TokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tok, err := o.MintToken(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if o.Events != nil {
			o.Events.Record(EventRecord{
				Kind:    "auth",
				Target:  req.Azp,
				Message: fmt.Sprintf("minted RS256 token for sub=%q azp=%q", req.Subject, req.Azp),
			})
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"access_token": tok,
			"token_type":   "Bearer",
		})
	})
	return mux
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
