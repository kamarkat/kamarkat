package analytics

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"path"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// The artefact's media types and layout (ADR-123 §4): an OCI image with one
// uncompressed tar layer holding analytics.json, dbt/ (one dbt project), cube/
// (YAML Cube models) and, optionally, app/ (the application's own files, which
// the platform carries inside the digest and never reads). Uncompressed so an
// independent builder can reproduce the digest byte for byte (PackLayer).
const (
	ArtefactConfigMediaType = "application/vnd.kamarkat.analytics.config.v1+json"
	ArtefactLayerMediaType  = "application/vnd.kamarkat.analytics.layer.v1.tar"
	ManifestFile            = "analytics.json"
	DBTDir                  = "dbt/"
	CubeDir                 = "cube/"
	AppDir                  = "app/"
	// MaxPathBytes bounds an entry's path to the tar name field, so no
	// implementation-specific long-name extension is ever needed.
	MaxPathBytes = 100
	MaxFileBytes = 8 << 20
	MaxLayerData = 64 << 20
)

// ArtefactManifest is analytics.json.
type ArtefactManifest struct {
	SchemaVersion int `json:"schemaVersion"`
	DBTProject    struct {
		Digest string `json:"digest"`
	} `json:"dbtProject"`
	Models []ModelEntry `json:"models"`
}

// ModelEntry names one Cube model file and its digest.
type ModelEntry struct {
	ID     string `json:"id"`
	File   string `json:"file"`
	Digest string `json:"digest"`
}

// modelIDRE is the shape of a model id in analytics.json.
var modelIDRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Artefact is an admitted artefact's files, by path.
type Artefact struct {
	Manifest ArtefactManifest
	Files    map[string][]byte
}

// ReadLayer reads the artefact layer's files, refusing anything outside the
// layout, links, absolute or escaping paths, and oversize content.
func ReadLayer(r io.Reader) (map[string][]byte, error) {
	tr := tar.NewReader(r)
	files := map[string][]byte{}
	var total int64
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("contract violation: layer is not a tar archive: %w", err)
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if h.Typeflag == tar.TypeDir {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("contract violation: %q is not a regular file (links are refused)", h.Name)
		}
		if strings.HasPrefix(name, "/") || strings.HasPrefix(name, "..") {
			return nil, fmt.Errorf("contract violation: path %q escapes the artefact", h.Name)
		}
		if !inLayout(name) {
			return nil, fmt.Errorf("contract violation: %q is outside %s, %s, %s and %s", name, ManifestFile, DBTDir, CubeDir, AppDir)
		}
		if len(name) > MaxPathBytes {
			return nil, fmt.Errorf("contract violation: path %q is longer than %d bytes", name, MaxPathBytes)
		}
		total += h.Size
		if h.Size > MaxFileBytes || total > MaxLayerData {
			return nil, fmt.Errorf("contract violation: artefact exceeds the size limit at %q", name)
		}
		b, err := io.ReadAll(io.LimitReader(tr, h.Size))
		if err != nil {
			return nil, err
		}
		files[name] = b
	}
	return files, nil
}

