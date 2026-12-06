package emulator

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ResolvedWebhook binds a declared webhook source with its resolved secret and gateway path.
type ResolvedWebhook struct {
	Name            string
	Path            string
	Secret          string
	SignatureHeader string
	Algorithm       string
}

func resolveWebhookSources(specs []WebhookSourceSpec, vc VarContext) (map[string]ResolvedWebhook, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make(map[string]ResolvedWebhook, len(specs))
	for _, s := range specs {
		sec, err := vc.ResolveString(s.Secret)
		if err != nil {
			return nil, fmt.Errorf("webhook %q secret: %w", s.Name, err)
		}
		path := s.Path
		if path == "" {
			path = "/v1/webhooks/" + s.Name
		}
		sigHeader := s.SignatureHeader
		if sigHeader == "" {
			sigHeader = "X-Hub-Signature-256"
		}
		alg := strings.ToLower(strings.TrimSpace(s.Algorithm))
		if alg == "" {
			alg = "sha256="
		}
		out[s.Name] = ResolvedWebhook{
			Name:            s.Name,
			Path:            path,
			Secret:          sec,
			SignatureHeader: sigHeader,
			Algorithm:       alg,
		}
	}
	return out, nil
}

// ComputeWebhookHMAC signs body using SHA-256 HMAC and formats it according to alg ("sha256=" or "hex").
func ComputeWebhookHMAC(secret string, body []byte, alg string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	sum := hex.EncodeToString(mac.Sum(nil))
	if alg == "hex" {
		return sum
	}
	return "sha256=" + sum
}

// DeliverSignedWebhook posts an HMAC-signed payload through AgentGateway to the declared webhook route.
func DeliverSignedWebhook(ctx context.Context, gwURL string, wh ResolvedWebhook, event, deliveryID string, payload []byte, extraHeaders map[string]string) (int, []byte, error) {
	if deliveryID == "" {
		deliveryID = fmt.Sprintf("kakt-wh-%d", time.Now().UnixNano())
	}
	if event == "" {
		event = "ping"
	}
	targetURL := strings.TrimRight(gwURL, "/") + wh.Path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Kakt-Webhook-Provider", wh.Name)
	req.Header.Set("X-Kakt-Webhook-Event", event)
	req.Header.Set("X-Kakt-Webhook-Delivery", deliveryID)
	if strings.EqualFold(wh.Name, "github") {
		req.Header.Set("X-GitHub-Event", event)
		req.Header.Set("X-GitHub-Delivery", deliveryID)
	}
	if wh.Secret != "" {
		req.Header.Set(wh.SignatureHeader, ComputeWebhookHMAC(wh.Secret, payload, wh.Algorithm))
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, respBody, nil
}
