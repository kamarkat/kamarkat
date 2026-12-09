package local

import (
	"context"
	"crypto/sha256"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewriteRegistryBundleRefsUpdatesVersionAndDigests(t *testing.T) {
	regDir := filepath.Join(t.TempDir(), "registry")
	mgmtDir := filepath.Join(regDir, "clusters", "default-mgmt-1")
	spokeDir := filepath.Join(regDir, "clusters", "default-dev-01")
	for _, d := range []string{mgmtDir, spokeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	oldVer := "0.0.0-dev.78b63efa"
	newVer := "0.0.0-dev.d189ea33.dirty.abcdef12"
	oldDigests := map[string]string{
		"environment-manager":    "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"platform-spoke-gateway": "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	}
	newDigests := map[string]string{
		"environment-manager":    "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"platform-spoke-gateway": "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}

	boxYAML := "bundleVersion: 0.0.0-dev.78b63efa\nprior: 0.0.0-dev.78b63efa.dirty.99999999\nchartDigests:\n  environment-manager: \"" + oldDigests["environment-manager"] + "\"\n  platform-spoke-gateway: \"" + oldDigests["platform-spoke-gateway"] + "\"\n"
	bundleYAML := "targetRevision: " + oldDigests["environment-manager"] + "\nvalue: \"0.0.0-dev.78b63efa\"\nvalue2: \"" + oldDigests["platform-spoke-gateway"] + "\"\n"
	mgmtVals := "environmentRevision: 0.0.0-dev.78b63efa\n"
	spokeVals := "environmentRevision: 0.0.0-dev.78b63efa\n"
	unrelated := "name: unrelated\n"

	files := map[string]string{
		filepath.Join(regDir, "box.yaml"):       boxYAML,
		filepath.Join(mgmtDir, "bundle.yaml"):   bundleYAML,
		filepath.Join(mgmtDir, "values.yaml"):   mgmtVals,
		filepath.Join(spokeDir, "values.yaml"):  spokeVals,
		filepath.Join(spokeDir, "other.yaml"):   unrelated,
	}
	for p, content := range files {
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	updated, err := RewriteRegistryBundleRefs(regDir, oldVer, newVer, oldDigests, newDigests)
	if err != nil {
		t.Fatal(err)
	}
	if len(updated) != 4 {
		t.Fatalf("updated %d files, want 4: %v", len(updated), updated)
	}

	gotBox, _ := os.ReadFile(filepath.Join(regDir, "box.yaml"))
	if !strings.Contains(string(gotBox), "bundleVersion: "+newVer) {
		t.Fatalf("box.yaml bundleVersion not updated:\n%s", string(gotBox))
	}
	if !strings.Contains(string(gotBox), "prior: 0.0.0-dev.78b63efa.dirty.99999999") {
		t.Fatalf("longer version token corrupted:\n%s", string(gotBox))
	}
	if !strings.Contains(string(gotBox), newDigests["platform-spoke-gateway"]) {
		t.Fatalf("box.yaml digest not updated:\n%s", string(gotBox))
	}

	gotBundle, _ := os.ReadFile(filepath.Join(mgmtDir, "bundle.yaml"))
	if !strings.Contains(string(gotBundle), "targetRevision: "+newDigests["environment-manager"]) {
		t.Fatalf("bundle.yaml targetRevision not updated:\n%s", string(gotBundle))
	}

	gotSpoke, _ := os.ReadFile(filepath.Join(spokeDir, "values.yaml"))
	if !strings.Contains(string(gotSpoke), "environmentRevision: "+newVer) {
		t.Fatalf("spoke values.yaml environmentRevision not updated:\n%s", string(gotSpoke))
	}
}

func TestResolveLocalRegistryBundleDigests(t *testing.T) {
	const ver = "0.0.0-dev.abc12345"
	missingChart := ""
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		for _, c := range RequiredBundleCharts {
			if c == missingChart {
				continue
			}
			if r.URL.Path == "/v2/charts/"+c+"/manifests/"+ver {
				sum := sha256.Sum256([]byte(c))
				w.Header().Set("Docker-Content-Digest", fmt.Sprintf("sha256:%x", sum))
				w.WriteHeader(http.StatusOK)
				return
			}
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	digests, ok, err := resolveLocalRegistryBundleDigests(context.Background(), srv.URL, ver, caPEM)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok {
		t.Fatalf("expected all charts to be resolved")
	}
	if len(digests) != len(RequiredBundleCharts) {
		t.Fatalf("got %d digests, want %d", len(digests), len(RequiredBundleCharts))
	}

	missingChart = RequiredBundleCharts[0]
	_, ok, err = resolveLocalRegistryBundleDigests(context.Background(), srv.URL, ver, caPEM)
	if err != nil {
		t.Fatalf("unexpected error on missing chart: %v", err)
	}
	if ok {
		t.Fatalf("expected ok=false when one required chart is absent")
	}
}
