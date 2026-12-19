package vm

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

func sshBlockMarkers(instanceName string) (begin, end string) {
	inst := InstanceName(instanceName)
	return fmt.Sprintf("# BEGIN KAMARKAT KAKT-VM %s", inst), fmt.Sprintf("# END KAMARKAT KAKT-VM %s", inst)
}

// EnsureSSHConfigInclude inserts or updates a delimited Include block in sshConfigPath
// pointing at `<limaHome>/kakt-<name>/ssh.config`. If a conflicting `Host lima-kakt-<name>`
// exists outside the managed block, it returns SSHConfigConflict.
func EnsureSSHConfigInclude(sshConfigPath, limaHome, name string) error {
	if strings.TrimSpace(sshConfigPath) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		sshConfigPath = filepath.Join(home, ".ssh", "config")
	}
	if err := os.MkdirAll(filepath.Dir(sshConfigPath), 0o700); err != nil {
		return err
	}
	existing := ""
	if raw, err := os.ReadFile(sshConfigPath); err == nil {
		existing = string(raw)
	} else if !os.IsNotExist(err) {
		return err
	}

	beginMarker, endMarker := sshBlockMarkers(name)
	outside := stripManagedBlock(existing, beginMarker, endMarker)
	targetHost := SSHHostName(name)
	if hasConflictingHostAlias(outside, targetHost) {
		return NewRefusal(
			RefusalSSHConfigConflict,
			fmt.Sprintf("pre-existing unmanaged Host %q entry found in %s", targetHost, sshConfigPath),
		)
	}

	instDir := filepath.Join(limaHome, InstanceName(name))
	includeLine := fmt.Sprintf("Include %s", filepath.Join(instDir, "ssh.config"))
	managedBlock := strings.Join([]string{beginMarker, includeLine, endMarker}, "\n")

	var updated string
	if strings.TrimSpace(outside) == "" {
		updated = managedBlock + "\n"
	} else {
		updated = managedBlock + "\n\n" + strings.TrimLeft(outside, "\r\n")
		if !strings.HasSuffix(updated, "\n") {
			updated += "\n"
		}
	}
	return os.WriteFile(sshConfigPath, []byte(updated), 0o600)
}

// RemoveSSHConfigInclude removes the delimited managed block for name from sshConfigPath.
func RemoveSSHConfigInclude(sshConfigPath, name string) error {
	if strings.TrimSpace(sshConfigPath) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		sshConfigPath = filepath.Join(home, ".ssh", "config")
	}
	raw, err := os.ReadFile(sshConfigPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	beginMarker, endMarker := sshBlockMarkers(name)
	cleaned := stripManagedBlock(string(raw), beginMarker, endMarker)
	cleaned = strings.TrimLeft(cleaned, "\r\n")
	if cleaned != "" && !strings.HasSuffix(cleaned, "\n") {
		cleaned += "\n"
	}
	return os.WriteFile(sshConfigPath, []byte(cleaned), 0o600)
}

func stripManagedBlock(content, beginMarker, endMarker string) string {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if trimmed == beginMarker {
			inBlock = true
			continue
		}
		if inBlock {
			if trimmed == endMarker {
				inBlock = false
			}
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

var hostDirectiveRe = regexp.MustCompile(`(?i)^\s*Host\s+(.+?)\s*(?:#.*)?$`)

func hasConflictingHostAlias(content, targetHost string) bool {
	for _, ln := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		m := hostDirectiveRe.FindStringSubmatch(ln)
		if m == nil {
			continue
		}
		for _, tok := range strings.Fields(m[1]) {
			if tok == targetHost {
				return true
			}
		}
	}
	return false
}
