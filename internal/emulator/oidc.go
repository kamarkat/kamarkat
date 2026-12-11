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

// OIDCClientRecord registers a client and its allowed cross-app target project audiences.
type OIDCClientRecord struct {
	ClientID       string
	ClientSecret   string
	AppID          string
	Kind           string // "service" | "user" | "browser"
	ProjectID      string
	TenantID       string
	AllowedTargets []string
}

// OIDCServer provides an in-process RS256 OpenID Connect & JWKS provider
// matching Kamarkat's Zitadel/zero-ops-auth contract and previewaccess.Verifier.
type OIDCServer struct {
	Issuer          string
	KeyID           string
	PrivateKey      *rsa.PrivateKey
	Events          *EventLog
	DefaultTenantID string
	Clients         map[string]OIDCClientRecord
	Apps            map[string]AppIdentitySpec
	Callers         map[string]CallerIdentitySpec
}

// NewOIDCServer generates a fresh per-instance 2048-bit RSA signing keypair.
func NewOIDCServer(events *EventLog) (*OIDCServer, error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, fmt.Errorf("generating OIDC RSA key: %w", err)
	}
	return &OIDCServer{
		KeyID:  "kakt-emu-key-1",
		PrivateKey: key,
		Events: events,
	}, nil
}

// ConfigureCallers registers app identity projects and allowed caller credentials on o.
func (o *OIDCServer) ConfigureCallers(tenantID string, graph *CallerGraph) {
	if strings.TrimSpace(tenantID) != "" {
		o.DefaultTenantID = strings.TrimSpace(tenantID)
	}
	if graph == nil {
		return
	}
	o.Clients = graph.OIDCRecord
	o.Apps = graph.Apps
	o.Callers = graph.Callers
}

