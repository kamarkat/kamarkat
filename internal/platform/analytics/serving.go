package analytics

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/kamarkat/kamarkat/internal/platform/artefacttrust"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// WatermarkMember is the dimension the platform adds to every served cube. It is
// read from the build record in the same statement as the data (ADR-123 §6).
const WatermarkMember = "watermark"

// MaterialiseCubeModels returns the admitted Cube files as Cube serves them:
// every cube gains the platform's `watermark` dimension. Nothing else changes.
func MaterialiseCubeModels(a Artefact) (map[string][]byte, error) {
	out := map[string][]byte{}
	for _, e := range a.Manifest.Models {
		var doc yaml.Node
		if err := yaml.Unmarshal(a.Files[e.File], &doc); err != nil {
			return nil, fmt.Errorf("contract violation: %s: %w", e.File, err)
		}
		cubes := mapValue(doc.Content[0], "cubes")
		if cubes == nil || cubes.Kind != yaml.SequenceNode {
			return nil, fmt.Errorf("contract violation: %s has no cubes list", e.File)
		}
		for _, c := range cubes.Content {
			// Cached results turn over when a build swaps in, and only then: the
			// refresh key is the serving build's watermark.
			c.Content = append(c.Content, str(RefreshKeyMember), &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
				str("sql"), str("SELECT watermark::text FROM " + SchemaReference + "." + BuildTable),
				str("every"), str("1 second"),
			}})
			dims := mapValue(c, "dimensions")
			if dims == nil {
				return nil, fmt.Errorf("contract violation: a cube in %s has no dimensions", e.File)
			}
			dims.Content = append(dims.Content, &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
				str("name"), str(WatermarkMember),
				str("type"), str("string"),
				str("sql"), str("(SELECT watermark::text FROM " + SchemaReference + "." + BuildTable + ")"),
				str("description"), str("The ingestion watermark of the build this result read (ADR-123 §6)."),
			}})
		}
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&doc); err != nil {
			return nil, err
		}
		out[filepath.Base(e.File)] = buf.Bytes()
	}
	return out, nil
}

func mapValue(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func str(v string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: v} }

// Registry is the per-cluster serving registry the platform's Cube configuration
// reads (ADR-123 §7). The analytics controller is its only writer.
type Registry struct {
	// ModelsRoot holds <app>/<digest hex>/ directories of materialised models.
	ModelsRoot string `json:"modelsRoot"`
	// Audience is the projected token audience Cube admits.
	Audience string `json:"audience"`
	// Issuer is the cluster's service-account token issuer.
	Issuer string `json:"issuer"`
	// JWKSFile holds the issuer's signing keys, refreshed by the controller.
	JWKSFile string `json:"jwksFile"`
	// StatusTokenFile authorises the controller's own /meta compile probe.
	StatusTokenFile string                 `json:"statusTokenFile"`
	Apps            map[string]RegistryApp `json:"apps"`
}

// RegistryApp is one application's entry.
type RegistryApp struct {
	Namespace string `json:"namespace"`
	// Workloads maps an admitted ServiceAccount to the model sets it may query
	// (empty means all of the application's).
	Workloads map[string][]string `json:"workloads"`
	DB        RegistryDB          `json:"db"`
	Limits    Limits              `json:"limits"`
	// Digests maps a Ready model set's digest to its serving schema. Only these
	// are served to calling workloads.
	Digests map[string]string `json:"digests"`
	// Pending maps a published digest awaiting its compile probe to its schema.
	// Only the controller's status credential reaches it, on /meta.
	Pending map[string]string `json:"pending"`
}

// RegistryDB is the application's Cube role connection; the password is a file.
type RegistryDB struct {
	Host         string `json:"host"`
	Port         int    `json:"port"`
	Database     string `json:"database"`
	User         string `json:"user"`
	PasswordFile string `json:"passwordFile"`
	SSLMode      string `json:"sslMode"`
}

// WriteModels writes an app's materialised models for one digest, atomically.
func (r Registry) WriteModels(app, digest string, files map[string][]byte) error {
	h, err := artefacttrust.DigestHex(digest)
	if err != nil {
		return err
	}
	dir := filepath.Join(r.ModelsRoot, app, h)
	tmp := dir + ".tmp"
	_ = os.RemoveAll(tmp)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return err
	}
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if strings.ContainsAny(n, "/\\") {
			return fmt.Errorf("model file name %q is not a base name", n)
		}
		if err := os.WriteFile(filepath.Join(tmp, n), files[n], 0o644); err != nil {
			return err
		}
	}
	_ = os.RemoveAll(dir)
	return os.Rename(tmp, dir)
}

// RemoveModels removes an app's models for one digest.
func (r Registry) RemoveModels(app, digest string) error {
	h, err := artefacttrust.DigestHex(digest)
	if err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join(r.ModelsRoot, app, h))
}

// Save writes the registry atomically (0600: it names credential files).
func (r Registry) Save(path string) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
