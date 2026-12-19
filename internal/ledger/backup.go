// Backup, restore, and retention (issue #56): the ledger is money,
// so it survives disk death. The snapshot is SQLite's own VACUUM
// INTO — the boring choice, and the right one: one consistent copy
// of the whole database in a plain SQLite file, correct even while
// writers append (VACUUM INTO reads a point-in-time image; a torn
// transaction is impossible), WAL-safe, and needing no extra daemon.
// The restore path is tested for real: the guildhall's restore drill
// (TestRestoreDrill) seeds a store, snapshots it, restores it, and
// serves from the copy, because a backup that has never been
// restored is a rumor, not a backup.
package ledger

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// snapshotPrefix and snapshotSuffix frame the fixed-width UTC
// timestamp in a snapshot's name: ledger-20250101T000000.000000000Z.db.
// The width makes lexicographic order time order, which is what
// retention's "newest N" and the drill's "latest snapshot" read.
const (
	snapshotPrefix = "ledger-"
	snapshotSuffix = ".db"
	snapshotLayout = "20060102T150405.000000000Z"
)

// now is the snapshot clock, a variable so tests can pin it — the
// collision test steps the clock backwards on purpose.
var now = func() time.Time { return time.Now() }

// snapshotName is a snapshot's file name: prefix, fixed-width UTC
// timestamp, suffix.
func snapshotName(t time.Time) string {
	return snapshotPrefix + t.UTC().Format(snapshotLayout) + snapshotSuffix
}

// Snapshot writes a consistent copy of the store into dir and
// returns its path. VACUUM INTO refuses an existing target, so the
// nanosecond timestamp keeps two snapshots distinct as well as
// ordered. A name collision (a clock stepped backwards — NTP
// corrections and VM restores both do it) is refused before the
// Exec, so a failed snapshot can never delete the snapshot already
// sitting at that name: the only file this call ever removes is one
// its own failed VACUUM INTO created. The store's write lock is
// held for the duration: the snapshot serializes behind the
// appends, the same discipline as every write.
func (s *Store) Snapshot(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf(
			"ledger: snapshot needs a directory, not an empty string",
		)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return "", fmt.Errorf("ledger: snapshot dir %s: %w", dir, err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("ledger: snapshot dir %s is not a directory", dir)
	}
	dest := filepath.Join(dir, snapshotName(now()))
	if _, err := os.Stat(dest); err == nil {
		return "", fmt.Errorf(
			"ledger: snapshot %s: the name is taken (a clock stepped backwards?) — "+
				"the file there is left alone",
			dest,
		)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("ledger: snapshot %s: %w", dest, err)
	}
	s.mu.Lock()
	_, err = s.db.Exec("VACUUM INTO ?", dest)
	s.mu.Unlock()
	if err != nil {
		// The name was free when we started, so whatever sits there
		// now is this call's partial output — safe to remove.
		_ = os.Remove(dest)
		return "", fmt.Errorf("ledger: snapshot %s: %w", dest, err)
	}
	return dest, nil
}

// Restore rebuilds a ledger store at dest from a snapshot file. The
// destination must not exist: a restore over a live store is
// exactly the mistake the drill's empty-data-dir step exists to
// catch, and the store refuses to perform it silently. The copy is
// verified by opening it as a store — pragmas checked, migrations
// brought current, the append-only triggers present — so Restore
// never reports success on a file that would not boot. The mode is
// 0600: the file is money.
func Restore(snapshot, dest string) error {
	if snapshot == "" || dest == "" {
		return fmt.Errorf(
			"ledger: restore needs a snapshot and a destination, not empty strings",
		)
	}
	if snapshot == dest {
		return fmt.Errorf(
			"ledger: restore %s: the snapshot and the destination are the same file",
			dest,
		)
	}
	if _, err := os.Stat(snapshot); err != nil {
		return fmt.Errorf("ledger: restore %s: %w", snapshot, err)
	}
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf(
			"ledger: restore %s: the destination exists — a restore goes into an "+
				"empty path, never over a store",
			dest,
		)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("ledger: restore destination %s: %w", dest, err)
	}
	src, err := os.Open(snapshot)
	if err != nil {
		return fmt.Errorf("ledger: restore %s: %w", snapshot, err)
	}
	defer src.Close()
	dst, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("ledger: restore destination %s: %w", dest, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		_ = os.Remove(dest)
		return fmt.Errorf("ledger: restore %s → %s: %w", snapshot, dest, err)
	}
	if err := dst.Sync(); err != nil {
		dst.Close()
		_ = os.Remove(dest)
		return fmt.Errorf(
			"ledger: restore %s → %s: sync: %w",
			snapshot,
			dest,
			err,
		)
	}
	if err := dst.Close(); err != nil {
		_ = os.Remove(dest)
		return fmt.Errorf(
			"ledger: restore %s → %s: close: %w",
			snapshot,
			dest,
			err,
		)
	}
	// The verify: the copy must open as this store. On a foreign or
	// truncated file Open fails, and the unusable copy is removed —
	// the drill fails loudly, never "restored" into a store that
	// cannot boot. Open also brings the copy's schema current, so a
	// snapshot from an older store version is migrated here, at
	// restore time — a deliberate choice, and one to revisit before
	// any future migration that destroys data.
	s, err := Open(dest)
	if err != nil {
		_ = os.Remove(dest)
		return fmt.Errorf(
			"ledger: restore %s → %s: the copy is not a usable ledger store: %w",
			snapshot,
			dest,
			err,
		)
	}
	if err := s.Close(); err != nil {
		return fmt.Errorf("ledger: restore %s → %s: %w", snapshot, dest, err)
	}
	// The copy is durable only when its directory entry is: fsync
	// the parent directory, the same care the file itself got.
	if d, err := os.Open(filepath.Dir(dest)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// PruneSnapshots keeps the newest keep snapshots in dir and deletes
// the rest. Only names that parse as this store's snapshot layout
// count: an operator's own file in the backup dir (a note, a
// foreign copy) is neither pruned nor allowed to push a real
// snapshot out of the keep window. Retention cannot delete the only
// copy: keep must be at least 1, and deletion runs only when there
// are more snapshots than keep, so the newest one always survives.
func PruneSnapshots(dir string, keep int) error {
	if keep < 1 {
		return fmt.Errorf(
			"ledger: prune needs keep >= 1, not %d — retention never deletes the "+
				"only copy",
			keep,
		)
	}
	matches, err := filepath.Glob(
		filepath.Join(dir, snapshotPrefix+"*"+snapshotSuffix),
	)
	if err != nil {
		return fmt.Errorf("ledger: prune %s: %w", dir, err)
	}
	var files []string
	for _, f := range matches {
		ts := filepath.Base(f)
		ts = strings.TrimPrefix(ts, snapshotPrefix)
		ts = strings.TrimSuffix(ts, snapshotSuffix)
		if _, err := time.Parse(snapshotLayout, ts); err != nil {
			continue // not ours: a foreign file is neither deleted nor counted
		}
		files = append(files, f)
	}
	if len(files) <= keep {
		return nil
	}
	sort.Strings(files)
	for _, f := range files[:len(files)-keep] {
		if err := os.Remove(f); err != nil {
			return fmt.Errorf("ledger: prune %s: %w", f, err)
		}
	}
	return nil
}
