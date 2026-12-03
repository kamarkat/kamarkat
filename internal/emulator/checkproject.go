package emulator

import (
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
		{"CiliumNetworkPolicy", "cilium.io/CiliumNetworkPolicy", "partial", "Enforced via userspace HTTP/CONNECT proxy (toFQDNs, :3000 deny, :3009 allow); raw non-HTTP L4 sockets not intercepted"},
		{"zero-ops-auth", "identity/OIDC (zero-ops-auth)", "supported", "Real RS256 JWKS + JWT minting & verification"},
		{"sandboxed", "RuntimeClass: sandboxed (gVisor)", "partial", "Agent Sandbox Mode runs child OS processes without gVisor kernel isolation"},
		{"capabilities.credits", "capability: credits (Formance)", "supported", "Non-overdraft Formance ledger contract + AgentGateway CEL force guard"},
		{"capabilities.billing", "capability: billing (Lago)", "partial", "Lago customer API contract emulated; PDF Gotenberg rendering returns 501"},
		{"openfga", "authorization: OpenFGA", "supported", "In-process OpenFGA 1.14 engine (capabilities.openfga: true) with memory store, preshared key & snapshot/restore"},
		{"agent-vault", "secret-delivery: agent-vault", "supported", "agent-vault /v1/* endpoints & CA distribution supported"},
		{"workspacePersistence", "storage: workspace-sync + S3", "supported", "In-memory S3 + workspace-sync HTTP endpoints (/checkpoint, /flush, /restore)"},
	}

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

	out := make([]CompatibilityFinding, 0, len(findings))
	for _, f := range findings {
		out = append(out, f)
	}
	return out, nil
}
