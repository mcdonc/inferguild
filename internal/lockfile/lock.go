// Package lockfile is the credential stores' cross-process write
// lock: the member-token and api-key files gained a second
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
// once and renamed never, so every writer locks the same file.
// Readers never lock — atomicfile's rename means a concurrent read
// sees the old file or the new one, never a half-written one.
package lockfile

import "os"

// Exclusive runs fn while holding an exclusive advisory lock on
// path's sidecar (<path>.lock, created 0666 — the lock sits beside
// the file it guards and holds no secrets, and a shared-store
// deployment (#174) opens the same lock from two accounts: the
// daemon's and the operator's). The best-effort chmod pins 0666
// whatever the creator's umask did; only the file's owner can
// apply it, and the NixOS module's prestart normalizes the rest.
// On Windows the chmod is inert and the two-account shape costs
// more: opening the sidecar demands write access through the
// file's ACL, os.Chmod cannot grant that, and a shared store there
// needs both accounts granted write on the sidecar by hand. The
// fd stays open for the lock's life; closing it releases the lock,
// including on process death, so a crashed writer cannot wedge the
// store.
func Exclusive(path string, fn func() error) error {
	lockPath := path + ".lock"
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o666)
	if err != nil {
		return err
	}
	_ = os.Chmod(lockPath, 0o666)
	defer f.Close()
	if err := lock(f); err != nil {
		return err
	}
	defer func() { _ = unlock(f) }()
	return fn()
}
