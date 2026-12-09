package emulator

import (
	"fmt"
	"strings"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

// validateAnalyticsConfig checks capabilities.analytics and its declaration
// with the same rules a cluster applies (ADR-123 §1), plus the emulator's own:
// each declared workload is an app with its own ServiceAccount (§7a).
func validateAnalyticsConfig(cfg Config) error {
	if !cfg.Capabilities.Analytics {
		if cfg.Analytics != nil {
			return fmt.Errorf("analytics: is declared but capabilities.analytics is false")
		}
		return nil
	}
	if cfg.Analytics == nil {
		return fmt.Errorf("capabilities.analytics needs the analytics: declaration (ingestionWorkload, callingWorkloads, retentionDays, idempotencyHorizonDays, builders, sourceRepositories, limits)")
	}
	if _, err := analytics.NewNames(cfg.TenantID, cfg.AppID); err != nil {
		return fmt.Errorf("capabilities.analytics: %w", err)
	}
	apps := map[string]AppSpec{}
	names := map[string]bool{}
	for _, a := range cfg.Apps {
		apps[a.Name] = a
		names[a.Name] = true
	}
	if err := cfg.Analytics.Validate(names); err != nil {
		return err
	}
	owner := map[string]string{}
	for _, w := range analyticsWorkloads(*cfg.Analytics) {
		sa := strings.TrimSpace(apps[w].Identity)
		if sa == "" {
			return fmt.Errorf("analytics: workload %q needs its own identity (ServiceAccount): the ServiceAccount identifies the workload (ADR-123 §7a)", w)
		}
		if prev, ok := owner[sa]; ok && prev != w {
			return fmt.Errorf("analytics: workloads %q and %q share ServiceAccount %q; each declared workload needs its own", prev, w, sa)
		}
		owner[sa] = w
	}
	for _, a := range cfg.Apps {
		if prev, ok := owner[strings.TrimSpace(a.Identity)]; ok && prev != a.Name {
			return fmt.Errorf("analytics: app %q runs as ServiceAccount %q, which belongs to declared workload %q", a.Name, a.Identity, prev)
		}
	}
	return nil
}

// analyticsWorkloads lists every workload the declaration names, once.
func analyticsWorkloads(d analytics.Declaration) []string {
	seen := map[string]bool{}
	var out []string
	add := func(w string) {
		if !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	add(d.IngestionWorkload)
	for _, w := range d.CallingWorkloads {
		add(w)
	}
	for _, b := range d.Builders {
		add(b.Workload)
	}
	return out
}
