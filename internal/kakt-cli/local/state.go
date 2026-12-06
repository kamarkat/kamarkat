package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// ProfileMinimal runs control plane + core platform without full observability.
	ProfileMinimal = "minimal"
	// ProfileFull enables observability (Loki, VictoriaMetrics, Alloy, Grafana) alongside core.
	ProfileFull = "full"
)

var validInstanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// InstancePorts holds host-mapped ports allocated for a single local parity instance
// so parallel instances never collide on localhost.
type InstancePorts struct {
	HTTP              int `json:"http"`
	HTTPS             int `json:"https"`
	NodePortStart     int `json:"nodePortStart"`
	Registry          int `json:"registry"`
	Gitea             int `json:"gitea"`
	SeaweedS3NodePort int `json:"seaweedS3NodePort"`
}

// ConfigInput captures the inputs that define an instance's desired configuration
// hash for warm-reuse validation (WP7).
type ConfigInput struct {
	BundleVersion  string `json:"bundleVersion"`
	Profile        string `json:"profile"`
	ExternalGitops bool   `json:"externalGitops"`
	GitopsDir      string `json:"gitopsDir,omitempty"`
}

// CanonicalHash returns the SHA-256 hex digest of the canonical configuration inputs.
func (c ConfigInput) CanonicalHash() string {
	b, _ := json.Marshal(c)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// InstanceState persists per-instance paths, allocated ports, and substitute
// coordinates under `~/.kamarkat/local/<name>/state.json`.
type InstanceState struct {
	Name            string            `json:"name"`
	ClusterName     string            `json:"clusterName"`
	Profile         string            `json:"profile"`
	BundleVersion   string            `json:"bundleVersion"`
	BundleRegistry  string            `json:"bundleRegistry,omitempty"`
	ChartDigests    map[string]string `json:"chartDigests,omitempty"`
	ConfigHash      string            `json:"configHash"`
	BoxID           string            `json:"boxId,omitempty"`
	MgmtClusterName string            `json:"mgmtClusterName,omitempty"`
	GitopsDir       string            `json:"gitopsDir"`
	ExternalGitops  bool              `json:"externalGitops"`
	EscrowDir       string            `json:"escrowDir"`
	KubeconfigPath  string            `json:"kubeconfigPath"`
	StorageDir      string            `json:"storageDir"`
	Ports           InstancePorts     `json:"ports"`
	GiteaHostURL    string            `json:"giteaHostUrl,omitempty"`
	GiteaClusterURL string            `json:"giteaClusterUrl,omitempty"`
	GiteaUser       string            `json:"giteaUser,omitempty"`
	GiteaPassword   string            `json:"giteaPassword,omitempty"`
	GiteaToken      string            `json:"giteaToken,omitempty"`
	S3Endpoint      string            `json:"s3Endpoint,omitempty"`
	S3AccessKey     string            `json:"s3AccessKey,omitempty"`
	S3SecretKey     string            `json:"s3SecretKey,omitempty"`
	UpdatedAt       string            `json:"updatedAt"`
}

// ValidateInstanceName verifies a safe lowercase alphanumeric-hyphen instance name.
func ValidateInstanceName(name string) error {
	if !validInstanceName.MatchString(name) || len(name) > 32 {
		return fmt.Errorf("invalid instance name %q: must match ^[a-z0-9][a-z0-9-]*$ and be <= 32 chars", name)
	}
	return nil
}

// ValidateProfile ensures profile is ProfileMinimal or ProfileFull.
func ValidateProfile(profile string) error {
	switch profile {
	case ProfileMinimal, ProfileFull:
		return nil
	default:
		return fmt.Errorf("invalid profile %q: must be %q or %q", profile, ProfileMinimal, ProfileFull)
	}
}

// KamarkatHome returns $KAMARKAT_HOME or ~/.kamarkat.
func KamarkatHome() (string, error) {
	if env := strings.TrimSpace(os.Getenv("KAMARKAT_HOME")); env != "" {
		return env, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".kamarkat"), nil
}

// InstancesRoot returns `~/.kamarkat/local`.
func InstancesRoot() (string, error) {
	h, err := KamarkatHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, "local"), nil
}

// InstanceDir returns `~/.kamarkat/local/<name>`.
func InstanceDir(name string) (string, error) {
	root, err := InstancesRoot()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name), nil
}

// ClusterName returns the kind cluster name for an instance.
func ClusterName(instanceName string) string {
	return "kamarkat-local-" + instanceName
}

// StateFilePath returns the state.json path inside an instance directory.
func StateFilePath(instanceDir string) string {
	return filepath.Join(instanceDir, "state.json")
}

// LoadState reads state.json if it exists; returns (nil, nil) if absent.
func LoadState(instanceDir string) (*InstanceState, error) {
	path := StateFilePath(instanceDir)
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read local state %s: %w", path, err)
	}
	var st InstanceState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("parse local state %s: %w", path, err)
	}
	return &st, nil
}

