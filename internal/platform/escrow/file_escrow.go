package escrow

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// FileURLPrefix identifies a local directory-backed escrow (WP4).
	// Only valid for `provider: local` against a kind cluster.
	FileURLPrefix = "file://"

	// LogicalFileURLPrefix is the logical, host-independent URL form stored in
	// box declarations, DestinationRecord bindings, and ESCROW_PROVIDER_URL.
	LogicalFileURLPrefix = "file://local/"

	// LocalEscrowDirEnv names the environment variable resolving FileURLPrefix
	// to the real directory on each side (workstation path for kakt,
	// NodeEscrowDir inside the hub-operator pod).
	LocalEscrowDirEnv = "KAMARKAT_LOCAL_ESCROW_DIR"

	// NodeEscrowDir is the fixed mount point inside the kind node and pod.
	NodeEscrowDir = "/var/lib/kamarkat/escrow"
)

// LocalCustodyProjectID is the project subdirectory holding custody root material.
const LocalCustodyProjectID = "custody"

var (
	validLogicalInstance = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	inClusterConfig      = rest.InClusterConfig
)

// KindClusterChecker validates that the target Kubernetes cluster is a kind
// cluster (every node's spec.providerID starts with "kind://").
type KindClusterChecker func(ctx context.Context, kubeconfig string) error

// IsFileURL reports whether url addresses a local file-backed escrow.
func IsFileURL(url string) bool {
	return strings.HasPrefix(strings.TrimSpace(url), FileURLPrefix)
}

// LogicalInstanceFromURL validates that url uses the logical `file://local/<instance>`
// scheme (refusing workstation paths) and returns the instance name.
func LogicalInstanceFromURL(url string) (string, error) {
	raw := strings.TrimSpace(url)
	if !strings.HasPrefix(raw, LogicalFileURLPrefix) {
		return "", fmt.Errorf("local file escrow URL %q must use logical form %s<instance-name> (workstation paths are forbidden)",
			url, LogicalFileURLPrefix)
	}
	inst := strings.TrimSuffix(strings.TrimPrefix(raw, LogicalFileURLPrefix), "/")
	if !validLogicalInstance.MatchString(inst) || len(inst) > 64 {
		return "", fmt.Errorf("invalid local escrow instance %q in URL %q", inst, url)
	}
	return inst, nil
}

// FileRootFromURL validates a logical file://local/<instance> URL and resolves the
// underlying host or pod filesystem directory from KAMARKAT_LOCAL_ESCROW_DIR.
func FileRootFromURL(url string) (string, error) {
	if _, err := LogicalInstanceFromURL(url); err != nil {
		return "", err
	}
	dir := strings.TrimSpace(os.Getenv(LocalEscrowDirEnv))
	if dir == "" {
		return "", fmt.Errorf("%s is not set (required to resolve local escrow %s)", LocalEscrowDirEnv, url)
	}
	abs, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return "", fmt.Errorf("resolve %s %q: %w", LocalEscrowDirEnv, dir, err)
	}
	return abs, nil
}

// fileEscrow stores escrow artefacts on disk under 0700 directories and 0600 files.
type fileEscrow struct {
	rootDir   string
	projectID string
}

// NewFileEscrow opens a local directory-backed EscrowClient after enforcing:
//   - rootDir is never inside a Git working tree
//   - the target cluster (kubeconfig, or sibling kubeconfig / $KUBECONFIG) is kind
func NewFileEscrow(ctx context.Context, rootDir, projectID, kubeconfig string) (EscrowClient, error) {
	return newFileEscrowWithChecker(ctx, rootDir, projectID, kubeconfig, RequireKindCluster)
}

func newFileEscrowWithChecker(ctx context.Context, rootDir, projectID, kubeconfig string, checkKind KindClusterChecker) (*fileEscrow, error) {
	absRoot, err := filepath.Abs(filepath.Clean(rootDir))
	if err != nil {
		return nil, fmt.Errorf("resolve file escrow path: %w", err)
	}
	if strings.TrimSpace(projectID) == "" || strings.ContainsAny(projectID, "/\\") || projectID == "." || projectID == ".." {
		return nil, fmt.Errorf("invalid local escrow project id %q", projectID)
	}
	if err := ensureNotInsideGitRepo(absRoot); err != nil {
		return nil, err
	}
	if kubeconfig == "" {
		kubeconfig = resolveLocalKubeconfig(absRoot)
	}
	if checkKind == nil {
		checkKind = RequireKindCluster
	}
	if err := checkKind(ctx, kubeconfig); err != nil {
		return nil, fmt.Errorf("local file escrow refused (kind-only guard): %w", err)
	}
	projDir := filepath.Join(absRoot, projectID)
	if err := mkdirAllStrict(projDir, 0o700); err != nil {
		return nil, fmt.Errorf("prepare local escrow directory %s: %w", projDir, err)
	}
	return &fileEscrow{
		rootDir:   absRoot,
		projectID: projectID,
	}, nil
}

