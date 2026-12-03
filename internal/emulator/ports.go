package emulator

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var unsafeInstanceChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// ListenAvailablePort binds host:<preferred>, stepping upward through up to 256
// consecutive ports when preferred is busy or in reserved, and falling back to
// an ephemeral :0 port if the entire range is occupied. Each port bump logs an
// informational message matching "info port <busy> is already in use. trying <next> instead".
func ListenAvailablePort(host string, preferred int, reserved map[int]bool, logOut io.Writer) (net.Listener, int, error) {
	if host == "" {
		host = "127.0.0.1"
	}
	if preferred <= 0 {
		ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
		if err != nil {
			return nil, 0, err
		}
		return ln, ln.Addr().(*net.TCPAddr).Port, nil
	}

	const maxScan = 256
	for offset := 0; offset < maxScan; offset++ {
		port := preferred + offset
		if reserved != nil && reserved[port] {
			if logOut != nil {
				fmt.Fprintf(logOut, "info port %d is already in use. trying %d instead\n", port, port+1)
			}
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, port))
		if err == nil {
			return ln, port, nil
		}
		if offset+1 < maxScan && logOut != nil {
			fmt.Fprintf(logOut, "info port %d is already in use. trying %d instead\n", port, port+1)
		}
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, 0, err
	}
	actual := ln.Addr().(*net.TCPAddr).Port
	if logOut != nil {
		fmt.Fprintf(logOut, "info ports %d-%d are busy. using ephemeral port %d instead\n", preferred, preferred+maxScan-1, actual)
	}
	return ln, actual, nil
}

// FindAvailablePort probes starting at preferred and returns the first open TCP
// port on 127.0.0.1 that is not already in reserved.
func FindAvailablePort(preferred int, reserved map[int]bool, logOut io.Writer) (int, error) {
	ln, port, err := ListenAvailablePort("127.0.0.1", preferred, reserved, logOut)
	if err != nil {
		return 0, err
	}
	_ = ln.Close()
	return port, nil
}

// ResolveNamedPorts resolves a map of env-var name -> preferred port to open,
// collision-free TCP ports on 127.0.0.1.
func ResolveNamedPorts(requested map[string]int, logOut io.Writer) (map[string]int, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	keys := make([]string, 0, len(requested))
	for k := range requested {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	reserved := make(map[int]bool, len(requested))
	resolved := make(map[string]int, len(requested))
	for _, k := range keys {
		p, err := FindAvailablePort(requested[k], reserved, logOut)
		if err != nil {
			return nil, fmt.Errorf("resolving port %s (preferred %d): %w", k, requested[k], err)
		}
		reserved[p] = true
		resolved[k] = p
	}
	return resolved, nil
}

// DetectWorktreeName detects if dir is inside a linked git worktree (.git file)
// and returns a deterministic instance name unique to that worktree path.
// If dir is not inside a linked worktree, it returns "".
func DetectWorktreeName(dir string) string {
	root, isLinked := findLinkedGitWorktreeRoot(dir)
	if !isLinked || root == "" {
		return ""
	}
	return WorktreeInstanceName(root)
}

// WorktreeInstanceName builds a stable, filesystem-safe instance name for any
// workspace/worktree directory path.
func WorktreeInstanceName(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	if realPath, err := filepath.EvalSymlinks(abs); err == nil {
		abs = realPath
	}
	base := strings.ToLower(filepath.Base(abs))
	base = strings.Trim(unsafeInstanceChars.ReplaceAllString(base, "-"), "-")
	if base == "" {
		base = "repo"
	}
	if len(base) > 20 {
		base = base[:20]
	}
	sum := sha256.Sum256([]byte(abs))
	return fmt.Sprintf("wt-%s-%s", base, hex.EncodeToString(sum[:])[:8])
}

func findLinkedGitWorktreeRoot(startDir string) (string, bool) {
	if startDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", false
		}
		startDir = wd
	}
	cur, err := filepath.Abs(startDir)
	if err != nil {
		return "", false
	}
	for {
		dotGit := filepath.Join(cur, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			// Linked worktrees created via `git worktree add` have a regular `.git` file
			// pointing to the main repo's worktrees dir rather than a `.git` directory.
			if !info.IsDir() {
				return cur, true
			}
			return cur, false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}
