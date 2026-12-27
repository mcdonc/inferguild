//go:build !windows

package lockfile

import (
	"os"
	"syscall"
)

// lock takes an exclusive flock on the sidecar. The call blocks
// until the current holder releases; the semantics are the ones
// Exclusive documents.
func lock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

// unlock drops the flock. Exclusive's deferred close would release
// it anyway; the explicit drop keeps the release and the close
// from racing the next writer's open on the same path.
func unlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}
