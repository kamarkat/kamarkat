package tenant

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func initTestBoxRepoForCapabilities(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "gitops")

	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}

	if out, err := exec.Command("git", "init", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("git init --bare: %v\n%s", err, string(out))
	}
	if out, err := exec.Command("git", "clone", remote, repo).CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, string(out))
	}
	runGit(repo, "config", "user.email", "test@example.test")
	runGit(repo, "config", "user.name", "Test")
	runGit(repo, "checkout", "-b", "main")

	mgmtDir := filepath.Join(repo, RegistryDir, "clusters", "box-mgmt-1")
	if err := os.MkdirAll(mgmtDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boxYAML := "boxId: box-1\nmanagementClusterName: box-mgmt-1\ntenantId: acme\n"
	if err := os.WriteFile(filepath.Join(repo, RegistryDir, "box.yaml"), []byte(boxYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	mgmtVals := `# header comment must stay intact
boxId: box-1
clusterName: box-mgmt-1
role: management
environmentRevision: 0.1.0
# capability section comment
capabilities:
  observability:
    enabled: true
  support:
    enabled: true
  credits:
    enabled: false
  billing:
    enabled: false
`
	if err := os.WriteFile(filepath.Join(mgmtDir, managementMarker), []byte("apiVersion: argoproj.io/v1alpha1\nkind: Application\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mgmtDir, "values.yaml"), []byte(mgmtVals), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "--all")
	runGit(repo, "commit", "-m", "init")
	runGit(repo, "push", "-u", "origin", "main")
	return repo, filepath.Join(mgmtDir, "values.yaml")
}

func TestManageCapabilitiesMachineryOnlyPreservesCommentsAndPushes(t *testing.T) {
	repo, valsPath := initTestBoxRepoForCapabilities(t)

	// Read-only inspect first
	inspectRes, err := ManageCapabilities(CapabilitiesOptions{GitopsDir: repo})
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if inspectRes.Changed || inspectRes.MachineryOK {
		t.Fatalf("expected unchanged & non-machinery-only initially, got %+v", inspectRes)
	}

	// Disable all selectable capabilities
	res, err := ManageCapabilities(CapabilitiesOptions{
		GitopsDir:     repo,
		MachineryOnly: true,
	})
	if err != nil {
		t.Fatalf("machinery-only update: %v", err)
	}
	if !res.Changed || !res.Committed || !res.Pushed || !res.MachineryOK {
		t.Fatalf("unexpected result: %+v", res)
	}

	gotBytes, err := os.ReadFile(valsPath)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "# header comment must stay intact") || !strings.Contains(got, "# capability section comment") {
		t.Fatalf("comments lost in updated values.yaml:\n%s", got)
	}

	afterInspect, err := ManageCapabilities(CapabilitiesOptions{GitopsDir: repo})
	if err != nil {
		t.Fatal(err)
	}
	if !afterInspect.MachineryOK {
		t.Fatalf("expected MachineryOK after update: %+v", afterInspect)
	}
	for _, st := range afterInspect.States {
		if st.After {
			t.Fatalf("expected capability %s disabled, got true", st.Name)
		}
	}
}

func TestManageCapabilitiesValidation(t *testing.T) {
	repo, _ := initTestBoxRepoForCapabilities(t)

	if _, err := ManageCapabilities(CapabilitiesOptions{
		GitopsDir:     repo,
		MachineryOnly: true,
		Enable:        []string{"observability"},
	}); err == nil {
		t.Fatalf("expected error combining --machinery-only and --enable")
	}

	if _, err := ManageCapabilities(CapabilitiesOptions{
		GitopsDir: repo,
		Enable:    []string{"nonexistent"},
	}); err == nil {
		t.Fatalf("expected error on unknown capability")
	}

	if _, err := ManageCapabilities(CapabilitiesOptions{
		GitopsDir: repo,
		Disable:   []string{"observability"},
		Enable:    []string{"grafanaMcp"},
	}); err == nil {
		t.Fatalf("expected error enabling grafanaMcp without observability & platformMcp")
	}
}
