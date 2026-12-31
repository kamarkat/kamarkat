//go:build !darwin

package emulator

// actorMemberGroups finds an Actor's processes by its root only in macOS host mode, the one host mode kakt runs
// (kagent_ateapi.go refuses any other); a Linux VM's Actors end with their VM (ADR-124).
func actorMemberGroups(string) []int { return nil }
