// Package policies embeds the shared Lakekeeper OPA bridge policies and the
// ADR-118 §6 platform enforcement policy consumed by both managed-cluster OPA
// deployments and kakt emu.
package policies

import (
	"embed"
	"fmt"
	"io/fs"
	"strings"
)

// FS holds all shared Rego policies: opa-bridge/{lakekeeper,trino,configuration.rego} and platform.rego.
//
//go:embed opa-bridge/configuration.rego opa-bridge/lakekeeper/*.rego opa-bridge/trino/*.rego platform.rego
var FS embed.FS

// LoadRuntimeModules returns the shared OPA bridge and platform Rego modules
// (excluding configuration.rego, which callers render per environment).
func LoadRuntimeModules() (map[string]string, error) {
	modules := map[string]string{}
	err := fs.WalkDir(FS, ".", func(p string, d fs.DirEntry, wErr error) error {
		if wErr != nil || d.IsDir() || !strings.HasSuffix(p, ".rego") {
			return wErr
		}
		if p == "opa-bridge/configuration.rego" || strings.HasSuffix(p, "_test.rego") {
			return nil
		}
		b, rErr := FS.ReadFile(p)
		if rErr != nil {
			return rErr
		}
		modules["lakehouse/"+p] = string(b)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("loading embedded lakehouse OPA policies: %w", err)
	}
	return modules, nil
}
