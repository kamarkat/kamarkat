package emulator

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CompatibilityFinding reports whether a consumer feature detected in a repo
// is supported by kakt emu Agent Sandbox Mode.
type CompatibilityFinding struct {
	Feature string `json:"feature"`
	Status  string `json:"status"` // supported | partial | unsupported
	Note    string `json:"note"`
	File    string `json:"file,omitempty"`
}

// CheckProject scans dir for Kamarkat CRDs, capability flags, and Helm/auth
// usage and returns a structured compatibility report (modeled on aws-emulator check-project).
func CheckProject(dir string) ([]CompatibilityFinding, error) {
	return CheckProjectWithConfig(context.Background(), dir, "")
}

// CheckProjectWithConfig scans dir and optionally evaluates a specific kamarkat-emu.yaml
// using the exact same shared prerequisite checker as `kakt emu up`.
func CheckProjectWithConfig(ctx context.Context, dir, cfgPath string) ([]CompatibilityFinding, error) {
	findings := map[string]CompatibilityFinding{}
	skipDirs := map[string]bool{".git": true, "node_modules": true, "dist": true, "bin": true, "vendor": true, "reference-projects": true}

	patterns := []struct {
		needle  string
		feature string
		status  string
		note    string
	}{
		{"EphemeralJob", "compute.nutgraf.in/EphemeralJob", "supported", "Real EphemeralJobReconciler + Process Workload Runner (requires imageMap in kamarkat-emu.yaml)"},
		{"PreviewAccess", "compute.nutgraf.in/PreviewAccess", "supported", "Real previewaccess reconciler, webhook, /_handoff & __Host-zo-preview cookies"},
		{"CiliumNetworkPolicy", "cilium.io/CiliumNetworkPolicy", "partial", "Enforced via userspace HTTP/CONNECT proxy (toFQDNs, internal app ports denied, undeclared cluster services refused); raw non-HTTP L4 sockets not intercepted"},
		{"zero-ops-auth", "identity/OIDC (zero-ops-auth)", "supported", "Real RS256 JWKS + JWT minting & verification"},
		{"sandboxed", "RuntimeClass: sandboxed (gVisor)", "partial", "Agent Sandbox Mode runs child OS processes without gVisor kernel isolation"},
		{"databases", "declaration: databases[] (ADR-120)", "supported", "Pinned native PostgreSQL 18.7 supervised without Docker per key (or validated external postgresUrl)"},
		{"capabilities.credits", "capability: credits (Formance)", "supported", "Non-overdraft Formance ledger contract + AgentGateway CEL force guard"},
		{"capabilities.billing", "capability: billing (Lago)", "partial", "Lago customer API contract emulated; PDF Gotenberg rendering returns 501"},
		{"openfga", "authorization: OpenFGA", "supported", "In-process OpenFGA 1.14 engine (capabilities.openfga: true) with memory store, preshared key & snapshot/restore"},
		{"agent-vault", "secret-delivery: agent-vault", "supported", "agent-vault /v1/* endpoints & CA distribution supported"},
		{"workspacePersistence", "storage: workspace-sync + S3", "supported", "In-memory S3 + workspace-sync HTTP endpoints (/checkpoint, /flush, /restore)"},
		{"lakehouse", "capability: lakehouse (ADR-118)", "supported", "Supervised versitygw v1.11.0, Lakekeeper 0.15.1 + OpenFGA, Trino 484 + OPA bridge, OLake 1.2.2, CNPG 1.30.1 Publication/Subscription"},
		{"publications.postgresql.cnpg.io", "postgresql.cnpg.io/Publication+Subscription", "supported", "Pinned CNPG 1.30.1 CRDs + real PostgreSQL 18 logical replication with column allowlists"},
		{"trino-http-event-listener", "lakehouse/query-events (ADR-118 §8)", "supported", "Built-in Trino HTTP event listener writing traceToken records to <stateDir>/lakehouse/query-events.jsonl"},
	}

	lakehouseDetected := false
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		switch ext {
		case ".ts", ".tsx", ".js", ".go", ".py", ".yaml", ".yml", ".json":
		default:
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > 512*1024 {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		text := string(raw)
		if strings.Contains(text, "lakehouse") || strings.Contains(text, "Lakekeeper") || strings.Contains(text, "publications.postgresql.cnpg.io") {
			lakehouseDetected = true
		}
		for _, p := range patterns {
			if _, exists := findings[p.feature]; exists {
				continue
			}
			if strings.Contains(text, p.needle) {
				rel, _ := filepath.Rel(dir, path)
				findings[p.feature] = CompatibilityFinding{
					Feature: p.feature,
					Status:  p.status,
					Note:    p.note,
					File:    rel,
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	resolvedCfgPath := cfgPath
	if resolvedCfgPath == "" {
		candidate := filepath.Join(dir, "kamarkat-emu.yaml")
		if _, sErr := os.Stat(candidate); sErr == nil {
			resolvedCfgPath = candidate
		}
	}
	if resolvedCfgPath != "" {
		cfg, cErr := LoadConfig(resolvedCfgPath)
		if cErr != nil {
			findings["lakehouse/config"] = CompatibilityFinding{
				Feature: "lakehouse/config",
				Status:  "unsupported",
				Note:    cErr.Error(),
				File:    resolvedCfgPath,
			}
		} else {
			if cfg.Capabilities.Observability && cfg.DeclaresTelemetry() {
				for _, f := range observabilityFidelityRows() {
					findings[f.Feature] = f
				}
				// The same cache check `kakt emu up` makes before starting.
				if _, oErr := ResolveCachedObservabilityBinaries(); oErr != nil {
					findings["observability/artifacts"] = CompatibilityFinding{Feature: "observability/artifacts", Status: "unsupported", Note: oErr.Error(), File: resolvedCfgPath}
				} else {
					findings["observability/artifacts"] = CompatibilityFinding{Feature: "observability/artifacts", Status: "supported", Note: "Pinned VictoriaMetrics and vmauth are cached and verified", File: resolvedCfgPath}
				}
			}
			if cfg.Capabilities.Analytics {
				// The same declaration check `kakt emu up` makes before starting.
				if vErr := validateAnalyticsConfig(cfg); vErr != nil {
					findings["analytics/config"] = CompatibilityFinding{Feature: "analytics/config", Status: "unsupported", Note: vErr.Error(), File: resolvedCfgPath}
				} else {
					findings["analytics/config"] = CompatibilityFinding{Feature: "analytics/config", Status: "supported", Note: "The analytics declaration is within the platform's bounds", File: resolvedCfgPath}
				}
				// The same cache check `kakt emu up` makes before starting.
				if _, aErr := ResolveCachedAnalyticsRuntime(); aErr != nil {
					findings["analytics/artifacts"] = CompatibilityFinding{Feature: "analytics/artifacts", Status: "unsupported", Note: aErr.Error(), File: resolvedCfgPath}
				} else {
					findings["analytics/artifacts"] = CompatibilityFinding{Feature: "analytics/artifacts", Status: "supported", Note: "Pinned Node, CPython, dbt, Cube and Cube Store are cached and verified", File: resolvedCfgPath}
				}
				if _, pErr := ResolveCachedPostgresDir(cfg); pErr != nil {
					findings["analytics/postgres"] = CompatibilityFinding{Feature: "analytics/postgres", Status: "unsupported", Note: pErr.Error(), File: resolvedCfgPath}
				}
			}
			if cfg.Capabilities.GitHub {
				if vErr := validateGitHubConfig(cfg); vErr != nil {
					findings["github/config"] = CompatibilityFinding{Feature: "github/config", Status: "unsupported", Note: vErr.Error(), File: resolvedCfgPath}
				} else {
					findings["github/config"] = CompatibilityFinding{Feature: "github/config", Status: "supported", Note: "Local GitHub stand-in (App, REST, GraphQL, Smart Git HTTP + branch protection hooks, Git Data, Actions runner, OCI release store, signed webhooks, and analytics provenance host trust)", File: resolvedCfgPath}
				}
			}
			if cfg.Capabilities.Gitea {
				f := CompatibilityFinding{Feature: "gitea/artifacts", Status: "supported", Note: "Supervised Gitea " + PinnedGiteaVersion + " (SQLite, HTTPS, no Actions runner)", File: resolvedCfgPath}
				if _, gErr := ResolveCachedGitea(cfg.Gitea); gErr != nil {
					f.Status, f.Note = "unsupported", gErr.Error()
				}
				findings["gitea/artifacts"] = f
			}
			if cfg.Capabilities.S3 && !cfg.Capabilities.Kagent {
				if _, ok := ResolveCachedVersityGW(cfg.S3); !ok {
					findings["s3/artifacts"] = CompatibilityFinding{Feature: "s3/artifacts", Status: "unsupported", Note: "versitygw v1.11.0 not cached (run `kakt emu fetch s3`)", File: resolvedCfgPath}
				} else {
					findings["s3/artifacts"] = CompatibilityFinding{Feature: "s3/artifacts", Status: "supported", Note: "Supervised versitygw v1.11.0 (POSIX + presigned URLs)", File: resolvedCfgPath}
				}
			}
			if cfg.Capabilities.Kagent {
				if _, kErr := ResolveCachedKagentPaths(cfg.Kagent, cfg.S3); kErr != nil {
					findings["kagent/artifacts"] = CompatibilityFinding{Feature: "kagent/artifacts", Status: "unsupported", Note: kErr.Error(), File: resolvedCfgPath}
				} else {
					findings["kagent/artifacts"] = CompatibilityFinding{Feature: "kagent/artifacts", Status: "supported", Note: "Pinned kagent-controller, ate-idp-server, kagent-crds, WorkerPool CRD, versitygw v1.11.0, and Actor cluster-contract shim verified", File: resolvedCfgPath}
				}
				if _, pErr := ResolveCachedPostgresDir(cfg); pErr != nil {
					findings["kagent/postgres"] = CompatibilityFinding{Feature: "kagent/postgres", Status: "unsupported", Note: pErr.Error(), File: resolvedCfgPath}
				}
			}
		}
		if cErr == nil && cfg.Capabilities.Lakehouse {
			lakehouseDetected = true
			for _, f := range lakehouseFidelityRows() {
				findings[f.Feature] = f
			}
			rep := CheckLakehousePrerequisites(ctx, cfg)
			for _, d := range rep.Diagnostics {
				findings[d.Feature] = d
			}
		}
	} else if lakehouseDetected {
		for _, f := range lakehouseFidelityRows() {
			findings[f.Feature] = f
		}
	}

	out := make([]CompatibilityFinding, 0, len(findings))
	for _, f := range findings {
		out = append(out, f)
	}
	return out, nil
}

func lakehouseFidelityRows() []CompatibilityFinding {
	return []CompatibilityFinding{
		{Feature: "ADR-118 §1 Network privacy", Status: "partial", Note: "Loopback listeners and HTTP egress proxy enforced; PostgreSQL and S3 traffic bypass the proxy"},
		{Feature: "ADR-118 §2 Fixed resources & namespace layout", Status: "supported", Note: "Project, Warehouse, _raw, tenants, static catalog, and OPA mapping seeded and reconciled"},
		{Feature: "ADR-118 §3 Lakehouse reconciliation", Status: "supported", Note: "envtest coordination.k8s.io/v1 Lease-locked idempotent reconciler repairs drift and redacts credentials"},
		{Feature: "ADR-118 §5 Projection & logical replication", Status: "supported", Note: "Real PG 18 Publication/Subscription with column allowlists, no TRUNCATE, and OLake slot"},
		{Feature: "ADR-118 §6 Impersonation & OPA policies", Status: "supported", Note: "Real Trino oidc~<sub> impersonation rules, Lakekeeper OPA bridge v0.15.1, SECURITY INVOKER views, and executor operation policy"},
		{Feature: "ADR-118 §7 Query limits & resource groups", Status: "supported", Note: "Real Trino resource groups disallowing caller session/group overrides"},
		{Feature: "ADR-118 §8 OpenLineage & query events", Status: "partial", Note: "OpenLineage logged to supervisor console (Loki delivery partial); query events use built-in HTTP listener to query-events.jsonl"},
		{Feature: "ADR-118 §9 Capacity", Status: "partial", Note: "JVM memory capped (-Xmx); production capacity not benchmarked"},
		{Feature: "ADR-118 §11.13 CNPG backup/restore", Status: "unsupported", Note: "CNPG backup and restore is out of scope for emulator"},
	}
}

func observabilityFidelityRows() []CompatibilityFinding {
	return []CompatibilityFinding{
		{Feature: "ADR-078 add.12 §3 Trusted OTLP identity", Status: "supported", Note: "One OTLP/HTTP receiver per declaring workload; its address is the identity. Platform-owned labels are overwritten and resource attributes dropped. Metrics only"},
		{Feature: "ADR-078 add.12 §3 Stored names", Status: "partial", Note: "VictoriaMetrics' own OTLP ingestion with Prometheus naming; the cluster translates through Alloy. Measure stored names on a cluster before relying on them"},
		{Feature: "ADR-078 add.12 §4 Application query route", Status: "supported", Note: "Pinned vmauth: bearer token, read paths only, namespace as a mandatory extra_label"},
		{Feature: "ADR-078 add.12 §4 Network admission", Status: "partial", Note: "Only declaring workloads receive the address and token; app processes are not network-isolated from loopback"},
		{Feature: "ADR-078 add.12 §6 Grouped dashboards", Status: "unsupported", Note: "No Grafana in the emulator"},
		{Feature: "ADR-078 add.12 §7 Published settings", Status: "partial", Note: "Delivered as the workload's variables; no <app>-observability ConfigMap"},
	}
}
