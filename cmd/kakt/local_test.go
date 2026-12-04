package main

import (
	"context"
	"slices"
	"testing"

	"github.com/kamarkat/kamarkat/internal/kakt-cli/local"
)

func TestLocalBootstrapCmdPreservesWorkingDir(t *testing.T) {
	st := &local.InstanceState{
		Name:            "default",
		ClusterName:     "kamarkat-local-default",
		GitopsDir:       "/tmp/some-gitops-dir",
		MgmtClusterName: "default-mgmt-123",
	}
	cmd := localBootstrapCmd(context.Background(), "/usr/local/bin/kakt", st, []string{"KUBECONFIG=/tmp/kc"})
	if cmd.Dir != "" {
		t.Fatalf("cmd.Dir = %q, want empty so development builds keep kamarkat checkout cwd", cmd.Dir)
	}
	wantArgs := []string{"/usr/local/bin/kakt", "bootstrap", "--gitops-dir", st.GitopsDir, "--cluster", st.MgmtClusterName}
	if !slices.Equal(cmd.Args, wantArgs) {
		t.Fatalf("cmd.Args = %v, want %v", cmd.Args, wantArgs)
	}
	if !slices.Contains(cmd.Env, "BOOTSTRAP_CONTEXT=kind-kamarkat-local-default") {
		t.Fatalf("cmd.Env missing BOOTSTRAP_CONTEXT: %v", cmd.Env)
	}
}
