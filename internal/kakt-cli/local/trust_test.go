package local

import (
	"strings"
	"testing"
)

func TestRenderPFRules(t *testing.T) {
	if got := RenderPFRules(80, 443); got != "" {
		t.Fatalf("standard 80/443 should emit no rules, got %q", got)
	}

	got := RenderPFRules(18080, 18443)
	want80 := "rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 80 -> 127.0.0.1 port 18080\n"
	want443 := "rdr pass on lo0 inet proto tcp from any to 127.0.0.1 port 443 -> 127.0.0.1 port 18443\n"
	if !strings.Contains(got, want80) {
		t.Errorf("missing port 80 rule in %q", got)
	}
	if !strings.Contains(got, want443) {
		t.Errorf("missing port 443 rule in %q", got)
	}

	onlyHTTPS := RenderPFRules(80, 18443)
	if strings.Contains(onlyHTTPS, "port 80 ") {
		t.Errorf("unexpected port 80 rule in %q", onlyHTTPS)
	}
	if !strings.Contains(onlyHTTPS, want443) {
		t.Errorf("missing port 443 rule in %q", onlyHTTPS)
	}
}
