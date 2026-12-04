package tenant

import (
	"bufio"
	"bytes"
	"github.com/kamarkat/kamarkat/internal/kakt-cli/versions"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A managed cluster's template declares no platform chart, and must not start
// declaring one again.
//
// It used to: templates/workload-cluster/bundle.yaml was an Application named
// <cluster>-platform that pulled the environment-manager chart with the managed
// cluster as its destination. Two things were wrong with it, and the second is
// why this test asserts absence rather than correctness.
//
// Nothing ever applied it. It was hydrated into registry/clusters/<cluster>/, and
// no Application covers that path -- the management cluster's root applies its
// OWN directory with recurse: false -- so the object was in git on every box and
// on no cluster.
//
// And it could not have worked where it was aimed. environment-manager renders
// ApplicationSets; a managed cluster runs Argo CD core, which is repo-server and
// application-controller with no ApplicationSet controller, so the objects would
// have landed somewhere nothing expands them. What installs the platform on a
// managed cluster is the hub's own boundary ApplicationSets, selecting it by the
// `spoke-type: pool` label the SpokePool composition writes onto its Argo CD
// cluster Secret.
//
// The management cluster's own bundleVersion contract is asserted by
// TestDevelopmentModeLeavesTheReleasedDeclarationIntact below.
func TestWorkloadClusterTemplateDeclaresNoPlatformChart(t *testing.T) {
	root := repoRootForTest(t)
	dir := filepath.Join(root, "manifests", "tenants", "gitops-template", "templates", "workload-cluster")

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		var app struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Sources []struct {
					Chart string `yaml:"chart"`
				} `yaml:"sources"`
				Source struct {
					Chart string `yaml:"chart"`
				} `yaml:"source"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal(raw, &app); err != nil {
			t.Fatalf("%s: parse: %v", e.Name(), err)
		}
		if app.Kind != "Application" {
			continue
		}
		charts := []string{app.Spec.Source.Chart}
		for _, src := range app.Spec.Sources {
			charts = append(charts, src.Chart)
		}
		for _, chart := range charts {
			if chart != "" {
				t.Errorf("%s declares chart %q: a managed cluster has no ApplicationSet "+
					"controller to render it, and nothing applies an Application left in "+
					"the cluster's own directory", e.Name(), chart)
			}
		}
	}
}

// Renovate must move both in one match. Two managers, or one that sees only
// targetRevision, would promote the chart and leave the version it was told behind.
func TestRenovatePromotesBothVersionsTogether(t *testing.T) {
	root := repoRootForTest(t)
	raw, err := os.ReadFile(filepath.Join(root,
		"manifests", "tenants", "gitops-template", "renovate.json"))
	if err != nil {
		t.Fatalf("read renovate.json: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, "bundleVersion") {
		t.Error("renovate.json does not mention bundleVersion, so a promotion would " +
			"move targetRevision and leave the chart believing it is the old version")
	}
}

// The escrow credential is all three or none.
//
// hub-operator reads all four escrow values from one Secret. Three of four produces an operator that attempts a backup on every
// reconcile and fails -- an escrow that appears to exist and does not work, which
// is worse than one that is plainly absent.
func TestEscrowCredentialIsCompleteOrAbsent(t *testing.T) {
	cases := []struct {
		name string
		s    Secrets
		want bool
	}{
		{"all four", Secrets{EscrowURL: "u", EscrowClientID: "i", EscrowClientSecret: "s", EscrowProjectID: "p"}, true},
		{"none", Secrets{}, false},
		{"missing project", Secrets{EscrowURL: "u", EscrowClientID: "i", EscrowClientSecret: "s"}, false},
		{"missing secret", Secrets{EscrowURL: "u", EscrowClientID: "i", EscrowProjectID: "p"}, false},
		{"whitespace only", Secrets{EscrowURL: " ", EscrowClientID: " ", EscrowClientSecret: " ", EscrowProjectID: " "}, false},
	}
	for _, tc := range cases {
		if got := tc.s.hasEscrow(); got != tc.want {
			t.Errorf("%s: hasEscrow() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A box without an escrow must be told what it gives up. It bootstraps and runs
// either way, so nothing else will ever mention it -- and the moment it matters is
// the moment it can no longer be added.
func TestHandoverNamesTheMissingEscrow(t *testing.T) {
	spec := Spec{TenantID: "acme", GitOrg: "acme-inc", Provider: "hetzner", BundleVersion: "0.1.16"}
	complete := Secrets{ProviderToken: "a", GitopsToken: "b"}

	var buf bytes.Buffer
	HandoverInstructions(spec, complete, bufio.NewWriter(&buf))
	if !strings.Contains(buf.String(), "ESCROW_PROVIDER_URL") {
		t.Errorf("a box with no escrow is not told so:\n%s", buf.String())
	}

	buf.Reset()
	withEscrow := complete
	withEscrow.EscrowURL, withEscrow.EscrowClientID = "u", "i"
	withEscrow.EscrowClientSecret, withEscrow.EscrowProjectID = "s", "p"
	HandoverInstructions(spec, withEscrow, bufio.NewWriter(&buf))
	if strings.Contains(buf.String(), "This box has no escrow") {
		t.Errorf("a box that has an escrow is told it does not:\n%s", buf.String())
	}
}

// A box is not dispatched without an escrow (ADR-076).
//
// Required rather than warned about: a box without one behaves identically for
// months, and the difference appears on the day the cluster is gone -- at which
// point the escrow can no longer be added and every secret the platform managed
// for that tenant is unrecoverable.
func TestScaffoldRefusesABoxWithNoEscrow(t *testing.T) {
	none := Secrets{ProviderToken: "a", GitopsToken: "b"}
	err := none.RequireEscrow()
	if err == nil {
		t.Fatal("a box with no escrow was accepted")
	}
	// The refusal has to be actionable, not just correct.
	for _, want := range []string{"app.infisical.com", "--escrow-url", "--escrow-project-id"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q:\n%s", want, err)
		}
	}

	complete := none
	complete.EscrowURL, complete.EscrowClientID = "https://app.infisical.com", "i"
	complete.EscrowClientSecret, complete.EscrowProjectID = "s", "p"
	if err := complete.RequireEscrow(); err != nil {
		t.Errorf("a box with a complete escrow was refused: %v", err)
	}
}

// A released box's declaration must not change because a development mode exists.
//
// The chart source became a rendered block so a development box could name the
// platform's repository instead of the registry (ADR-068). That is a new shape for
// a case tenants never run, and it must leave the case they do run byte-identical
// in every respect the workflow and Renovate depend on.
func TestDevelopmentModeLeavesTheReleasedDeclarationIntact(t *testing.T) {
	released := Spec{
		TenantID: "acme", GitOrg: "acme-inc", ClusterName: "acme-hub",
		BundleVersion: "0.1.16", BundleRegistry: "ghcr.io/kamarkat/charts",
		PlatformRepoURL: "https://github.com/kamarkat/kamarkat",
	}

	src := released.chartSource()
	for _, want := range []string{
		"repoURL: ghcr.io/kamarkat/charts", // the registry, scheme-less
		"chart: environment-manager",       // a chart source, not a path
		"targetRevision: 0.1.16",
		"- name: bundleVersion", // the chart is told what it is
		`value: "0.1.16"`,       // and told the same version it pulls
		"$values/registry/clusters/acme-hub/values.yaml",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the released chart source no longer contains %q:\n%s", want, src)
		}
	}
	if strings.Contains(src, "path:") {
		t.Errorf("the released source names a git path, which makes it a git source:\n%s", src)
	}

	// Local digest-pinned bundle uses native oci://<registry>/environment-manager
	// with path: . and targetRevision: sha256:... plus per-chart chartDigests parameters.
	local := released
	local.BundleVersion = "0.0.0-dev.12345678"
	local.BundleRegistry = "kakt-local-registry-default:5000/charts"
	local.ChartDigests = map[string]string{
		"environment-manager": "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"platform":            "sha256:2222222222222222222222222222222222222222222222222222222222222222",
	}
	ls := local.chartSource()
	for _, want := range []string{
		"repoURL: oci://kakt-local-registry-default:5000/charts/environment-manager",
		"path: .",
		"targetRevision: sha256:1111111111111111111111111111111111111111111111111111111111111111",
		"- name: chartDigests.platform",
		`value: "sha256:2222222222222222222222222222222222222222222222222222222222222222"`,
	} {
		if !strings.Contains(ls, want) {
			t.Errorf("digest-pinned source missing %q:\n%s", want, ls)
		}
	}
	if strings.Contains(ls, "chart: environment-manager") {
		t.Errorf("digest-pinned source must omit chart: field so ArgoCD fetches native OCI digest:\n%s", ls)
	}
}

// Raw-Git "development" mode is retired: boxes must name a packaged OCI bundle
// version, and local development boxes persist ChartDigests across BoxDecl.
func TestRawGitDevelopmentModeIsRetiredAndDigestsRoundTrip(t *testing.T) {
	s := testSpec()
	s.BundleVersion = versions.DevelopmentBundle
	if err := s.Validate(); err == nil {
		t.Fatal("raw-Git development mode should be rejected by Validate")
	}

	s.BundleVersion = "0.0.0-dev.abcd1234.dirty"
	s.BundleRegistry = "kakt-local-registry-default:5000/charts"
	s.ChartDigests = map[string]string{
		"environment-manager": "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"platform":            "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	if err := s.Validate(); err != nil {
		t.Fatalf("digest-pinned dev box Validate: %v", err)
	}

	dst := render(t, s)
	decl, err := ReadBoxDecl(dst)
	if err != nil {
		t.Fatalf("ReadBoxDecl: %v", err)
	}
	if decl.ChartDigests["platform"] != s.ChartDigests["platform"] {
		t.Errorf("ReadBoxDecl lost ChartDigests.platform: got %q", decl.ChartDigests["platform"])
	}
	roundTrip := SpecFromDecl(decl)
	if roundTrip.ChartDigests["environment-manager"] != s.ChartDigests["environment-manager"] {
		t.Errorf("SpecFromDecl lost ChartDigests.environment-manager: got %q", roundTrip.ChartDigests["environment-manager"])
	}
	vals := read(t, dst, "registry", "clusters", s.ClusterName, "values.yaml")
	if !strings.Contains(vals, "environmentRevision: 0.0.0-dev.abcd1234.dirty") {
		t.Errorf("cluster values.yaml should pin environmentRevision to BundleVersion, got:\n%s", vals)
	}
}
