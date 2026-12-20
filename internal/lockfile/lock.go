// Package lockfile is the credential stores' cross-process write
// lock: the member-key and serving-token files gained a second
// writer when #157 moved the mint member-side (the guildhall's HTTP
// handlers join the guildhall CLI at the same file), and
// atomicfile's temp-plus-rename is atomic per write but not
// serialized across writers — two read-modify-write mints racing
// would silently drop one credential whose plaintext is already in
// someone's hand. An advisory flock on the store file itself,
// held across load, mutate, and save, closes that window: every
// writer takes it, so the last writer sees the first one's entry.
// Readers never lock — atomicfile's rename means a concurrent read
// sees the old file or the new one, never a half-written one.
package lockfile

import (
	"os"
	"syscall"
)

// Exclusive runs fn while holding an exclusive advisory lock on
// path (created 0600 when missing — the lock rides beside the file
// it guards and holds no secrets). The fd stays open for the
// lock's life; closing it releases the lock, including on process
// death, so a crashed writer cannot wedge the store.
func Exclusive(path string, fn func() error) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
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
