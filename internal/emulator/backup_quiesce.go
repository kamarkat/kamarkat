package emulator

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// writerDrain lets versitygw finish requests it had fully received when their
// senders were suspended, before versitygw itself is suspended.
const writerDrain = 500 * time.Millisecond

// writerGroups returns the process group of every supervised process that
// originates durable writes: app and sandbox pods (envtest), apps[] (k3s), and
// the host kagent controller and Actors.
func (e *Emulator) writerGroups() []int {
	var groups []int
	add := func(pgid int) {
		if pgid > 1 {
			groups = append(groups, pgid)
		}
	}
	if r := e.PodRunner; r != nil {
		r.mu.Lock()
		for _, p := range r.procs {
			add(p.pgid)
		}
		r.mu.Unlock()
	}
	if s := e.Apps; s != nil {
		s.mu.Lock()
		for _, p := range s.procs {
			if !p.HasExited {
				add(p.PGID)
			}
		}
		s.mu.Unlock()
	}
	if k := e.Kagent; k != nil {
		k.procsMu.Lock()
		for _, p := range k.procs {
			if p != nil && p.cmd != nil && p.cmd.Process != nil {
				add(p.cmd.Process.Pid)
			}
		}
		k.procsMu.Unlock()
		if b := k.bridge; b != nil {
			b.mu.Lock()
			for _, a := range b.actors {
				if a.Proc.running() {
					add(a.Proc.pgid)
				}
			}
			b.mu.Unlock()
		}
	}
	return groups
}

// quiesceWriters holds the ADR-125 §1 write barrier. Writers are suspended with
// SIGSTOP rather than stopped, so in-memory work survives the backup, and then
// the metrics store, Gitea and versitygw are suspended so their files hold still and writers the emulator does not own (in-cluster Actors
// on substrate: k3s) cannot change objects either. PostgreSQL keeps running.
// The caller must always call resume.
func (e *Emulator) quiesceWriters(ctx context.Context) (resume func(), err error) {
	e.lifecycleMu.Lock()
	e.snapMu.Lock()
	var suspended []int
	resume = func() {
		for i := len(suspended) - 1; i >= 0; i-- {
			_ = syscall.Kill(-suspended[i], syscall.SIGCONT)
		}
		e.snapMu.Unlock()
		e.lifecycleMu.Unlock()
	}
	suspend := func(pgid int) error {
		if pgid <= 1 {
			return fmt.Errorf("a supervised process has no process group")
		}
		if kErr := syscall.Kill(-pgid, syscall.SIGSTOP); kErr != nil {
			if errors.Is(kErr, syscall.ESRCH) {
				return nil // exited on its own
			}
			return fmt.Errorf("suspending process group %d: %w", pgid, kErr)
		}
		suspended = append(suspended, pgid)
		return nil
	}
	for _, pgid := range e.writerGroups() {
		if err := suspend(pgid); err != nil {
			return resume, err
		}
	}
	select {
	case <-ctx.Done():
		return resume, ctx.Err()
	case <-time.After(writerDrain):
	}
	if o := e.Observability; o != nil {
		if err := o.flushStore(ctx); err != nil {
			return resume, err
		}
		if err := suspend(o.storeProcess()); err != nil {
			return resume, err
		}
	}
	if pgid := e.Gitea.processGroup(); pgid != 0 {
		if err := suspend(pgid); err != nil {
			return resume, err
		}
	}
	if e.S3 != nil && e.S3.proc != nil && e.S3.proc.cmd != nil && e.S3.proc.cmd.Process != nil {
		if err := suspend(e.S3.proc.cmd.Process.Pid); err != nil {
			return resume, err
		}
	}
	return resume, nil
}

// captureEtcd copies the envtest control plane's data directory while etcd is
// suspended. The copy equals what a killed etcd leaves, which it recovers from.
func captureEtcd(dataDir, dst string) error {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return fmt.Errorf("finding etcd: %w", err)
	}
	pid := 0
	for _, line := range strings.Split(string(out), "\n") {
		if strings.Contains(line+" ", "--data-dir="+dataDir+" ") {
			if pid, err = strconv.Atoi(strings.Fields(line)[0]); err != nil {
				return fmt.Errorf("finding etcd: %w", err)
			}
			break
		}
	}
	if pid <= 1 {
		return fmt.Errorf("no running etcd serves %s", dataDir)
	}
	if err := syscall.Kill(pid, syscall.SIGSTOP); err != nil {
		return fmt.Errorf("suspending etcd: %w", err)
	}
	defer func() { _ = syscall.Kill(pid, syscall.SIGCONT) }()
	if err := copyDir(dataDir, dst); err != nil {
		return fmt.Errorf("copying etcd data: %w", err)
	}
	return nil
}

// rebaseAteapiPath re-roots an Actor path persisted under another stateDir onto
// this instance's ateapi directory, so restored Actors resolve on a new machine.
func rebaseAteapiPath(base, p string) string {
	marker := string(filepath.Separator) + filepath.Join("kagent", "ateapi") + string(filepath.Separator)
	if i := strings.LastIndex(p, marker); i >= 0 {
		return filepath.Join(base, p[i+len(marker):])
	}
	return p
}
