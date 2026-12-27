// Package atomicfile writes small files that must never appear
// half-written: bytes go to a temp file beside the target, mode
// 0600, then the rename swaps it in. Both credential files — the
// guildhall's tokens file and the daemon's node identity — hold
// bearer secrets, so 0600 is the only mode this package writes.
package atomicfile

import (
	"fmt"
	"os"
)

// Write replaces the file at path with b in one rename. The bytes
// are fsynced before the rename, so the rename commits real data:
// on a power loss mid-write the old file survives, and after the
// rename the new one is complete — ext4's delayed allocation would
// otherwise let a zero-length file surface after a rename that hit
// disk before its data did (review finding #3). The directory's own
// entry is fsynced after the rename, so the swap itself is durable
// too: a power loss right after the rename finds the new file, not
// the old one. The temp file is removed on every failure path.
func Write(path string, b []byte) error {
	return WriteMode(path, b, 0o600)
}

// WriteMode is Write with the file mode made explicit. The founder's
// catalog file is not a secret — an approval (#119) rewrites it with
// the mode it already had (0644 for a plain checkout), instead of
// stamping bearer-grade 0600 over a public document.
func WriteMode(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(dirOf(path), "tmp-*")
	if err != nil {
		return fmt.Errorf("atomicfile: temp file beside %s: %w", path, err)
	}
	return commit(tmp, b, mode, path)
}

// tempFile is the slice of *os.File commit drives. The real file
// satisfies it; tests inject a fake that fails at one stage each —
// stages no real filesystem call can be made to fail on demand.
type tempFile interface {
	Name() string
	Chmod(os.FileMode) error
	Write([]byte) (int, error)
	Sync() error
	Close() error
}

// commit runs the chmod-write-sync-close-rename sequence and the
// directory fsync that follows the rename. The deferred remove is
// the only cleanup path: after a successful rename it is a no-op,
// because the rename moved the file away.
func commit(tmp tempFile, b []byte, mode os.FileMode, path string) error {
	tmpName := tmp.Name()
	// The rename replaces the temp file whatever happens from here;
	// the only cleanup path is this deferred remove, a no-op after a
	// successful rename.
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return fmt.Errorf("atomicfile: chmod %s: %w", tmpName, err)
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return fmt.Errorf("atomicfile: write %s: %w", tmpName, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("atomicfile: fsync %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("atomicfile: close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("atomicfile: rename into %s: %w", path, err)
	}
	// The rename is atomic, but it is not durable until its directory
	// entry is: fsync the directory so a power loss after the rename
	// finds the new file rather than the old one. Best-effort, the
	// same care Restore takes on a restored ledger — a directory that
	// will not sync is a failing disk, and the rename has already
	// committed the data.
	if d, err := os.Open(dirOf(path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func dirOf(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			if i == 0 {
				return "/"
			}
			return path[:i]
		}
	}
	return "."
}
