package tenant

import "testing"

func TestRender_BoxRepoHostUserRoundTrip(t *testing.T) {
	spec := testSpec()
	spec.RepoHostUser = "kamarkat"

	dir := render(t, spec)
	decl, err := ReadBoxDecl(dir)
	if err != nil {
		t.Fatalf("ReadBoxDecl: %v", err)
	}
	if decl.RepoHostUser != "kamarkat" {
		t.Fatalf("decl.RepoHostUser = %q, want %q", decl.RepoHostUser, "kamarkat")
	}

	got := SpecFromDecl(decl)
	if got.RepoHostUser != "kamarkat" {
		t.Fatalf("SpecFromDecl RepoHostUser = %q, want %q", got.RepoHostUser, "kamarkat")
	}
}
