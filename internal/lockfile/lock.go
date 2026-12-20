// Package lockfile is the credential stores' cross-process write
// lock: the member-key and serving-token files gained a second
// writer when #157 moved the mint member-side (the guildhall's HTTP
// handlers join the guildhall CLI at the same file), and
// atomicfile's temp-plus-rename is atomic per write but not
// serialized across writers — two read-modify-write mints racing
// would silently drop one credential whose plaintext is already in
// someone's hand.
//
// The lock lives on a dedicated neighbor file, <path>.lock, never
// on the store itself: atomicfile's save swaps the store's inode on
// every write, so a lock held on the store file would guard an
// inode the next writer no longer opens — mutual exclusion that
// silently fails exactly when it matters. A sidecar is created
// once and renamed never, so every writer's flock lands on the
// same inode. Readers never lock — atomicfile's rename means a
// concurrent read sees the old file or the new one, never a
// half-written one.
package lockfile

import (
	"os"
	"syscall"
)

// Exclusive runs fn while holding an exclusive advisory lock on
// path's sidecar (<path>.lock, created 0600 — the lock rides
// beside the file it guards and holds no secrets). The fd stays
// open for the lock's life; closing it releases the lock,
// including on process death, so a crashed writer cannot wedge the
// store.
func Exclusive(path string, fn func() error) error {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}
