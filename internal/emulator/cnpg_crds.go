package emulator

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	"github.com/kamarkat/kamarkat/internal/platform/embedded"
)

const cnpgReplicationCRDsPath = "manifests/spoke/spoke-catalog/infra/cloudnative-pg/replication-crds.yaml"
const cnpgFullCRDPath = "manifests/spoke/spoke-catalog/infra/cloudnative-pg/crd.yaml"

// LoadCNPGReplicationCRDs loads only publications.postgresql.cnpg.io and
// subscriptions.postgresql.cnpg.io generated from the pinned CNPG 1.30.1 bundle.
func LoadCNPGReplicationCRDs() ([]*apiextensionsv1.CustomResourceDefinition, error) {
	raw, err := embedded.FS.ReadFile(cnpgReplicationCRDsPath)
	if err != nil {
		// In `go test` outside `make embed`, fall back to extracting the exact two
		// documents from the repository's pinned CNPG 1.30.1 CRD bundle on disk.
		raw, err = extractCNPGCRDsFromWorkingTree()
		if err != nil {
			return nil, fmt.Errorf("loading CNPG replication CRDs (%s): %w", cnpgReplicationCRDsPath, err)
		}
	}

	var out []*apiextensionsv1.CustomResourceDefinition
	for _, doc := range bytes.Split(raw, []byte("\n---")) {
		trimmed := bytes.TrimSpace(doc)
		if len(trimmed) == 0 {
			continue
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(trimmed, &crd); err != nil {
			return nil, fmt.Errorf("parsing CNPG replication CRD: %w", err)
		}
		if crd.Name != "" {
			out = append(out, &crd)
		}
	}
	if len(out) != 2 {
		return nil, fmt.Errorf("expected 2 CNPG replication CRDs (Publication, Subscription), got %d", len(out))
	}
	return out, nil
}

func extractCNPGCRDsFromWorkingTree() ([]byte, error) {
	cur, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	var srcBytes []byte
	for {
		candidate := filepath.Join(cur, cnpgFullCRDPath)
		if b, rErr := os.ReadFile(candidate); rErr == nil {
			srcBytes = b
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil, fmt.Errorf("could not locate %s from working tree", cnpgFullCRDPath)
		}
		cur = parent
	}
	var buf bytes.Buffer
	for _, doc := range strings.Split(string(srcBytes), "\n---") {
		if strings.Contains(doc, "name: publications.postgresql.cnpg.io") ||
			strings.Contains(doc, "name: subscriptions.postgresql.cnpg.io") {
			if buf.Len() > 0 {
				buf.WriteString("\n---\n")
			}
			buf.WriteString(strings.TrimSpace(doc))
		}
	}
	if buf.Len() == 0 {
		return nil, fmt.Errorf("CNPG replication CRDs not found in %s", cnpgFullCRDPath)
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}
