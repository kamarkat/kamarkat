package analytics

import "embed"

// Runtime holds the platform-owned dbt runtime files, embedded so the
// controller image and `kakt emu` ship exactly the same ones:
//
//	dbt/requirements.lock   dbt-core 1.12.8 + dbt-postgres 1.11.0, hashed
//
// The Cube runtime is the npm package packages/analytics-cube
// (kamarkat-analytics-cube), embedded there as analyticscube.Files.
//
//go:embed dbt/requirements.in dbt/requirements.lock
var Runtime embed.FS

// ModelSetCRD is the AnalyticsModelSet CustomResourceDefinition.
//
//go:embed crd/analyticsmodelsets.yaml
var ModelSetCRD []byte

// Pinned versions (ADR-123 §6, §7).
const (
	DBTCoreVersion     = "1.12.8"
	DBTPostgresVersion = "1.11.0"
	CubeVersion        = "1.8.37"
)
