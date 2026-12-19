package emulator

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/kamarkat/kamarkat/internal/platform/environment"
)

func TestSubstrateProvidersAndEmulatorEnvironmentContract(t *testing.T) {
	pEnv, err := NewSubstrateProvider(Config{Substrate: SubstrateEnvtest})
	if err != nil {
		t.Fatalf("NewSubstrateProvider(envtest): %v", err)
	}
	if pEnv.Target() != environment.TargetEnvtest || pEnv.IsK3s() || !pEnv.SeedVirtualNodes() || pEnv.PostgresBounded() {
		t.Fatalf("unexpected envtestProvider properties")
	}

	pK3s, err := NewSubstrateProvider(Config{Substrate: SubstrateK3s})
	if err != nil {
		t.Fatalf("NewSubstrateProvider(k3s): %v", err)
	}
	if pK3s.Target() != environment.TargetK3s || !pK3s.IsK3s() || pK3s.SeedVirtualNodes() || !pK3s.PostgresBounded() {
		t.Fatalf("unexpected k3sProvider properties")
	}
	if got := pK3s.S3ListenAddr(9000); got != ":9000" {
		t.Fatalf("expected :9000, got %q", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	cfg := DefaultConfig()
	cfg.Name = "env-contract"
	emu, err := Start(ctx, cfg, filepath.Join(t.TempDir(), "emu-state"))
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = emu.Close() }()

	if err := environment.VerifyContract(ctx, emu); err != nil {
		t.Fatalf("VerifyContract(emu): %v", err)
	}
	if emu.Target() != environment.TargetEnvtest {
		t.Fatalf("expected TargetEnvtest, got %q", emu.Target())
	}
}
