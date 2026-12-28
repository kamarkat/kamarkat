package gitproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ActorIdentity is a Substrate Actor's verified identity, from its platform-minted JWT (ADR-126 §2).
type ActorIdentity struct {
	Atespace string
	Name     string
	UID      string
}

// Subject is the Actor's subject in an application's authorizer: `ate_actor:<atespace>/<uid>`.
func (a ActorIdentity) Subject() string { return "ate_actor:" + a.Atespace + "/" + a.UID }

// AgentSubject is a kagent Agent's subject in an application's authorizer: `kagent_agent:<namespace>/<agent>`.
func AgentSubject(c *CallerIdentity) string { return "kagent_agent:" + c.Namespace + "/" + c.Name }

// ActorVerifier verifies a platform Actor JWT; an error is a refusal.
type ActorVerifier interface {
	Verify(ctx context.Context, token string) (ActorIdentity, error)
}

// JWKSActorVerifier verifies Actor JWTs against the actor issuer's published keys.
type JWKSActorVerifier struct {
	Issuer   string
	JWKSURL  string
	Audience string
	HTTP     *http.Client
}

func (v *JWKSActorVerifier) Verify(ctx context.Context, token string) (ActorIdentity, error) {
	if v.Issuer == "" || v.JWKSURL == "" || v.Audience == "" {
		return ActorIdentity{}, errors.New("the Actor token verifier is not configured")
	}
	set, err := jwk.Fetch(ctx, v.JWKSURL, jwk.WithHTTPClient(v.HTTP))
	if err != nil {
		return ActorIdentity{}, fmt.Errorf("fetching the actor issuer's keys: %w", err)
	}
	tok, err := jwt.Parse([]byte(token), jwt.WithKeySet(set), jwt.WithIssuer(v.Issuer), jwt.WithAudience(v.Audience), jwt.WithValidate(true))
	if err != nil {
		return ActorIdentity{}, fmt.Errorf("the Actor token is not valid: %w", err)
	}
	var claim struct {
		Atespace  string `json:"atespace"`
		ActorName string `json:"actorName"`
		ActorUID  string `json:"actorUID"`
	}
	var raw map[string]any
	if err := tok.Get("actor.ate.dev", &raw); err != nil {
		return ActorIdentity{}, errors.New("the Actor token has no actor.ate.dev claim")
	}
	b, _ := json.Marshal(raw)
	if err := json.Unmarshal(b, &claim); err != nil || claim.Atespace == "" || claim.ActorName == "" || claim.ActorUID == "" {
		return ActorIdentity{}, errors.New("the Actor token's actor.ate.dev claim is incomplete")
	}
	return ActorIdentity{Atespace: claim.Atespace, Name: claim.ActorName, UID: claim.ActorUID}, nil
}

// Authorizer checks one relationship in an application's authorizer (ADR-121), never caching a decision.
type Authorizer interface {
	Check(ctx context.Context, storeID, modelID, user, relation, object string) (bool, error)
}

// OpenFGAAuthorizer runs OpenFGA's Check over HTTP with the higher-consistency read.
type OpenFGAAuthorizer struct {
	URL string
	// TokenFile holds the caller credential the application's authorizer admits; read on each call.
	TokenFile string
	HTTP      *http.Client
}

func (a *OpenFGAAuthorizer) Check(ctx context.Context, storeID, modelID, user, relation, object string) (bool, error) {
	if a.URL == "" {
		return false, errors.New("the application's authorizer address is not configured")
	}
	body, _ := json.Marshal(map[string]any{
		"tuple_key":              map[string]string{"user": user, "relation": relation, "object": object},
		"authorization_model_id": modelID,
		"consistency":            "HIGHER_CONSISTENCY",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(a.URL, "/")+"/stores/"+storeID+"/check", bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if a.TokenFile != "" {
		tok, err := os.ReadFile(a.TokenFile)
		if err != nil {
			return false, fmt.Errorf("reading the authorizer caller credential: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	}
	client := a.HTTP
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, fmt.Errorf("asking the application's authorizer: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("the application's authorizer answered HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Allowed *bool `json:"allowed"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Allowed == nil {
		return false, fmt.Errorf("the application's authorizer gave no decision: %s", strings.TrimSpace(string(raw)))
	}
	return *out.Allowed, nil
}

// isNoAgent reports kagent's answer that the token's Actor belongs to no Agent Session (a computer view, or a
// session no longer active): the caller then has only its Actor identity. Any other error is a refusal.
func isNoAgent(err error) bool {
	switch status.Code(err) {
	case codes.PermissionDenied, codes.NotFound:
		return true
	}
	return false
}
