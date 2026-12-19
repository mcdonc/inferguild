package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestRestoredJournalStaysAppendOnly pins issue #56's discipline
// half: the append-only triggers ride the snapshot, so a restored
// ledger refuses journal rewrites exactly as the live one does —
// UPDATE, DELETE, and the REPLACE idiom all hit the guard. A
// backup that restored without its triggers would be a store that
// lets accounting history be rewritten.
func TestRestoredJournalStaysAppendOnly(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	id, err := s.Append(
		Entry{
			Debit:  "alice",
			Credit: "alice",
			Groats: 5,
			Kind:   "spend",
			Job:    "j1",
			Node:   "n_1",
			Model:  "m1",
		},
	)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}

	dir := t.TempDir()
	snap, err := s.Snapshot(dir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	dest := filepath.Join(t.TempDir(), "ledger.db")
	if err := Restore(snap, dest); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r, err := Open(dest)
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })

	for _, q := range []string{
		"UPDATE journal SET groats = 0",
		"DELETE FROM journal",
		"INSERT OR REPLACE INTO journal (entry, ts, debit, credit, " +
			"groats, kind) VALUES (" +
			strconv.FormatInt(id, 10) + ", 't2', 'alice', 'alice', 999, 'hacked')",
	} {
		if _, err := r.db.Exec(q); err == nil ||
			!strings.Contains(err.Error(), "append-only") {
			t.Fatalf(
				"restored store: %q = %v; want the append-only trigger's refusal",
				q,
				err,
			)
		}
	}
	// The entry survived the refused rewrites whole.
	entries, err := r.Entries()
	if err != nil || len(entries) != 1 || entries[0].Groats != 5 {
		t.Fatalf(
			"restored entries after refused rewrites = %+v, %v; want the one "+
				"original entry",
			entries,
			err,
		)
	}
}

// TestSnapshotRefusesACollidingName pins the clock-rollback fix:
// when the name the next snapshot would take is already taken (a
// clock stepped backwards — NTP corrections and VM restores both do
// it), the snapshot refuses, and the file already sitting at that
// name — an older snapshot, most likely — is left untouched. The
// first draft's error path removed the colliding file; this test is
// the pin that says it never happens again.
func TestSnapshotRefusesACollidingName(t *testing.T) {
	s, _ := openInternal(t)
	dir := t.TempDir()
	// Pin the clock: the rollback story is that the next snapshot's
	// wall-clock instant is one an earlier snapshot already used, so
	// now() must return the same fixed instant the collision was
	// seeded with.
	fixed := now().UTC()
	old := now
	now = func() time.Time { return fixed }
	t.Cleanup(func() { now = old })
	taken := filepath.Join(dir, snapshotName(fixed))
	if err := os.WriteFile(taken, []byte("an older snapshot"), 0o600); err != nil {
		t.Fatalf("seed the colliding file: %v", err)
	}
	_, err := s.Snapshot(dir)
	if err == nil || !strings.Contains(err.Error(), "name is taken") {
		t.Fatalf(
			"Snapshot over a taken name = %v; want the collision refusal",
			err,
		)
	}
	got, err := os.ReadFile(taken)
	if err != nil || string(got) != "an older snapshot" {
		t.Fatalf("the colliding file was disturbed: %q, %v", got, err)
	}
}

// TestPruneSnapshotsSkipsForeignFiles pins retention's second half:
// a file in the backup dir that does not parse as a snapshot name is
// neither pruned nor counted — it cannot push a real snapshot out of
// the keep window (the sorts-before case), and it cannot stand in as
// the newest while the only real snapshot is deleted (the
// sorts-after case).
func TestPruneSnapshotsSkipsForeignFiles(t *testing.T) {
	s, _ := openInternal(t)
	dir := t.TempDir()
	var snaps []string
	for i := 0; i < 3; i++ {
		snap, err := s.Snapshot(dir)
		if err != nil {
			t.Fatalf("Snapshot #%d: %v", i+1, err)
		}
		snaps = append(snaps, snap)
	}
	// Sorts before every real timestamp; it would evict the oldest
	// real snapshot if prune counted it.
	early := filepath.Join(dir, "ledger-a-notes.db")
	// Sorts after every real timestamp; it would be kept as "newest"
	// if prune counted it.
	late := filepath.Join(dir, "ledger-zzz.db")
	for _, f := range []string{early, late} {
		if err := os.WriteFile(f, []byte("operator's own file"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", f, err)
		}
	}
	if err := PruneSnapshots(dir, 2); err != nil {
		t.Fatalf("PruneSnapshots(keep=2): %v", err)
	}
	if _, err := os.Stat(snaps[0]); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the oldest real snapshot survived a keep=2 prune: %v", err)
	}
	for _, kept := range append(snaps[1:], early, late) {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("prune deleted %s: %v", kept, err)
		}
	}

	// The only real snapshot plus a foreign newer file: keep=1 keeps
	// the real snapshot — the foreign file cannot stand in for it.
	dir2 := t.TempDir()
	only := filepath.Join(dir2, snapshotName(now()))
	if err := os.WriteFile(only, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.WriteFile(
		filepath.Join(dir2, "ledger-zzz.db"),
		[]byte("x"),
		0o600,
	); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := PruneSnapshots(dir2, 1); err != nil {
		t.Fatalf("PruneSnapshots(keep=1): %v", err)
	}
	if _, err := os.Stat(only); err != nil {
		t.Fatalf("the only real snapshot was pruned: %v", err)
	}
}
