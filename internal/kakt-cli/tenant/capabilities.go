package tenant

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// SelectableCapabilities lists platform capabilities declared under
// registry/clusters/<mgmt>/values.yaml `capabilities:`.
var SelectableCapabilities = []string{
	"observability",
	"support",
	"credits",
	"billing",
	"platformMcp",
	"grafanaMcp",
}

// CapabilitiesOptions configures reading or updating a box's management-cluster
// selectable capabilities.
type CapabilitiesOptions struct {
	GitopsDir     string
	Cluster       string
	Enable        []string
	Disable       []string
	MachineryOnly bool
	DryRun        bool
	NoPush        bool
}

// CapabilityState captures the before/after boolean state of one capability.
type CapabilityState struct {
	Name    string
	Before  bool
	After   bool
	Present bool
}

// CapabilitiesResult summarizes a capabilities inspection or update.
type CapabilitiesResult struct {
	Cluster     string
	ValuesFile  string
	States      []CapabilityState
	Changed     bool
	Committed   bool
	Pushed      bool
	MachineryOK bool
}

// ManageCapabilities reads and optionally updates selectable platform
// capabilities in the management cluster's registry values.yaml, committing and
// pushing the change so Argo CD prunes or reconciles the capability apps.
func ManageCapabilities(opts CapabilitiesOptions) (*CapabilitiesResult, error) {
	gitopsDir := strings.TrimSpace(opts.GitopsDir)
	if gitopsDir == "" {
		gitopsDir = "."
	}
	absGitops, err := filepath.Abs(gitopsDir)
	if err != nil {
		return nil, fmt.Errorf("resolve gitops-dir %q: %w", gitopsDir, err)
	}

	if opts.MachineryOnly && (len(opts.Enable) > 0 || len(opts.Disable) > 0) {
		return nil, fmt.Errorf("--machinery-only cannot be combined with --enable or --disable")
	}

	desired, err := parseCapabilityMutations(opts.Enable, opts.Disable)
	if err != nil {
		return nil, err
	}

	box, err := DiscoverBox(absGitops)
	if err != nil {
		return nil, err
	}
	cluster, err := selectManagementCluster(box, opts.Cluster)
	if err != nil {
		return nil, err
	}

	relValues := filepath.Join(RegistryDir, "clusters", cluster, "values.yaml")
	absValues := filepath.Join(absGitops, relValues)
	raw, err := os.ReadFile(absValues)
	if err != nil {
		return nil, fmt.Errorf("read management cluster values %s: %w", relValues, err)
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", relValues, err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("%s is not a YAML mapping", relValues)
	}
	root := doc.Content[0]

	capsNode := findMapValue(root, "capabilities")
	if opts.MachineryOnly {
		for _, capName := range []string{"observability", "support", "credits", "billing"} {
			desired[capName] = false
		}
		for _, optionalCap := range []string{"platformMcp", "grafanaMcp"} {
			if capsNode != nil && findMapValue(capsNode, optionalCap) != nil {
				desired[optionalCap] = false
			}
		}
	}

	before := readCapabilitiesState(capsNode)
	after := make(map[string]bool, len(before))
	for k, v := range before {
		after[k] = v
	}
	for k, v := range desired {
		after[k] = v
	}

	if after["grafanaMcp"] && (!after["observability"] || !after["platformMcp"]) {
		return nil, fmt.Errorf("grafanaMcp requires both observability and platformMcp to be enabled")
	}

	var states []CapabilityState
	anyUpdated := false
	for _, capName := range SelectableCapabilities {
		present := capsNode != nil && findMapValue(capsNode, capName) != nil
		st := CapabilityState{
			Name:    capName,
			Before:  before[capName],
			After:   after[capName],
			Present: present,
		}
		if _, targeted := desired[capName]; targeted && st.Before != st.After {
			anyUpdated = true
		}
		states = append(states, st)
	}

	res := &CapabilitiesResult{
		Cluster:     cluster,
		ValuesFile:  relValues,
		States:      states,
		MachineryOK: !after["observability"] && !after["support"] && !after["credits"] && !after["billing"] && !after["platformMcp"] && !after["grafanaMcp"],
	}

	if len(desired) == 0 || !anyUpdated {
		return res, nil
	}
	res.Changed = true
	if opts.DryRun {
		return res, nil
	}

	if capsNode == nil {
		capsNode = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "capabilities"},
			capsNode,
		)
	}
	for _, capName := range SelectableCapabilities {
		val, ok := desired[capName]
		if !ok || (before[capName] == val && findMapValue(capsNode, capName) == nil) {
			continue
		}
		capMap := ensureMapChild(capsNode, capName)
		setMapBoolValue(capMap, "enabled", val)
	}

	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode %s: %w", relValues, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("flush %s: %w", relValues, err)
	}
	if err := os.WriteFile(absValues, out.Bytes(), 0o644); err != nil {
		return nil, fmt.Errorf("write %s: %w", relValues, err)
	}

	if err := commitCapabilitiesChange(absGitops, relValues, cluster, opts); err != nil {
		return res, err
	}
	res.Committed = true
	if opts.NoPush {
		return res, nil
	}
	if err := pushCapabilitiesChange(absGitops); err != nil {
		return res, err
	}
	res.Pushed = true
	return res, nil
}

