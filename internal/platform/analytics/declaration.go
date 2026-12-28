package analytics

import (
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"strings"
)

// Declaration is an application's capabilities.analytics (ADR-123 §1). Every
// field is required; there are no defaults.
type Declaration struct {
	// IngestionWorkload is the one workload that may call raw.append.
	IngestionWorkload string `json:"ingestionWorkload" yaml:"ingestionWorkload"`
	// CallingWorkloads may query Cube, each with its own ServiceAccount.
	CallingWorkloads []string `json:"callingWorkloads" yaml:"callingWorkloads"`
	// RetentionDays is how long raw facts are kept.
	RetentionDays int `json:"retentionDays" yaml:"retentionDays"`
	// IdempotencyHorizonDays is how long a replayed key is recognised (>= retention).
	IdempotencyHorizonDays int `json:"idempotencyHorizonDays" yaml:"idempotencyHorizonDays"`
	// Builders may sign this application's artefacts (builder-workload form).
	Builders []Builder `json:"builders" yaml:"builders"`
	// SourceRepositories are the organisations builders may build from (§4a).
	SourceRepositories []artefacttrust.RepositoryRule `json:"sourceRepositories" yaml:"sourceRepositories"`
	// Limits are the application's logical limits (§8).
	Limits Limits `json:"limits" yaml:"limits"`
}

// Builder is a workload allowed to sign through the application's signing key.
type Builder struct {
	Workload string `json:"workload" yaml:"workload"`
}

// Limits are per application; compute is per shared stack (ADR-123 §8).
type Limits struct {
	QueryConcurrency    int `json:"queryConcurrency" yaml:"queryConcurrency"`
	QueryTimeoutSeconds int `json:"queryTimeoutSeconds" yaml:"queryTimeoutSeconds"`
	Connections         int `json:"connections" yaml:"connections"`
}

// Platform ceilings a declaration is bounded by.
const (
	MaxQueryConcurrency    = 16
	MaxQueryTimeoutSeconds = 300
	MaxConnections         = 40
	MinRefreshSeconds      = 300
	MaxRefreshSeconds      = 86400
	// MaxRetentionDays bounds retentionDays and idempotencyHorizonDays: two
	// years plus lateness, with one partition per ingestion day.
	MaxRetentionDays = 800
)

// Validate refuses an incomplete or out-of-bounds declaration. workloads is the
// set of workload names the application actually has.
func (d Declaration) Validate(workloads map[string]bool) error {
	var errs []string
	known := func(field, w string) {
		if strings.TrimSpace(w) == "" {
			errs = append(errs, field+" is empty")
		} else if !workloads[w] {
			errs = append(errs, fmt.Sprintf("%s names %q, which this application does not run", field, w))
		}
	}
	known("analytics.ingestionWorkload", d.IngestionWorkload)
	if len(d.CallingWorkloads) == 0 {
		errs = append(errs, "analytics.callingWorkloads must name at least one workload")
	}
	seen := map[string]bool{}
	for _, w := range d.CallingWorkloads {
		known("analytics.callingWorkloads", w)
		if seen[w] {
			errs = append(errs, fmt.Sprintf("analytics.callingWorkloads names %q twice", w))
		}
		seen[w] = true
	}
	if d.RetentionDays < 1 || d.RetentionDays > MaxRetentionDays {
		errs = append(errs, fmt.Sprintf("analytics.retentionDays must be between 1 and %d (got %d)", MaxRetentionDays, d.RetentionDays))
	}
	if d.IdempotencyHorizonDays > MaxRetentionDays {
		errs = append(errs, fmt.Sprintf("analytics.idempotencyHorizonDays must be at most %d (got %d)", MaxRetentionDays, d.IdempotencyHorizonDays))
	}
	if d.IdempotencyHorizonDays < d.RetentionDays {
		errs = append(errs, fmt.Sprintf("analytics.idempotencyHorizonDays (%d) must be at least retentionDays (%d)", d.IdempotencyHorizonDays, d.RetentionDays))
	}
	if len(d.Builders) == 0 {
		errs = append(errs, "analytics.builders must name at least one builder workload")
	}
	for _, b := range d.Builders {
		known("analytics.builders[].workload", b.Workload)
	}
	if len(d.SourceRepositories) == 0 {
		errs = append(errs, "analytics.sourceRepositories must name at least one host and organisation")
	}
	for _, r := range d.SourceRepositories {
		if err := r.Validate(); err != nil {
			errs = append(errs, err.Error())
		}
	}
	bound := func(field string, v, max int) {
		if v < 1 || v > max {
			errs = append(errs, fmt.Sprintf("%s must be between 1 and %d (got %d)", field, max, v))
		}
	}
	bound("analytics.limits.queryConcurrency", d.Limits.QueryConcurrency, MaxQueryConcurrency)
	bound("analytics.limits.queryTimeoutSeconds", d.Limits.QueryTimeoutSeconds, MaxQueryTimeoutSeconds)
	bound("analytics.limits.connections", d.Limits.Connections, MaxConnections)
	if len(errs) > 0 {
		return fmt.Errorf("capabilities.analytics declaration refused:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}
