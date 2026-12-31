//go:build !darwin

package emulator

import "os"

// cloneSnapshotFile copies one file of an Actor's data into a snapshot, or a snapshot's back into the Actor.
func cloneSnapshotFile(src, dst string, mode os.FileMode) error {
	return copyFile(src, dst, mode)
}
