//go:build darwin

package vm

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

func detectHostRAMBytes() (int64, error) {
	out, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return 0, fmt.Errorf("sysctl -n hw.memsize: %w", err)
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse hw.memsize %q: %w", strings.TrimSpace(string(out)), err)
	}
	return val, nil
}
