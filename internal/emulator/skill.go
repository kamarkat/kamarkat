package emulator

import (
	"fmt"
	"os"
	"path/filepath"
)

const skillMarkdown = `---
name: kamarkat-emulator
description: Run and test against the local Kamarkat Emulator (kakt emu) in Agent Sandbox Mode without Docker, Kind, or k3d.
---

# Kamarkat Emulator (Agent Sandbox Mode)

Use ` + "`kakt emu`" + ` instead of ` + "`local:stack-k8s`" + ` or Kind scripts to test consumer apps against real Kamarkat CRDs, operators, admission policies, OIDC, Gateway, and PreviewAccess locally.

## Pre-Flight Compatibility Check
` + "```bash" + `
kakt emu check-project .
` + "```" + `

## Isolated Per-Agent Test Run (Recommended for Parallel Agents & CI)
` + "```bash" + `
kakt emu run --config kamarkat-emu.yaml -- pnpm test
` + "```" + `

## Reuse Existing Warm Daemon Across Edit-Test Loops
` + "```bash" + `
kakt emu up --name dev --config kamarkat-emu.yaml
kakt emu ensure --name dev -- pnpm test
kakt emu down --name dev
` + "```" + `

## Inspect Denials, Inject Faults, Check Leaks
- ` + "`GET $KAKT_EMU_URL/__emu/events`" + ` (network policy & admission denials)
- ` + "`POST $KAKT_EMU_URL/__emu/faults`" + ` (` + "`NotTriggerScaleUp`" + ` / ` + "`TriggeredScaleUp`" + `)
- ` + "`GET $KAKT_EMU_URL/__emu/census`" + ` (verify zero leaked EphemeralJobs / PreviewAccesses)
`

// InstallSkill writes .agents/skills/kamarkat-emulator/SKILL.md inside targetDir.
func InstallSkill(targetDir string) (string, error) {
	if targetDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		targetDir = wd
	}
	destDir := filepath.Join(targetDir, ".agents", "skills", "kamarkat-emulator")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", fmt.Errorf("creating skill directory: %w", err)
	}
	dest := filepath.Join(destDir, "SKILL.md")
	if err := os.WriteFile(dest, []byte(skillMarkdown), 0o644); err != nil {
		return "", fmt.Errorf("writing SKILL.md: %w", err)
	}
	return dest, nil
}
