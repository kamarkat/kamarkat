package components

import "testing"

func TestRepoServerProbeNeedsUpdate(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want bool
	}{
		{name: "both 1s default", raw: "1,1", want: true},
		{name: "one below 10s", raw: "10,1", want: true},
		{name: "missing readiness", raw: "10,", want: true},
		{name: "empty", raw: "", want: true},
		{name: "non numeric", raw: "abc,10", want: true},
		{name: "both at floor", raw: "10,10", want: false},
		{name: "above floor", raw: "15,12", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := repoServerProbeNeedsUpdate(tc.raw); got != tc.want {
				t.Fatalf("repoServerProbeNeedsUpdate(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}
