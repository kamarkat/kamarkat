//go:build darwin

package emulator

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// cloneSnapshotFile copies one file of an Actor's data into a snapshot, or a snapshot's back into the Actor, as an APFS
// clone: copy-on-write, so a snapshot or a revert takes no time and no space until a file changes, as Substrate's
// snapshots do. Both sides live under the instance's state directory, on one volume.
func cloneSnapshotFile(src, dst string, _ os.FileMode) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err != nil {
		return fmt.Errorf("cloning %s to %s: %w", src, dst, err)
	}
	return nil
}
