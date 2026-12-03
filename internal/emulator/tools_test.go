package emulator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveEnvtestAssetsKubebuilderOverride(t *testing.T) {
	dir := t.TempDir()
	for _, bin := range []string{"kube-apiserver", "etcd"} {
		if err := os.WriteFile(filepath.Join(dir, bin), []byte("stub"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("KUBEBUILDER_ASSETS", dir)
	got, err := ResolveEnvtestAssets()
	if err != nil {
		t.Fatalf("ResolveEnvtestAssets with valid KUBEBUILDER_ASSETS failed: %v", err)
	}
	if got != dir {
		t.Fatalf("got %q, want %q", got, dir)
	}

	emptyDir := t.TempDir()
	t.Setenv("KUBEBUILDER_ASSETS", emptyDir)
	_, err = ResolveEnvtestAssets()
	if err == nil || !strings.Contains(err.Error(), "KUBEBUILDER_ASSETS") {
		t.Fatalf("expected error for invalid KUBEBUILDER_ASSETS, got %v", err)
	}
}
