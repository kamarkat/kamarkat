//go:build windows

package vm

import (
	"fmt"
	"io/fs"
	"os/exec"
	"strconv"
	"strings"
)

func allocatedDiskBlocksBytes(info fs.FileInfo) int64 {
	return info.Size()
}

func detectHostRAMBytes() (int64, error) {
	out, err := exec.Command("powershell.exe", "-NoProfile", "-Command", "(Get-CimInstance Win32_ComputerSystem).TotalPhysicalMemory").Output()
	if err != nil {
		return 0, fmt.Errorf("query Win32_ComputerSystem TotalPhysicalMemory: %w", err)
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, err
	}
	return val, nil
}

func availableDiskBytes(dir string) (int64, error) {
	escaped := strings.ReplaceAll(dir, "'", "''")
	cmd := fmt.Sprintf("$item = Get-Item -LiteralPath '%s'; ($item.PSDrive.Free)", escaped)
	out, err := exec.Command("powershell.exe", "-NoProfile", "-Command", cmd).Output()
	if err != nil {
		return 0, fmt.Errorf("query free disk bytes for %s: %w", dir, err)
	}
	val, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		return 0, err
	}
	return val, nil
}
