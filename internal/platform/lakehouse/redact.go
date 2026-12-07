package lakehouse

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// LeaseName is the Kubernetes Lease held during ADR-118 §3/§5 OLake slot reconciliation.
	LeaseName = "lakehouse-reconciler"

	// RedactedPlaceholder replaces sensitive values across logs, errors, status, and conditions.
	RedactedPlaceholder = "REDACTED"
)

// DataDeclaration declares an application data product/domain replicated into _raw.
type DataDeclaration struct {
	Domain                  string   `yaml:"domain" json:"domain"`
	Dataset                 string   `yaml:"dataset" json:"dataset"`
	Tables                  []string `yaml:"tables,omitempty" json:"tables,omitempty"`
	ResolutionWindowMinutes int      `yaml:"resolutionWindowMinutes,omitempty" json:"resolutionWindowMinutes,omitempty"`
}

// Condition represents one redacted status condition emitted by lakehouse reconcilers.
type Condition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// MissingFieldError reports a missing required lakehouse configuration field without fallbacks.
type MissingFieldError struct {
	Field string
}

func (e *MissingFieldError) Error() string {
	return fmt.Sprintf("lakehouse configuration missing required field %q", e.Field)
}

var (
	urlPasswordRe = regexp.MustCompile(`://([^/:@\s]+):([^/@\s]+)@`)
	kvPasswordRe  = regexp.MustCompile(`(?i)(password|secret|token|client_secret|access_key|secret_access_key)=([^\s&"']+)`)
)

// RedactSecrets masks URL credentials, key/value secrets, and explicit secret
// literals before any message is recorded in logs, events, status, or conditions.
func RedactSecrets(msg string, extraSecrets ...string) string {
	out := urlPasswordRe.ReplaceAllString(msg, "://$1:"+RedactedPlaceholder+"@")
	out = kvPasswordRe.ReplaceAllString(out, "$1="+RedactedPlaceholder)
	for _, s := range extraSecrets {
		trimmed := strings.TrimSpace(s)
		if len(trimmed) >= 4 {
			out = strings.ReplaceAll(out, trimmed, RedactedPlaceholder)
		}
	}
	return out
}

// RedactErr returns an error whose message has all sensitive values masked.
func RedactErr(err error, extraSecrets ...string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s", RedactSecrets(err.Error(), extraSecrets...))
}

// RedactStrings returns a copy of vals with every string masked via RedactSecrets.
func RedactStrings(vals []string, extraSecrets ...string) []string {
	if len(vals) == 0 {
		return nil
	}
	out := make([]string, len(vals))
	for i, v := range vals {
		out[i] = RedactSecrets(v, extraSecrets...)
	}
	return out
}

// RedactConditions returns a copy of conds with Reason and Message scrubbed.
func RedactConditions(conds []Condition, extraSecrets ...string) []Condition {
	if len(conds) == 0 {
		return nil
	}
	out := make([]Condition, len(conds))
	for i, c := range conds {
		out[i] = Condition{
			Type:    c.Type,
			Status:  c.Status,
			Reason:  RedactSecrets(c.Reason, extraSecrets...),
			Message: RedactSecrets(c.Message, extraSecrets...),
		}
	}
	return out
}
