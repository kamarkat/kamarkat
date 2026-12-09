package secrets

import (
	"context"
	"fmt"

	"github.com/kamarkat/kamarkat/operators/hub-operator/internal/openbao"
)

// An application's analytics credentials (ADR-123 §2, §4a). The three role
// passwords live in its analytics scope, which only its cluster's platform
// identity reads; the ingest password is also copied into the application's
// own scope, the one credential its namespace holds.
const (
	AnalyticsIngestPasswordKey = "ingest-password"
	AnalyticsDBTPasswordKey    = "dbt-password"
	AnalyticsCubePasswordKey   = "cube-password"
	// TenantAnalyticsIngestKey is the ingest password in the tenant scope.
	TenantAnalyticsIngestKey = "ANALYTICS_INGEST_PASSWORD"
)

// EnsureAnalytics seeds an application's analytics passwords and its transit
// signing key. Generated once: when none exists and the application was never
// provisioned, all three are generated; a partial set, or none for an
// application already provisioned, is a fault needing manual recovery, since
// regenerating would lock out the roles' running holders.
func (c *Store) EnsureAnalytics(ctx context.Context, clusterName, appId string, previouslyProvisioned bool) error {
	scope := openbao.AnalyticsScope(clusterName, appId)
	keys := []string{AnalyticsIngestPasswordKey, AnalyticsDBTPasswordKey, AnalyticsCubePasswordKey}
	present := 0
	for _, k := range keys {
		ok, err := c.SecretExists(ctx, scope, k)
		if err != nil {
			return fmt.Errorf("check %s/%s: %w", scope, k, err)
		}
		if ok {
			present++
		}
	}
	switch {
	case present == len(keys):
	case present == 0 && !previouslyProvisioned:
		if err := c.GenerationAllowed(ctx); err != nil {
			return err
		}
		for _, k := range keys {
			pw, err := c.Password(ctx)
			if err != nil {
				return fmt.Errorf("generate %s/%s: %w", scope, k, err)
			}
			if err := c.CreateSecret(ctx, scope, k, pw); err != nil {
				return fmt.Errorf("write %s/%s: %w", scope, k, err)
			}
		}
	default:
		return fmt.Errorf("analytics credentials of %s are incomplete in %s (%d of %d) for an application already provisioned: manual recovery required",
			appId, scope, present, len(keys))
	}
	ingest, err := c.GetSecret(ctx, scope, AnalyticsIngestPasswordKey)
	if err != nil {
		return fmt.Errorf("read %s/%s: %w", scope, AnalyticsIngestPasswordKey, err)
	}
	if err := c.UpdateSecret(ctx, openbao.TenantScope(clusterName, appId), TenantAnalyticsIngestKey, ingest); err != nil {
		return fmt.Errorf("deliver the ingest password to %s: %w", appId, err)
	}
	return c.Bao.EnsureTransitKey(ctx, openbao.AnalyticsTransitKey(clusterName, appId))
}
