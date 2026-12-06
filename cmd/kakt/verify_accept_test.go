package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/local"
)

func TestLocalGatewayEnv(t *testing.T) {
	if got := localGatewayEnv("/nonexistent/kubeconfig", "/nonexistent/gitops"); len(got) != 0 {
		t.Fatalf("expected empty env for cloud/non-local path, got %v", got)
	}

	dir := t.TempDir()
	st := &local.InstanceState{
		Name:        "default",
		ClusterName: "kamarkat-local-default",
		Ports: local.InstancePorts{
			HTTP:  18080,
			HTTPS: 18443,
		},
	}
	if err := local.SaveState(dir, st); err != nil {
		t.Fatalf("SaveState: %v", err)
	}
	caDir := filepath.Join(dir, "ca")
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		t.Fatal(err)
	}
	caPath := filepath.Join(caDir, "rootCA.pem")
	if err := os.WriteFile(caPath, []byte("CERT"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := localGatewayEnv(filepath.Join(dir, "kubeconfig"), "")
	for _, want := range []string{
		"LOCAL_GATEWAY_HTTPS_PORT=18443",
		"LOCAL_GATEWAY_HTTP_PORT=18080",
		"LOCAL_GATEWAY_CA=" + caPath,
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("missing %q in %v", want, got)
		}
	}
}
