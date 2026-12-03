// Package operatorcrds exposes the embedded CRD YAML manifests for
// EphemeralJob and PreviewAccess so kakt emu can install them into envtest
// without requiring a source checkout.
package operatorcrds

import "embed"

// CRDs holds the generated CRD YAML files under config/crd/bases/.
//
//go:embed config/crd/bases/*.yaml
var CRDs embed.FS
