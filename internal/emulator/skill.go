package emulator

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// SkillName is the canonical name of the kakt emulator agent skill.
const SkillName = "kakt-emulator"

//go:embed all:skilldata/kakt-emulator
var skillFS embed.FS

// InstallSkillNamed installs a named built-in skill bundle into
// <targetDir>/.agents/skills/<name>/ and returns the path to its SKILL.md.
func InstallSkillNamed(name, targetDir string) (string, error) {
	if name == "" {
		name = SkillName
	}
	if name != SkillName {
		return "", fmt.Errorf("unknown skill %q (available: %s)", name, SkillName)
	}
	return InstallSkill(targetDir)
}

// InstallSkill writes the embedded kakt-emulator skill bundle
// (SKILL.md and references/*.md) into <targetDir>/.agents/skills/kakt-emulator/.
func InstallSkill(targetDir string) (string, error) {
	if targetDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		targetDir = wd
	}

	root := "skilldata/" + SkillName
	destDir := filepath.Join(targetDir, ".agents", "skills", SkillName)
	err := fs.WalkDir(skillFS, root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel := strings.TrimPrefix(path, root)
		rel = strings.TrimPrefix(rel, "/")
		target := destDir
		if rel != "" {
			target = filepath.Join(destDir, filepath.FromSlash(rel))
		}
		if d.IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("creating skill directory %s: %w", target, err)
			}
			return nil
		}
		data, err := skillFS.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading embedded skill file %s: %w", path, err)
		}
		if err := os.WriteFile(target, data, 0o644); err != nil {
			return fmt.Errorf("writing skill file %s: %w", target, err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return filepath.Join(destDir, "SKILL.md"), nil
}