// inLayout reports whether an artefact path is one the layout allows.
func inLayout(name string) bool {
	return name == ManifestFile || strings.HasPrefix(name, DBTDir) || strings.HasPrefix(name, CubeDir) || strings.HasPrefix(name, AppDir)
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// DBTProjectDigest is sha256 over the sorted "path NUL sha256 NL" lines of
// every file under dbt/.
func DBTProjectDigest(files map[string][]byte) string {
	var paths []string
	for p := range files {
		if strings.HasPrefix(p, "dbt/") {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		fmt.Fprintf(h, "%s\x00%s\n", p, sha(files[p]))
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

// Admit checks an artefact's contents against ADR-123 §4 and §4a(3). Every
// failure is named; nothing partial is admitted.
func Admit(files map[string][]byte) (Artefact, error) {
	raw, ok := files[ManifestFile]
	if !ok {
		return Artefact{}, fmt.Errorf("contract violation: %s is missing", ManifestFile)
	}
	var m ArtefactManifest
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Artefact{}, fmt.Errorf("contract violation: %s: %w", ManifestFile, err)
	}
	if m.SchemaVersion != 1 {
		return Artefact{}, fmt.Errorf("contract violation: %s schemaVersion %d is not 1", ManifestFile, m.SchemaVersion)
	}
	if len(m.Models) == 0 {
		return Artefact{}, fmt.Errorf("contract violation: %s declares no models", ManifestFile)
	}
	if got := DBTProjectDigest(files); m.DBTProject.Digest != got {
		return Artefact{}, fmt.Errorf("contract violation: dbt project digest is %s, the manifest says %s", got, m.DBTProject.Digest)
	}
	if _, ok := files["dbt/dbt_project.yml"]; !ok {
		return Artefact{}, fmt.Errorf("contract violation: dbt/dbt_project.yml is missing")
	}
	if err := admitDBT(files); err != nil {
		return Artefact{}, err
	}
	listed := map[string]bool{}
	ids := map[string]bool{}
	for _, e := range m.Models {
		if !modelIDRE.MatchString(e.ID) {
			return Artefact{}, fmt.Errorf("contract violation: model id %q is not a lowercase identifier", e.ID)
		}
		if ids[e.ID] {
			return Artefact{}, fmt.Errorf("contract violation: model id %q is declared twice", e.ID)
		}
		ids[e.ID] = true
		b, ok := files[e.File]
		if !ok || !strings.HasPrefix(e.File, "cube/") {
			return Artefact{}, fmt.Errorf("contract violation: model %s names %q, which is not a file under cube/", e.ID, e.File)
		}
		if got := sha(b); got != e.Digest {
			return Artefact{}, fmt.Errorf("contract violation: model %s digest is %s, the manifest says %s", e.ID, got, e.Digest)
		}
		listed[e.File] = true
	}
	for p, b := range files {
		if !strings.HasPrefix(p, "cube/") {
			continue
		}
		ext := path.Ext(p)
		if ext != ".yml" && ext != ".yaml" {
			return Artefact{}, fmt.Errorf("admission: %s is refused: Cube models must be YAML (JavaScript models run in Cube's process)", p)
		}
		if !listed[p] {
			return Artefact{}, fmt.Errorf("contract violation: %s is not listed in %s", p, ManifestFile)
		}
		if err := admitCubeYAML(p, b); err != nil {
			return Artefact{}, err
		}
	}
	return Artefact{Manifest: m, Files: files}, nil
}

func admitDBT(files map[string][]byte) error {
	hasPackages := false
	vendored := false
	for p := range files {
		switch {
		case strings.HasPrefix(p, "dbt/models/") && strings.HasSuffix(p, ".py"):
			return fmt.Errorf("admission: %s is refused: Python dbt models are not allowed", p)
		case p == "dbt/profiles.yml":
			return fmt.Errorf("admission: dbt/profiles.yml is refused: the platform supplies the connection")
		case p == "dbt/packages.yml" || p == "dbt/dependencies.yml":
			hasPackages = true
		case strings.HasPrefix(p, "dbt/dbt_packages/"):
			vendored = true
		}
	}
	if hasPackages && (!vendored || files["dbt/package-lock.yml"] == nil) {
		return fmt.Errorf("admission: dbt packages must be vendored in dbt/dbt_packages/ with dbt/package-lock.yml: builds have no network")
	}
	return nil
}

// SchemaReference is the one compile-context reference a model may make: the
// serving schema of its own model set, fixed per (application, digest), which is
// exactly what the compiled model is keyed by (contextToAppId).
const SchemaReference = "{COMPILE_CONTEXT.security_context.schema}"

var contextRefRE = regexp.MustCompile(`COMPILE_CONTEXT[A-Za-z0-9_.\[\]'"]*`)

// admitContextReferences refuses Jinja (rendered with a context the platform
// doesn't control) and any compile-context reference except the schema: the
// scope is per request and must never reach a model compiled once per digest.
func admitContextReferences(p, content string) error {
	if strings.Contains(content, "{{") || strings.Contains(content, "{%") {
		return fmt.Errorf("admission: %s uses Jinja templating, which is refused", p)
	}
	if strings.Contains(content, "SECURITY_CONTEXT") || strings.Contains(content, "securityContext") {
		return fmt.Errorf("admission: %s reads the security context; models may reference only %s", p, SchemaReference)
	}
	for _, m := range contextRefRE.FindAllString(content, -1) {
		if m != "COMPILE_CONTEXT.security_context.schema" {
			return fmt.Errorf("admission: %s references %s; models may reference only %s", p, m, SchemaReference)
		}
	}
	return nil
}

// admitCubeYAML requires every cube to expose a `scope` dimension (§7a), refuses
// views (no scope contract for them yet), and refuses any model that reads the
// caller's context at compile time.
func admitCubeYAML(p string, b []byte) error {
	if err := admitContextReferences(p, string(b)); err != nil {
		return err
	}
	var doc struct {
		Cubes []struct {
			Name       string `yaml:"name"`
			RefreshKey any    `yaml:"refresh_key"` // RefreshKeyMember
			Dimensions []struct {
				Name   string `yaml:"name"`
				Public *bool  `yaml:"public"`
			} `yaml:"dimensions"`
			Joins []struct {
				Name string `yaml:"name"`
				SQL  string `yaml:"sql"`
			} `yaml:"joins"`
		} `yaml:"cubes"`
		Views []any `yaml:"views"`
	}
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("contract violation: %s is not YAML: %w", p, err)
	}
	if len(doc.Views) > 0 {
		return fmt.Errorf("admission: %s declares views, which are not admitted: every served member must belong to a cube with a scope dimension", p)
	}
	if len(doc.Cubes) == 0 {
		return fmt.Errorf("contract violation: %s declares no cubes", p)
	}
	for _, c := range doc.Cubes {
		if c.RefreshKey != nil {
			return fmt.Errorf("admission: cube %s in %s declares `%s`, which the platform sets to the build", c.Name, p, RefreshKeyMember)
		}
		has := false
		for _, d := range c.Dimensions {
			if d.Name == ScopeDimension {
				has = true
				if d.Public != nil && !*d.Public {
					return fmt.Errorf("admission: cube %s in %s makes `%s` non-public; the platform filters every query on it", c.Name, p, ScopeDimension)
				}
			}
			if d.Name == WatermarkMember {
				return fmt.Errorf("admission: cube %s in %s declares `%s`, which the platform adds", c.Name, p, WatermarkMember)
			}
		}
		if !has {
			return fmt.Errorf("admission: cube %s in %s has no `%s` dimension", c.Name, p, ScopeDimension)
		}
		for _, j := range c.Joins {
			if err := admitJoin(j.Name, j.SQL); err != nil {
				return fmt.Errorf("admission: cube %s in %s, join %s: %w", c.Name, p, j.Name, err)
			}
		}
	}
	return nil
}

// admitJoin requires every join to equate the two cubes' scopes, ANDed with the
// rest of its condition in parentheses:
//
//	{CUBE}.scope = {<joined cube>}.scope AND (<condition>)
//
// The platform filters each cube a query names to the caller's scope; this
// keeps a cube a join passes through, but the query doesn't name, in the same
// scope too.
func admitJoin(name, sql string) error {
	prefix := fmt.Sprintf("{CUBE}.%s = {%s}.%s AND (", ScopeDimension, name, ScopeDimension)
	s := strings.TrimSpace(sql)
	if !strings.HasPrefix(s, prefix) || !strings.HasSuffix(s, ")") {
		return fmt.Errorf("its sql must be `%s<condition>)`", prefix)
	}
	depth := 0
	for i, c := range s[len(prefix)-1:] {
		switch c {
		case '(':
			depth++
		case ')':
			depth--
		}
		if depth == 0 && i != len(s)-len(prefix) {
			return fmt.Errorf("its condition must be one parenthesised group after the scope equality")
		}
	}
	if depth != 0 {
		return fmt.Errorf("its sql has unbalanced parentheses")
	}
	return nil
}