// TokenRequest specifies claims for a minted RS256 JWT.
type TokenRequest struct {
	Subject  string   `json:"sub"`
	Audience []string `json:"aud,omitempty"`
	Azp      string   `json:"azp,omitempty"`
	ClientID string   `json:"client_id,omitempty"`
	TenantID string   `json:"tenant_id,omitempty"`
	Email    string   `json:"email,omitempty"`
	Roles    []string `json:"roles,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Caller   string   `json:"caller,omitempty"`
	Kind     string   `json:"kind,omitempty"`   // "service" | "user"
	Target   string   `json:"target,omitempty"` // target app name
	TTLSec   int64    `json:"ttlSeconds,omitempty"`
}

// MintCallerToken resolves optional Caller / Kind / Target fields against registered
// cross-app caller policies before minting an RS256 access token.
func (o *OIDCServer) MintCallerToken(req TokenRequest) (string, error) {
	if req.Caller != "" {
		ci, ok := o.Callers[req.Caller]
		if !ok {
			return "", fmt.Errorf("unknown caller %q (declare it in callers[] or apps[].backendDependencies)", req.Caller)
		}
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		if kind == "" {
			kind = "service"
		}
		switch kind {
		case "service":
			req.Azp = ci.ServiceClientID
			req.ClientID = ci.ServiceClientID
			if req.Subject == "" {
				req.Subject = "sa:" + ci.ServiceClientID
			}
		case "user":
			if strings.TrimSpace(req.Subject) == "" || strings.TrimSpace(req.Email) == "" {
				return "", fmt.Errorf("caller %q user token requires both sub and email", req.Caller)
			}
			req.Azp = ci.UserClientID
			req.ClientID = ci.UserClientID
		default:
			return "", fmt.Errorf("invalid caller kind %q (expected service or user)", req.Kind)
		}
		if req.TenantID == "" {
			req.TenantID = ci.OrgID
		}
		if req.Target != "" {
			proj, allowed := ci.Targets[req.Target]
			if !allowed {
				return "", fmt.Errorf("caller %q does not declare backendDependencies on target %q", req.Caller, req.Target)
			}
			req.Audience = []string{proj}
			if req.Scope == "" {
				req.Scope = audienceScopeForProject(proj)
			}
		} else if len(req.Audience) == 0 && len(ci.TargetProjects) > 0 {
			req.Audience = append([]string(nil), ci.TargetProjects...)
		}
	} else if req.Target != "" && len(req.Audience) == 0 {
		if appSpec, ok := o.Apps[req.Target]; ok {
			req.Audience = []string{appSpec.ProjectID}
		} else {
			return "", fmt.Errorf("unknown target app %q", req.Target)
		}
	}
	return o.MintToken(req)
}

// MintToken signs a genuine RS256 JWT carrying kid in its header.
func (o *OIDCServer) MintToken(req TokenRequest) (string, error) {
	if req.Subject == "" {
		req.Subject = "emu-user-1"
	}
	if req.Azp == "" {
		req.Azp = "kakt-gateway"
	}
	if req.ClientID == "" {
		req.ClientID = req.Azp
	}
	if req.TenantID == "" {
		if o.DefaultTenantID != "" {
			req.TenantID = o.DefaultTenantID
		} else {
			req.TenantID = "local"
		}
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
		"client_id": req.ClientID,
		"tenant_id": req.TenantID,
		"iat":       now.Unix(),
		"nbf":       now.Unix(),
		"exp":       now.Add(ttl).Unix(),
	}
	if len(req.Audience) > 0 {
		claims["aud"] = req.Audience
	} else {
		claims["aud"] = []string{"kakt-app", req.Azp}
	}
	if req.Email != "" {
		claims["email"] = req.Email
	}
	if req.Scope != "" {
		claims["scope"] = req.Scope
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
		clientSecret := r.FormValue("client_secret")
		if u, p, ok := r.BasicAuth(); ok {
			if clientID == "" {
				clientID = u
			}
			if clientSecret == "" {
				clientSecret = p
			}
		}
		if clientID == "" {
			clientID = "emu-service-client"
		}
		rawScope := strings.TrimSpace(r.FormValue("scope"))
		var requestedAuds []string
		for _, tokScope := range strings.Fields(rawScope) {
			if strings.HasPrefix(tokScope, "urn:zitadel:iam:org:project:id:") && strings.HasSuffix(tokScope, ":aud") {
				mid := strings.TrimSuffix(strings.TrimPrefix(tokScope, "urn:zitadel:iam:org:project:id:"), ":aud")
				if mid != "" {
					requestedAuds = append(requestedAuds, mid)
				}
			}
		}

		req := TokenRequest{
			Subject:  "sa:" + clientID,
			Azp:      clientID,
			ClientID: clientID,
			Scope:    rawScope,
			TTLSec:   3600,
		}
		if rec, registered := o.Clients[clientID]; registered {
			if rec.ClientSecret != "" && clientSecret != rec.ClientSecret {
				writeJSONResp(w, http.StatusUnauthorized, map[string]string{
					"error":             "invalid_client",
					"error_description": "invalid client credentials",
				})
				return
			}
			req.TenantID = rec.TenantID
			if len(requestedAuds) > 0 {
				allowed := make(map[string]bool, len(rec.AllowedTargets))
				for _, t := range rec.AllowedTargets {
					allowed[t] = true
				}
				for _, want := range requestedAuds {
					if !allowed[want] {
						writeJSONResp(w, http.StatusForbidden, map[string]string{
							"error":             "invalid_scope",
							"error_description": fmt.Sprintf("client %q is not authorised for target project %q", clientID, want),
						})
						return
					}
				}
				req.Audience = requestedAuds
			} else if len(rec.AllowedTargets) > 0 {
				req.Audience = append([]string(nil), rec.AllowedTargets...)
			}
		} else if len(requestedAuds) > 0 {
			req.Audience = requestedAuds
		}

		tok, err := o.MintToken(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{
			"access_token": tok,
			"token_type":   "Bearer",
			"expires_in":   3600,
			"scope":        rawScope,
		})
	})
	mux.HandleFunc("POST /__emu/auth/token", func(w http.ResponseWriter, r *http.Request) {
		var req TokenRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		tok, err := o.MintCallerToken(req)
		if err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if o.Events != nil {
			o.Events.Record(EventRecord{
				Kind:    "auth",
				Target:  req.Azp,
				Message: fmt.Sprintf("minted RS256 token for sub=%q azp=%q caller=%q kind=%q", req.Subject, req.Azp, req.Caller, req.Kind),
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