// SaveState persists state.json atomically with 0600 permissions.
func SaveState(instanceDir string, st *InstanceState) error {
	if err := os.MkdirAll(instanceDir, 0o700); err != nil {
		return fmt.Errorf("create instance directory: %w", err)
	}
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}
	path := StateFilePath(instanceDir)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write state %s: %w", path, err)
	}
	return os.Rename(tmp, path)
}

// ListStates returns all persisted local instance states ordered by name.
func ListStates() ([]*InstanceState, error) {
	root, err := InstancesRoot()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", root, err)
	}
	var out []*InstanceState
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		st, err := LoadState(filepath.Join(root, e.Name()))
		if err != nil || st == nil {
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// ValidateWarmReuse refuses changing immutable configuration on an existing
// instance instead of silently rebuilding or leaving drift.
func ValidateWarmReuse(existing *InstanceState, desired ConfigInput) error {
	if existing == nil || existing.ConfigHash == "" {
		return nil
	}
	if existing.ConfigHash != desired.CanonicalHash() {
		return fmt.Errorf(
			"instance %q already exists with different configuration (bundle=%q profile=%q externalGitops=%v), "+
				"requested (bundle=%q profile=%q externalGitops=%v).\n"+
				"Recreate it with:\n  kakt local reset --name %s",
			existing.Name,
			existing.BundleVersion, existing.Profile, existing.ExternalGitops,
			desired.BundleVersion, desired.Profile, desired.ExternalGitops,
			existing.Name,
		)
	}
	return nil
}

// AllocatePorts assigns non-colliding host ports for a new instance, avoiding
// any port already claimed by another persisted instance, running Docker
// containers, or currently bound listeners on localhost.
func AllocatePorts(existing []*InstanceState, preferStandardIngress bool) (InstancePorts, error) {
	used := dockerPublishedPorts()
	for _, st := range existing {
		used[st.Ports.HTTP] = true
		used[st.Ports.HTTPS] = true
		used[st.Ports.Registry] = true
		used[st.Ports.Gitea] = true
		if st.Ports.NodePortStart > 0 {
			for p := st.Ports.NodePortStart; p < st.Ports.NodePortStart+NodePortCount; p++ {
				used[p] = true
			}
		}
	}

	var p InstancePorts
	if preferStandardIngress && !used[80] && !used[443] && portFree(80) && portFree(443) {
		p.HTTP = 80
		p.HTTPS = 443
	} else {
		var err error
		p.HTTP, err = pickFreePort(18080, 18999, 1, used)
		if err != nil {
			return p, fmt.Errorf("allocate HTTP port: %w", err)
		}
		used[p.HTTP] = true
		p.HTTPS, err = pickFreePort(18443, 19443, 1, used)
		if err != nil {
			return p, fmt.Errorf("allocate HTTPS port: %w", err)
		}
		used[p.HTTPS] = true
	}

	var err error
	p.Registry, err = pickFreePort(15000, 15999, 1, used)
	if err != nil {
		return p, fmt.Errorf("allocate registry port: %w", err)
	}
	used[p.Registry] = true

	p.Gitea, err = pickFreePort(13000, 13999, 1, used)
	if err != nil {
		return p, fmt.Errorf("allocate Gitea port: %w", err)
	}
	used[p.Gitea] = true

	p.NodePortStart, err = pickFreeRange(30000, 32700, NodePortCount, used)
	if err != nil {
		return p, fmt.Errorf("allocate NodePort range: %w", err)
	}
	for port := p.NodePortStart; port < p.NodePortStart+NodePortCount; port++ {
		used[port] = true
	}
	p.SeaweedS3NodePort = p.NodePortStart
	return p, nil
}

func pickFreePort(start, end, step int, used map[int]bool) (int, error) {
	for port := start; port <= end; port += step {
		if !used[port] && portFree(port) {
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free port in [%d,%d]", start, end)
}

func pickFreeRange(start, end, width int, used map[int]bool) (int, error) {
	for base := start; base+width-1 <= end; base += width {
		ok := true
		for p := base; p < base+width; p++ {
			if used[p] || !portFree(p) {
				ok = false
				break
			}
		}
		if ok {
			return base, nil
		}
	}
	return 0, fmt.Errorf("no free %d-port block in [%d,%d]", width, start, end)
}

var dockerPortRe = regexp.MustCompile(`:(\d+)(?:-(\d+))?->`)

func dockerPublishedPorts() map[int]bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "ps", "--format", "{{.Ports}}").Output()
	if err != nil {
		return map[int]bool{}
	}
	return parseDockerPublishedPorts(string(out))
}

func parseDockerPublishedPorts(output string) map[int]bool {
	used := map[int]bool{}
	for _, match := range dockerPortRe.FindAllStringSubmatch(output, -1) {
		start, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		end := start
		if match[2] != "" {
			if e, err := strconv.Atoi(match[2]); err == nil && e >= start {
				end = e
			}
		}
		if end-start > 1000 {
			continue
		}
		for p := start; p <= end; p++ {
			used[p] = true
		}
	}
	return used
}

func portFree(port int) bool {
	for _, addr := range []string{fmt.Sprintf(":%d", port), fmt.Sprintf("127.0.0.1:%d", port)} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return false
		}
		_ = ln.Close()
	}
	return true
}