// RequireKindCluster verifies that the target cluster's nodes all carry a `kind://`
// providerID. It loads kubeconfig when provided and falls back to rest.InClusterConfig()
// when running inside a Pod. Refuses empty node lists and any non-kind node.
func RequireKindCluster(ctx context.Context, kubeconfig string) error {
	var (
		cfg *rest.Config
		err error
	)
	if strings.TrimSpace(kubeconfig) != "" {
		cfg, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			return fmt.Errorf("load kubeconfig %s: %w", kubeconfig, err)
		}
	} else {
		cfg, err = inClusterConfig()
		if err != nil {
			return fmt.Errorf("no kubeconfig provided and not running in-cluster to verify kind://: %w", err)
		}
	}
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create kubernetes client: %w", err)
	}
	nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list cluster nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return fmt.Errorf("target cluster has no nodes; cannot prove it is kind")
	}
	for _, n := range nodes.Items {
		if !strings.HasPrefix(n.Spec.ProviderID, "kind://") {
			return fmt.Errorf("node %s has providerID %q (expected kind://); local escrow cannot be used off kind",
				n.Name, n.Spec.ProviderID)
		}
	}
	return nil
}

func resolveLocalKubeconfig(escrowRoot string) string {
	if kc := strings.TrimSpace(os.Getenv("KUBECONFIG")); kc != "" {
		// KUBECONFIG can be a list; take the first entry that exists.
		for _, candidate := range filepath.SplitList(kc) {
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	sibling := filepath.Join(filepath.Dir(escrowRoot), "kubeconfig")
	if _, err := os.Stat(sibling); err == nil {
		return sibling
	}
	return ""
}

func ensureNotInsideGitRepo(dir string) error {
	cur := dir
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return fmt.Errorf("refusing local escrow path %s inside a Git working tree (%s)", dir, cur)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func mkdirAllStrict(dir string, perm os.FileMode) error {
	if err := os.MkdirAll(dir, perm); err != nil {
		return err
	}
	return os.Chmod(dir, perm)
}

func (f *fileEscrow) projectDir() string {
	return filepath.Join(f.rootDir, f.projectID)
}

func (f *fileEscrow) artifactPath(relFolder, name string) (string, error) {
	if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		return "", fmt.Errorf("invalid escrow artefact name %q", name)
	}
	cleanRel := strings.TrimPrefix(filepath.Clean("/"+relFolder), "/")
	if cleanRel == "." || strings.Contains(cleanRel, "..") {
		return "", fmt.Errorf("invalid escrow folder %q", relFolder)
	}
	base := f.projectDir()
	full := filepath.Join(base, filepath.FromSlash(cleanRel), name)
	rel, err := filepath.Rel(base, full)
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("escrow path escapes project directory: %s", full)
	}
	return full, nil
}

func (f *fileEscrow) writeFile(fullPath, payload string) error {
	dir := filepath.Dir(fullPath)
	// Enforce 0700 on every directory created beneath projectDir.
	rel, err := filepath.Rel(f.rootDir, dir)
	if err != nil {
		return err
	}
	cur := f.rootDir
	if err := mkdirAllStrict(cur, 0o700); err != nil {
		return err
	}
	for _, seg := range strings.Split(rel, string(filepath.Separator)) {
		if seg == "" || seg == "." {
			continue
		}
		cur = filepath.Join(cur, seg)
		if err := mkdirAllStrict(cur, 0o700); err != nil {
			return err
		}
	}

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp escrow file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		return err
	}
	cleanup = false
	return os.Chmod(fullPath, 0o600)
}

func (f *fileEscrow) readFile(fullPath string) (string, error) {
	b, err := os.ReadFile(fullPath)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read local escrow file %s: %w", fullPath, err)
	}
	return string(b), nil
}

func (f *fileEscrow) BackupArtifact(_ context.Context, id Identity, name, payload string) error {
	if err := id.validate(); err != nil {
		return err
	}
	p, err := f.artifactPath(escrowPath(id, name), name)
	if err != nil {
		return err
	}
	return f.writeFile(p, payload)
}

func (f *fileEscrow) RestoreArtifact(_ context.Context, id Identity, name string) (string, error) {
	if err := id.validate(); err != nil {
		return "", err
	}
	p, err := f.artifactPath(escrowPath(id, name), name)
	if err != nil {
		return "", err
	}
	return f.readFile(p)
}

func (f *fileEscrow) BackupProjectArtifact(_ context.Context, name, payload string) error {
	p, err := f.artifactPath(ProjectArtifactFolder, name)
	if err != nil {
		return err
	}
	return f.writeFile(p, payload)
}

func (f *fileEscrow) RestoreProjectArtifact(_ context.Context, name string) (string, error) {
	p, err := f.artifactPath(ProjectArtifactFolder, name)
	if err != nil {
		return "", err
	}
	return f.readFile(p)
}
