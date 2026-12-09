package analytics

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Files the platform adds to the project copy before a build. They own the
// schema name, the `kamarkat` source and nothing else (ADR-123 §6).
const (
	injectedMacro   = "macros/_kamarkat_generate_schema_name.sql"
	injectedSources = "models/_kamarkat_sources.yml"
)

// ExecDBT runs a pinned dbt executable as a child process. It is the DBTRunner
// both analytics-controller's build Job and `kakt emu` use.
type ExecDBT struct {
	// Executable is the pinned dbt (dbt-core 1.12.x with dbt-postgres).
	Executable string
	// WorkDir holds the per-build profiles directory (0700, removed after).
	WorkDir string
	// Env is the child's environment; it carries no secret.
	Env []string
}

// Run writes the platform's schema macro and sources, writes a 0600 profile,
// runs `dbt build` with the build's bounds as vars, and names the failure from
// run_results.json. A project may ship its own copy of either platform file (so
// it parses offline); the platform's always replaces it.
func (e ExecDBT) Run(ctx context.Context, r DBTRun) error {
	if err := writeFile(filepath.Join(r.ProjectDir, injectedMacro), []byte(
		"{% macro generate_schema_name(custom_schema_name, node) -%}{{ target.schema }}{%- endmacro %}\n"), 0o644); err != nil {
		return err
	}
	if err := writeFile(filepath.Join(r.ProjectDir, injectedSources), []byte(fmt.Sprintf(`version: 2
sources:
  - name: %s
    schema: %s
    tables:
      - name: %s
        description: Facts landed before this build's watermark.
      - name: %s
        description: Facts landed at or after the previous build's watermark and before this build's.
`, DBTSource, r.SourceSchema, DBTSourceFacts, DBTSourceFactsSinceLastBuild)), 0o644); err != nil {
		return err
	}
	pw, err := os.ReadFile(r.Conn.PasswordFile)
	if err != nil {
		return fmt.Errorf("read dbt credential: %w", err)
	}
	profDir, err := os.MkdirTemp(e.WorkDir, "dbt-profile-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(profDir)
	if err := os.Chmod(profDir, 0o700); err != nil {
		return err
	}
	profile := map[string]any{DBTProfile: map[string]any{
		"target": "platform",
		"outputs": map[string]any{"platform": map[string]any{
			"type": "postgres", "host": r.Conn.Host, "port": r.Conn.Port, "dbname": r.Conn.Database,
			"user": r.Conn.User, "password": strings.TrimSpace(string(pw)), "schema": r.Schema, "threads": 2,
			"sslmode": r.Conn.SSLMode,
		}},
	}}
	pb, _ := json.Marshal(profile) // JSON is valid YAML.
	if err := os.WriteFile(filepath.Join(profDir, "profiles.yml"), pb, 0o600); err != nil {
		return err
	}
	orNull := func(v string) any {
		if v == "" {
			return nil
		}
		return v
	}
	vars := map[string]any{
		DBTVarWatermark: r.Bounds.Watermark, DBTVarPreviousWatermark: nil,
		DBTVarRetentionBoundary: orNull(r.Bounds.RetentionBoundary), DBTVarPreviousRetentionBoundary: orNull(r.Bounds.PreviousRetentionBoundary),
	}
	if r.Bounds.Previous != "" {
		vars[DBTVarPreviousWatermark] = r.Bounds.Previous
	}
	vb, _ := json.Marshal(vars)
	cmd := exec.CommandContext(ctx, e.Executable, "build",
		"--project-dir", r.ProjectDir, "--profiles-dir", profDir, "--profile", DBTProfile, "--target", DBTTarget,
		"--vars", string(vb), "--no-partial-parse", "--no-use-colors", "--no-send-anonymous-usage-stats")
	cmd.Dir = r.ProjectDir
	cmd.Env = e.Env
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return fmt.Errorf("build cancelled: %w", ctx.Err())
	}
	if failure := namedFailure(filepath.Join(r.ProjectDir, "target", "run_results.json")); failure != "" {
		return fmt.Errorf("%s", failure)
	}
	if runErr != nil {
		return fmt.Errorf("failed model: dbt build exited: %v: %s", runErr, tail(out.String(), 2000))
	}
	return nil
}

// namedFailure reads run_results.json and names the first failed test or model.
func namedFailure(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var rr struct {
		Results []struct {
			Status   string `json:"status"`
			UniqueID string `json:"unique_id"`
			Message  string `json:"message"`
		} `json:"results"`
	}
	if json.Unmarshal(b, &rr) != nil {
		return ""
	}
	var fails []string
	for _, r := range rr.Results {
		if r.Status != "error" && r.Status != "fail" {
			continue
		}
		kind := "failed model"
		if strings.HasPrefix(r.UniqueID, "test.") {
			kind = "failed test"
		}
		fails = append(fails, fmt.Sprintf("%s: %s: %s", kind, r.UniqueID, strings.TrimSpace(r.Message)))
	}
	sort.Strings(fails)
	if len(fails) == 0 {
		return ""
	}
	return fails[0]
}

func writeFile(p string, b []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, b, mode)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