func selectManagementCluster(box Box, requested string) (string, error) {
	req := strings.TrimSpace(requested)
	if len(box.Management) == 0 {
		return "", fmt.Errorf("box %q declares no management cluster under %s", box.ID, filepath.Join(RegistryDir, "clusters"))
	}
	if req != "" {
		if slices.Contains(box.Management, req) {
			return req, nil
		}
		return "", fmt.Errorf("cluster %q is not a management cluster in box %q (available: %s)",
			req, box.ID, strings.Join(box.Management, ", "))
	}
	if len(box.Management) == 1 {
		return box.Management[0], nil
	}
	if box.Decl.ManagementCluster != "" && slices.Contains(box.Management, box.Decl.ManagementCluster) {
		return box.Decl.ManagementCluster, nil
	}
	return "", fmt.Errorf("multiple management clusters exist (%s); specify --cluster", strings.Join(box.Management, ", "))
}

func parseCapabilityMutations(enable, disable []string) (map[string]bool, error) {
	out := make(map[string]bool)
	for _, raw := range enable {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !slices.Contains(SelectableCapabilities, name) {
			return nil, fmt.Errorf("unknown capability %q (valid: %s)", name, strings.Join(SelectableCapabilities, ", "))
		}
		out[name] = true
	}
	for _, raw := range disable {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !slices.Contains(SelectableCapabilities, name) {
			return nil, fmt.Errorf("unknown capability %q (valid: %s)", name, strings.Join(SelectableCapabilities, ", "))
		}
		if prev, exists := out[name]; exists && prev {
			return nil, fmt.Errorf("capability %q cannot be both enabled and disabled", name)
		}
		out[name] = false
	}
	return out, nil
}

// readCapabilitiesState resolves effective states matching
// manifests/argocd/environment-manager/values.yaml defaults.
func readCapabilitiesState(capsNode *yaml.Node) map[string]bool {
	state := map[string]bool{
		"observability": true,
		"support":       true,
		"credits":       false,
		"billing":       false,
		"platformMcp":   false,
		"grafanaMcp":    false,
	}
	if capsNode == nil || capsNode.Kind != yaml.MappingNode {
		return state
	}
	for _, capName := range SelectableCapabilities {
		sub := findMapValue(capsNode, capName)
		if sub == nil || sub.Kind != yaml.MappingNode {
			continue
		}
		enabledNode := findMapValue(sub, "enabled")
		if enabledNode == nil || enabledNode.Kind != yaml.ScalarNode {
			continue
		}
		var b bool
		if err := enabledNode.Decode(&b); err == nil {
			state[capName] = b
		}
	}
	return state
}

func findMapValue(m *yaml.Node, key string) *yaml.Node {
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

func ensureMapChild(m *yaml.Node, key string) *yaml.Node {
	if existing := findMapValue(m, key); existing != nil && existing.Kind == yaml.MappingNode {
		return existing
	}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		child,
	)
	return child
}

func setMapBoolValue(m *yaml.Node, key string, val bool) {
	strVal := "false"
	if val {
		strVal = "true"
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			m.Content[i+1].Kind = yaml.ScalarNode
			m.Content[i+1].Tag = "!!bool"
			m.Content[i+1].Value = strVal
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strVal},
	)
}

func commitCapabilitiesChange(gitopsDir, relValues, cluster string, opts CapabilitiesOptions) error {
	if out, err := exec.Command("git", "-C", gitopsDir, "add", "--", relValues).CombinedOutput(); err != nil {
		return fmt.Errorf("git add %s: %w\n%s", relValues, err, strings.TrimSpace(string(out)))
	}
	stagedOut, err := exec.Command("git", "-C", gitopsDir, "diff", "--cached", "--name-only").Output()
	if err != nil {
		return fmt.Errorf("check staged files: %w", err)
	}
	for _, f := range strings.Fields(string(stagedOut)) {
		if strings.HasPrefix(f, stateDir+"/") || f == stateDir {
			return fmt.Errorf("refusing to commit %s: local bootstrap state must stay untracked", f)
		}
	}
	msg := fmt.Sprintf("chore(tenant): update platform capabilities on %s", cluster)
	if opts.MachineryOnly {
		msg = fmt.Sprintf("chore(tenant): disable selectable capabilities (machinery-only) on %s", cluster)
	}
	if out, err := exec.Command("git", "-C", gitopsDir, "commit", "-q", "-m", msg).CombinedOutput(); err != nil {
		return fmt.Errorf("git commit capabilities: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func pushCapabilitiesChange(gitopsDir string) error {
	if out, err := exec.Command("git", "-C", gitopsDir, "-c", "rebase.autoStash=true", "pull", "--rebase", "-q").CombinedOutput(); err != nil {
		return fmt.Errorf("git pull --rebase in %s (committed locally): %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("git", "-C", gitopsDir, "push", "-q").CombinedOutput(); err != nil {
		return fmt.Errorf("git push in %s (committed locally): %w\n%s", gitopsDir, err, strings.TrimSpace(string(out)))
	}
	return nil
}
