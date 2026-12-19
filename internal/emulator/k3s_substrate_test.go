package emulator

import (
	"strings"
	"testing"
)

func validK3sConfig() Config {
	f := false
	cfg := DefaultConfig()
	cfg.Substrate = SubstrateK3s
	cfg.EphemeralJobs = &f
	cfg.Mode = ModeRelease
	cfg.AppOrigin = "https://localhost:8443"
	cfg.GatewayPort = 8443
	cfg.PreviewHostPort = 8444
	cfg.VM.Memory = "3GiB"
	cfg.Capabilities = CapabilitiesConfig{
		Credits:     true,
		Billing:     true,
		OpenFGA:     true,
		PlatformMCP: true,
		GitHub:      true,
		S3:          true,
		OCIRegistry: true,
		Kagent:      true,
	}
	cfg.Databases = []DatabaseDecl{{Key: "main"}}
	cfg.Kagent = KagentConfig{
		WorkerPoolName:      "waypoint-workers",
		WorkerMemoryRequest: "150Mi",
		WorkerMemoryLimit:   "1Gi",
		WorkerCPURequest:    "250m",
		WorkerCPULimit:      "1",
	}
	cfg.Apps = []AppSpec{
		{
			Name: "frontend",
			Artifact: AppArtifactSpec{
				Exec: &AppSourceSpec{Command: []string{"/opt/waypoint/bin/node", "/opt/waypoint/frontend/serve.mjs"}},
			},
			Ports: []AppPortSpec{{Name: "http"}},
		},
	}
	return cfg
}

func TestValidateConfig_K3sSubstrateRefusalsAndFormula(t *testing.T) {
	okCfg := validK3sConfig()
	if err := ValidateConfig(okCfg); err != nil {
		t.Fatalf("expected valid k3s config, got: %v", err)
	}

	sizing, err := ComputeK3sWorkerSizing(okCfg, 1600<<20)
	if err != nil {
		t.Fatalf("ComputeK3sWorkerSizing: %v", err)
	}
	if sizing.SessionCeiling != "960Mi" {
		t.Fatalf("expected SessionCeiling=960Mi (1Gi - 64Mi), got %s", sizing.SessionCeiling)
	}
	// (3072Mi - 1600Mi) / 150Mi = 1472 / 150 = 9
	if sizing.WorkerReplicas != 9 {
		t.Fatalf("expected WorkerReplicas=9, got %d", sizing.WorkerReplicas)
	}

	badImageMap := validK3sConfig()
	badImageMap.ImageMap = map[string]ImageTarget{"x": {Command: []string{"/bin/true"}}}
	if err := ValidateConfig(badImageMap); err == nil || !strings.Contains(err.Error(), "EmuSubstrateMismatch") {
		t.Fatalf("expected EmuSubstrateMismatch with imageMap in k3s mode, got: %v", err)
	}

	badCacheDir := validK3sConfig()
	badCacheDir.Kagent.OfflineCacheDir = "/tmp/cache"
	if err := ValidateConfig(badCacheDir); err == nil || !strings.Contains(err.Error(), "EmuSubstrateMismatch") {
		t.Fatalf("expected EmuSubstrateMismatch with offlineCacheDir in k3s mode, got: %v", err)
	}

	badPort := validK3sConfig()
	badPort.PreviewHostPort = 0
	if err := ValidateConfig(badPort); err == nil || !strings.Contains(err.Error(), "EmuSubstrateMismatch") {
		t.Fatalf("expected EmuSubstrateMismatch when previewHostPort=0, got: %v", err)
	}

	missingSizing := validK3sConfig()
	missingSizing.Kagent.WorkerMemoryLimit = ""
	if err := ValidateConfig(missingSizing); err == nil || !strings.Contains(err.Error(), "KagentConfigIncomplete") {
		t.Fatalf("expected KagentConfigIncomplete when workerMemoryLimit missing, got: %v", err)
	}

	tooSmallLimit := validK3sConfig()
	tooSmallLimit.Kagent.WorkerMemoryLimit = "64Mi"
	if err := ValidateConfig(tooSmallLimit); err == nil || !strings.Contains(err.Error(), "KagentConfigIncomplete") {
		t.Fatalf("expected KagentConfigIncomplete when workerMemoryLimit <= 64Mi, got: %v", err)
	}

	overCeiling := validK3sConfig()
	overCeiling.VM.Memory = "4GiB"
	if err := ValidateConfig(overCeiling); err == nil || !strings.Contains(err.Error(), "VMMemoryInsufficient") {
		t.Fatalf("expected VMMemoryInsufficient when vm.memory > 3GiB, got: %v", err)
	}
}
