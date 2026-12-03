package local

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// InstanceLock provides an exclusive per-instance file lock so concurrent
// `kakt local` commands for the same instance never race while distinct instances
// run in parallel.
type InstanceLock struct {
	file *os.File
	path string
}

// AcquireLock opens and locks `<instanceDir>/lock` non-blockingly.
func AcquireLock(instanceDir string) (*InstanceLock, error) {
	if err := os.MkdirAll(instanceDir, 0o700); err != nil {
		return nil, fmt.Errorf("create instance directory: %w", err)
	}
	lockPath := filepath.Join(instanceDir, "lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another `kakt local` operation is already running for this instance (%s): %w", lockPath, err)
	}
	return &InstanceLock{file: f, path: lockPath}, nil
}

// Release unlocks and closes the lock file.
func (l *InstanceLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}
