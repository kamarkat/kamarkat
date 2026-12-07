package policies

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/open-policy-agent/opa/v1/loader"
	"github.com/open-policy-agent/opa/v1/tester"
)

func TestSharedOPAPoliciesPassRegoTests(t *testing.T) {
	modules, err := LoadRuntimeModules()
	if err != nil {
		t.Fatalf("LoadRuntimeModules: %v", err)
	}
	for _, want := range []string{
		"lakehouse/platform.rego",
		"lakehouse/opa-bridge/trino/main.rego",
		"lakehouse/opa-bridge/lakekeeper/check.rego",
	} {
		if _, ok := modules[want]; !ok {
			t.Fatalf("LoadRuntimeModules missing %q", want)
		}
	}

	// Execute all *_test.rego tests via OPA's native Rego tester (equivalent to `opa test`).
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loader.AllRegos([]string{
		filepath.Join(dir, "platform.rego"),
		filepath.Join(dir, "platform_test.rego"),
	})
	if err != nil {
		t.Fatalf("load rego files: %v", err)
	}
	mods := loaded.ParsedModules()
	runner := tester.NewRunner().SetModules(mods)
	ch, err := runner.Run(context.Background(), mods)
	if err != nil {
		t.Fatalf("opa tester Run: %v", err)
	}
	var count int
	for res := range ch {
		count++
		if res.Error != nil {
			t.Errorf("%s.%s error: %v", res.Package, res.Name, res.Error)
		} else if res.Fail {
			t.Errorf("%s.%s failed", res.Package, res.Name)
		}
	}
	if count == 0 {
		t.Fatal("expected at least one opa test result")
	}
}
