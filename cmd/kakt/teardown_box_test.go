package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeBoxRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("registry/box.yaml", "boxId: acme-1\nescrow:\n  url: https://app.infisical.com\n  projectId: p1\n")
	write("registry/clusters/acme-mgmt-1/values.yaml", "clusterName: acme-mgmt-1\nregion: fsn1\n")
	write("registry/clusters/acme-02/values.yaml", "clusterName: acme-02\nenvironmentSlug: prod\nregion: nbg1\n")
	write("registry/clusters/acme-01/values.yaml", "clusterName: acme-01\nenvironmentSlug: stg\n")
	return dir
}

// Managed clusters come first and the management cluster last, each with the
// region its buckets are in; a managed cluster with no region of its own is in
// the box's.
func TestBoxClustersAreOrderedManagedFirst(t *testing.T) {
	got, err := declaredBoxClusters(writeBoxRepo(t), "acme-mgmt-1")
	if err != nil {
		t.Fatal(err)
	}
	want := []boxCluster{{"acme-01", "fsn1", true}, {"acme-02", "nbg1", true}, {"acme-mgmt-1", "fsn1", false}}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

// Nothing is read from the escrow, and nothing is destroyed, unless the box id
// is repeated exactly and --confirm is given.
func TestBoxTeardownRefusesWithoutExactConfirmation(t *testing.T) {
	dir := writeBoxRepo(t)
	for _, tc := range []struct {
		box     string
		confirm bool
		want    string
	}{
		{"acme-2", true, "is not this repository's box"},
		{"acme-1", false, "requires --confirm"},
	} {
		err := runTeardownBox(context.Background(), dir, tc.box, tc.confirm, false, time.Minute)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("box=%s confirm=%v: err=%v, want %q", tc.box, tc.confirm, err, tc.want)
		}
	}
}
