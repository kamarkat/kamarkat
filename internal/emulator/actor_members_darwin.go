//go:build darwin

package emulator

import (
	"bytes"
	"encoding/binary"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// actorMemberGroups is the process group of every process whose environment names rootfs as its Actor's root,
// whatever its parent is now. Every process of a host-mode Actor inherits KAKT_ACTOR_ROOT, so this is the Actor's
// boundary the way a pod's cgroup is: a process re-parented to init after its parent died (a dev server whose
// supervisor was killed) is still found, where a walk of the Actor's process tree no longer reaches it.
//
// The environment is read with kern.procargs2, which keeps a process's arguments apart from its environment: a
// process that only names the Actor's root on its command line is not one of its processes.
func actorMemberGroups(rootfs string) []int {
	out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=").Output()
	if err != nil {
		return nil
	}
	want := "KAKT_ACTOR_ROOT=" + rootfs
	seen := map[int]bool{}
	var groups []int
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		pgid, e2 := strconv.Atoi(f[1])
		if e1 != nil || e2 != nil || pgid <= 1 || seen[pgid] {
			continue
		}
		if environHas(pid, want) {
			seen[pgid] = true
			groups = append(groups, pgid)
		}
	}
	return groups
}

// environHas reports whether the environment of pid holds the entry want exactly.
func environHas(pid int, want string) bool {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) < 4 {
		return false
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4]))
	rest := raw[4:]
	// The executable's path, then the NUL padding after it.
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return false
	}
	rest = rest[i:]
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	// argc arguments, then the environment, each NUL-terminated; an empty string ends the environment.
	for n := 0; len(rest) > 0; n++ {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			j = len(rest)
		}
		entry := string(rest[:j])
		if n >= argc {
			if entry == "" {
				return false
			}
			if entry == want {
				return true
			}
		}
		if j == len(rest) {
			return false
		}
		rest = rest[j+1:]
	}
	return false
}
