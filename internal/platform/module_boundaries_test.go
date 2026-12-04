package platform_test

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const repoModulePath = "github.com/kamarkat/kamarkat"

type goModJSON struct {
	Module struct {
		Path string `json:"Path"`
	} `json:"Module"`
	Require []struct {
		Path string `json:"Path"`
	} `json:"Require"`
	Replace []struct {
		Old struct {
			Path string `json:"Path"`
		} `json:"Old"`
		New struct {
			Path    string `json:"Path"`
			Version string `json:"Version"`
		} `json:"New"`
	} `json:"Replace"`
}

type goListPkg struct {
	ImportPath string   `json:"ImportPath"`
	Imports    []string `json:"Imports"`
	TestImports []string `json:"TestImports"`
	Module     *struct {
		Path string `json:"Path"`
	} `json:"Module"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			if _, err := os.Stat(filepath.Join(dir, "docker-bake.hcl")); err == nil {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate repository root from %s", wd)
		}
		dir = parent
	}
}

func runGoJSONStream[T any](t *testing.T, dir string, args ...string) []T {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %s (in %s) failed: %v\n%s\n%s", strings.Join(args, " "), dir, err, stderr.String(), string(out))
	}
	var items []T
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var v T
		if err := dec.Decode(&v); err == io.EOF {
			break
		} else if err != nil {
			t.Fatalf("decoding json stream from go %s: %v", strings.Join(args, " "), err)
		}
		items = append(items, v)
	}
	return items
}

func TestNoLocalReplaceOrCrossModuleRequires(t *testing.T) {
	root := repoRoot(t)
	var goMods []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "reference-projects", "scratch-pad", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.mod" {
			goMods = append(goMods, path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking repo: %v", err)
	}
	if len(goMods) == 0 {
		t.Fatal("found no go.mod files")
	}

	for _, modPath := range goMods {
		rel, _ := filepath.Rel(root, modPath)
		cmd := exec.Command("go", "mod", "edit", "-json", modPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go mod edit -json %s: %v\n%s", rel, err, string(out))
		}
		var parsed goModJSON
		if err := json.Unmarshal(out, &parsed); err != nil {
			t.Fatalf("parsing %s: %v", rel, err)
		}
		for _, rep := range parsed.Replace {
			if rep.New.Version == "" || strings.HasPrefix(rep.New.Path, ".") || strings.HasPrefix(rep.New.Path, "/") {
				t.Errorf("%s has forbidden local replace: %s => %s", rel, rep.Old.Path, rep.New.Path)
			}
			if rep.New.Path == repoModulePath || strings.HasPrefix(rep.New.Path, repoModulePath+"/") {
				t.Errorf("%s replaces intra-repo module %s => %s", rel, rep.Old.Path, rep.New.Path)
			}
		}
		for _, req := range parsed.Require {
			if req.Path == repoModulePath || strings.HasPrefix(req.Path, repoModulePath+"/") {
				t.Errorf("%s requires intra-repo module %s", rel, req.Path)
			}
		}
	}
}

func TestOperatorAndEmulatorBoundaries(t *testing.T) {
	root := repoRoot(t)

	// 1. Check all root-module packages: code outside operators/<op>/ may import
	// only operators/<op>/api/... or operators/<op>/pkg/...
	pkgs := runGoJSONStream[goListPkg](t, root, "list", "-json", "./...")
	for _, pkg := range pkgs {
		pkgRel := strings.TrimPrefix(pkg.ImportPath, repoModulePath+"/")
		pkgOp := operatorName(pkgRel)
		allImports := append(slices.Clone(pkg.Imports), pkg.TestImports...)
		for _, imp := range allImports {
			if !strings.HasPrefix(imp, repoModulePath+"/operators/") {
				continue
			}
			impRel := strings.TrimPrefix(imp, repoModulePath+"/")
			impOp := operatorName(impRel)
			if impOp == "" || impOp == pkgOp {
				continue
			}
			if !isExportedOperatorSurface(impRel, impOp) {
				t.Errorf("package %s (outside operators/%s) imports non-API/non-pkg package %s", pkg.ImportPath, impOp, imp)
			}
		}
	}

	// 2. Check internal/emulator direct and test imports.
	emuPkgs := runGoJSONStream[goListPkg](t, root, "list", "-json", "./internal/emulator/...")
	for _, pkg := range emuPkgs {
		allImports := append(slices.Clone(pkg.Imports), pkg.TestImports...)
		for _, imp := range allImports {
			if imp != repoModulePath && !strings.HasPrefix(imp, repoModulePath+"/") {
				continue
			}
			impRel := strings.TrimPrefix(imp, repoModulePath+"/")
			if strings.HasPrefix(impRel, "operators/") {
				op := operatorName(impRel)
				if !isExportedOperatorSurface(impRel, op) {
					t.Errorf("internal/emulator package %s imports non-API/non-pkg operator package %s", pkg.ImportPath, imp)
				}
			}
		}
	}
}

func TestImageTargetsAndWorkflowTriggers(t *testing.T) {
	root := repoRoot(t)

	type imageSpec struct {
		name     string
		modDir   string
		modPath  string
		targets  []string
		workflow string // empty if no dedicated publish workflow (e.g. kakt)
	}

	images := []imageSpec{
		{
			name:     "hub-operator",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./operators/hub-operator/cmd"},
			workflow: ".github/workflows/hub-operator.yml",
		},
		{
			name:     "auth-proxy",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./cmd/auth-proxy"},
			workflow: ".github/workflows/auth-proxy.yml",
		},
		{
			name:     "kube-sbt",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./cmd/kube-sbt"},
			workflow: ".github/workflows/kube-sbt.yml",
		},
		{
			name:     "mcp-server",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./cmd/mcp-server"},
			workflow: ".github/workflows/mcp-server.yml",
		},
		{
			name:     "support-agent",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./cmd/support-agent"},
			workflow: ".github/workflows/support-agent.yml",
		},
		{
			name:     "kakt",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./cmd/kakt"},
			workflow: "",
		},
		{
			name:     "ephemeral-job-operator",
			modDir:   ".",
			modPath:  repoModulePath,
			targets:  []string{"./operators/ephemeral-job-operator/cmd", "./operators/ephemeral-job-operator/cmd/preview-access"},
			workflow: ".github/workflows/ephemeral-job-operator.yml",
		},
		{
			name:     "ephemeral-vm-provisioner",
			modDir:   "operators/ephemeral-vm-provisioner",
			modPath:  repoModulePath + "/operators/ephemeral-vm-provisioner",
			targets:  []string{"./cmd"},
			workflow: ".github/workflows/ephemeral-vm-provisioner.yml",
		},
		{
			name:     "workspace-sync",
			modDir:   "operators/workspace-sync",
			modPath:  repoModulePath + "/operators/workspace-sync",
			targets:  []string{"./cmd"},
			workflow: ".github/workflows/workspace-sync.yml",
		},
	}

	for _, img := range images {
		t.Run(img.name, func(t *testing.T) {
			args := append([]string{"list", "-deps", "-json"}, img.targets...)
			deps := runGoJSONStream[goListPkg](t, filepath.Join(root, img.modDir), args...)

			repoDirs := map[string]bool{}
			for _, dep := range deps {
				if dep.ImportPath != repoModulePath && !strings.HasPrefix(dep.ImportPath, repoModulePath+"/") {
					continue
				}
				if dep.Module != nil && dep.Module.Path != img.modPath {
					t.Errorf("%s pulls package %s from foreign repo module %s (expected %s)",
						img.name, dep.ImportPath, dep.Module.Path, img.modPath)
				}
				if img.name != "kakt" && (dep.ImportPath == repoModulePath+"/internal/emulator" ||
					strings.HasPrefix(dep.ImportPath, repoModulePath+"/internal/emulator/")) {
					t.Errorf("non-kakt image %s transitively depends on %s", img.name, dep.ImportPath)
				}
				relDir := strings.TrimPrefix(dep.ImportPath, repoModulePath+"/")
				repoDirs[relDir] = true
			}

			if img.workflow == "" {
				return
			}
			wfPaths := readWorkflowPushPaths(t, filepath.Join(root, img.workflow))
			requiredExact := []string{
				img.workflow,
				"build/go-image.Dockerfile",
				"docker-bake.hcl",
			}
			if img.modDir == "." {
				requiredExact = append(requiredExact, "go.mod", "go.sum")
			} else {
				requiredExact = append(requiredExact,
					filepath.ToSlash(filepath.Join(img.modDir, "go.mod")),
					filepath.ToSlash(filepath.Join(img.modDir, "go.sum")),
				)
			}
			for _, req := range requiredExact {
				if !pathCoveredByGlobs(req, wfPaths) {
					t.Errorf("%s on.push.paths does not cover %s", img.workflow, req)
				}
			}
			for dir := range repoDirs {
				// Any Go file edit in dir/*.go must match at least one path glob.
				sampleFile := dir + "/any.go"
				if !pathCoveredByGlobs(sampleFile, wfPaths) {
					t.Errorf("%s on.push.paths does not cover dependency directory %s/**", img.workflow, dir)
				}
			}
		})
	}
}

func operatorName(rel string) string {
	if !strings.HasPrefix(rel, "operators/") {
		return ""
	}
	rest := strings.TrimPrefix(rel, "operators/")
	op, _, _ := strings.Cut(rest, "/")
	return op
}

func isExportedOperatorSurface(rel, op string) bool {
	prefix := "operators/" + op + "/"
	if !strings.HasPrefix(rel, prefix) {
		return false
	}
	sub := strings.TrimPrefix(rel, prefix)
	return sub == "api" || strings.HasPrefix(sub, "api/") ||
		sub == "pkg" || strings.HasPrefix(sub, "pkg/")
}

func readWorkflowPushPaths(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var wf struct {
		On struct {
			Push struct {
				Paths []string `yaml:"paths"`
			} `yaml:"push"`
		} `yaml:"on"`
	}
	if err := yaml.Unmarshal(b, &wf); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
	return wf.On.Push.Paths
}

func pathCoveredByGlobs(file string, globs []string) bool {
	for _, g := range globs {
		if g == file {
			return true
		}
		if strings.HasSuffix(g, "/**") {
			prefix := strings.TrimSuffix(g, "/**")
			if file == prefix || strings.HasPrefix(file, prefix+"/") {
				return true
			}
		}
	}
	return false
}
