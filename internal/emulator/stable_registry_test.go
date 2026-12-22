package emulator

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/analytics"
)

func TestOCIRegistryAddressAndArtifactsPersistAcrossRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-state")
	cfg := DefaultConfig()
	cfg.Name = "oci-stable-addr-test"
	cfg.Capabilities.OCIRegistry = true

	emu1, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("first Start: %v", err)
	}
	firstHost := emu1.OCIRegistry.Host()
	packRef := pushTestOCIPack(t, emu1.OCIRegistry.URL(), "packs/bakery", map[string]string{
		"definition.json": `{"name":"gale-bakery","version":"1.0.4"}`,
	})
	if err := emu1.Stop(); err != nil {
		t.Fatalf("first Stop: %v", err)
	}

	emu2, err := Start(ctx, cfg, stateDir)
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	defer func() { _ = emu2.Stop() }()

	if got := emu2.OCIRegistry.Host(); got != firstHost {
		t.Fatalf("OCI registry host rotated across restart: got %q, want %q", got, firstHost)
	}
	if got := emu2.Descriptor.Endpoints.OCIRegistry; got != firstHost {
		t.Fatalf("descriptor OCIRegistry rotated: got %q, want %q", got, firstHost)
	}

	// Pull manifest at the exact same reference recorded before restart.
	_, digest, ok := strings.Cut(packRef, "@")
	if !ok {
		t.Fatalf("unexpected packRef %q", packRef)
	}
	resp, err := http.Get(emu2.OCIRegistry.URL() + "/v2/packs/bakery/manifests/" + digest)
	if err != nil {
		t.Fatalf("GET manifest after restart: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest status after restart: got %d, want 200", resp.StatusCode)
	}

	destDir := filepath.Join(t.TempDir(), "unpacked")
	if err := emu2.OCIRegistry.UnpackImageRef(packRef, destDir); err != nil {
		t.Fatalf("UnpackImageRef(%q) after restart: %v", packRef, err)
	}
	raw, err := os.ReadFile(filepath.Join(destDir, "definition.json"))
	if err != nil {
		t.Fatalf("read unpacked definition.json: %v", err)
	}
	if !strings.Contains(string(raw), "gale-bakery") {
		t.Fatalf("unexpected unpacked content: %s", string(raw))
	}
}

func TestAnalyticsRegistryAddressAndArtifactsPersistAcrossRestart(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	stateDir := filepath.Join(t.TempDir(), "emu-analytics-state")
	anDir := filepath.Join(stateDir, "analytics")
	if err := os.MkdirAll(filepath.Join(anDir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.AppID = "01M1ZRP9AFG2D0M9MA5N81KJX3"
	cfg.Namespace = "default"

	sup1 := &AnalyticsSupervisor{
		cfg:    cfg,
		dir:    anDir,
		saOf:   map[string]string{"analytics-builder": "sa-builder"},
		decl:   analytics.Declaration{Builders: []analytics.Builder{{Workload: "analytics-builder"}}},
		runCtx: ctx,
	}
	saved1 := loadPersistedPorts(stateDir)
	if err := sup1.startRegistryAndSignerWithPort(saved1.AnalyticsRegistry, nil); err != nil {
		t.Fatalf("first startRegistryAndSignerWithPort: %v", err)
	}
	firstHost := sup1.RegistryHost
	if firstHost == "" {
		sup1.Stop()
		t.Fatal("first Analytics.RegistryHost is empty")
	}
	firstPort := urlPort("http://" + firstHost)
	if err := savePersistedPorts(stateDir, persistedPorts{AnalyticsRegistry: firstPort}); err != nil {
		sup1.Stop()
		t.Fatalf("savePersistedPorts: %v", err)
	}

	// Store an artifact in the analytics registry under the pre-restart host.
	blob := []byte(`{"model":"gale_bakery_orders"}`)
	blobDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(blob))
	if err := sup1.store.PutBlob(ctx, cfg.AppID, blobDigest, blob); err != nil {
		sup1.Stop()
		t.Fatalf("PutBlob: %v", err)
	}
	manifestBytes, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"layers": []map[string]any{
			{"mediaType": "application/vnd.waypoint.analytics.v1+tar", "digest": blobDigest, "size": len(blob)},
		},
	})
	if err != nil {
		sup1.Stop()
		t.Fatal(err)
	}
	manifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(manifestBytes))
	if err := sup1.store.PutManifest(ctx, cfg.AppID, "models/gale-bakery", manifestDigest, manifestBytes); err != nil {
		sup1.Stop()
		t.Fatalf("PutManifest: %v", err)
	}
	recordedRef := firstHost + "/models/gale-bakery@" + manifestDigest
	sup1.Stop()

	// Restart using persisted ports and retained stateDir.
	saved2 := loadPersistedPorts(stateDir)
	sup2 := &AnalyticsSupervisor{
		cfg:    cfg,
		dir:    anDir,
		saOf:   map[string]string{"analytics-builder": "sa-builder"},
		decl:   analytics.Declaration{Builders: []analytics.Builder{{Workload: "analytics-builder"}}},
		runCtx: ctx,
	}
	if err := sup2.startRegistryAndSignerWithPort(saved2.AnalyticsRegistry, nil); err != nil {
		t.Fatalf("second startRegistryAndSignerWithPort: %v", err)
	}
	defer sup2.Stop()

	if got := sup2.RegistryHost; got != firstHost {
		t.Fatalf("analytics registry host rotated across restart: got %q, want %q", got, firstHost)
	}
	// Admission (Fetch) must accept the pre-restart reference and not reject it as a foreign registry.
	if _, err := sup2.Fetch(ctx, recordedRef); err != nil && strings.Contains(err.Error(), "is not the emulator's registry") {
		t.Fatalf("admission rejected pre-restart registry reference %q: %v", recordedRef, err)
	}
}
