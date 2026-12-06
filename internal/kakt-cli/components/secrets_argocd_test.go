package components

import "testing"

func TestArgoCDGitHubSecretUsername(t *testing.T) {
	secDefault := argoCDGitHubSecret("tok", "https://github.com/acme", "")
	if got := secDefault.StringData["username"]; got != "zero-ops-bot" {
		t.Fatalf("empty username gave %q, want %q", got, "zero-ops-bot")
	}

	secTrimmed := argoCDGitHubSecret("tok", "http://127.0.0.1:3000/kamarkat", " kamarkat ")
	if got := secTrimmed.StringData["username"]; got != "kamarkat" {
		t.Fatalf("explicit username gave %q, want %q", got, "kamarkat")
	}
}
