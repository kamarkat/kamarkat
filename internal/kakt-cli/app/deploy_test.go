package app

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveOCIPushTargetLocalRegistry(t *testing.T) {
	t.Setenv("KAKT_LOCAL_REGISTRY_HOST", "kakt-local-registry.platform-local-infra.svc.cluster.local")
	t.Setenv("KAKT_LOCAL_REGISTRY_PORT", "15000")
	t.Setenv("KAKT_LOCAL_REGISTRY_CA", "/tmp/default/registry-ca/ca.crt")

	got := resolveOCIPushTarget("oci://kakt-local-registry.platform-local-infra.svc.cluster.local:5000/charts", "", "")
	if got.PushURL != "oci://127.0.0.1:15000/charts" {
		t.Fatalf("PushURL = %q, want oci://127.0.0.1:15000/charts", got.PushURL)
	}
	if got.CAFile != "/tmp/default/registry-ca/ca.crt" {
		t.Fatalf("CAFile = %q, want /tmp/default/registry-ca/ca.crt", got.CAFile)
	}

	prod := resolveOCIPushTarget("oci://ghcr.io/soloz-io/charts", "", "")
	if prod.PushURL != "oci://ghcr.io/soloz-io/charts" {
		t.Fatalf("prod PushURL = %q, want unchanged ghcr URL", prod.PushURL)
	}
}

func TestSetChartDependencyPreservesOtherFields(t *testing.T) {
	input := `apiVersion: v2
name: bff
description: bff, as waypoint runs it in dev
type: application
version: 1.0.0
dependencies:
  - name: bff
    repository: oci://ghcr.io/soloz-io/charts
    version: 0.0.1-rc.awaiting-ci
`
	out, changed, err := SetChartDependency([]byte(input), "bff", "0.2.0-rc.abc1234", "")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected changed = true")
	}
	s := string(out)
	if !strings.Contains(s, "version: 0.2.0-rc.abc1234") {
		t.Fatalf("updated version missing:\n%s", s)
	}
	if !strings.Contains(s, "repository: oci://ghcr.io/soloz-io/charts") {
		t.Fatalf("repository changed unexpectedly:\n%s", s)
	}

	// Idempotent second call reports changed = false.
	_, changed2, err := SetChartDependency(out, "bff", "0.2.0-rc.abc1234", "")
	if err != nil {
		t.Fatal(err)
	}
	if changed2 {
		t.Fatal("expected changed = false on matching version")
	}
}

func TestDeployWorkloadCommitsVersionPin(t *testing.T) {
	repo := t.TempDir()
	workloadDir := filepath.Join(repo, "environments", "dev", "waypoint", "bff")
	if err := os.MkdirAll(workloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	chartYAML := `apiVersion: v2
name: bff
type: application
version: 1.0.0
dependencies:
  - name: bff
    repository: oci://ghcr.io/soloz-io/charts
    version: 0.0.1-rc.awaiting-ci
`
	if err := os.WriteFile(filepath.Join(workloadDir, "Chart.yaml"), []byte(chartYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test")
	runGit("config", "user.email", "test@example.com")
	runGit("add", ".")
	runGit("commit", "-m", "init")

	res, err := DeployWorkload(context.Background(), DeployOptions{
		GitopsDir:   repo,
		Environment: "dev",
		AppID:       "waypoint",
		Workload:    "bff",
		Version:     "0.2.0-rc.deadbeef",
		NoPush:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || !res.Committed || res.Pushed {
		t.Fatalf("unexpected DeployResult: %+v", res)
	}
	raw, err := os.ReadFile(filepath.Join(workloadDir, "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "0.2.0-rc.deadbeef") {
		t.Fatalf("Chart.yaml not updated:\n%s", string(raw))
	}
}
