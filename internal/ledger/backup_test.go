package ledger_test

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestSnapshotIsConsistentUnderLiveWrites pins issue #56's headline
// guarantee: a snapshot taken while writers append is a whole image,
// never a torn one. Writers race the snapshot with balanced
// double-entry rows — each Append carries both legs, and Append
// commits it whole — so the snapshot must always replay to a zero
// sum (no minting sink, whatever the writers are mid-doing), and
// its entry count sits between the before and after counts. The
// count's parity means nothing: a snapshot taken between two of a
// writer's appends legitimately holds an odd number of whole rows.
func TestSnapshotIsConsistentUnderLiveWrites(t *testing.T) {
	path := storePath(t)
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, m := range []string{"dev", "alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}

	backupDir := t.TempDir()
	before := snapshotEntryCount(t, s)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				g := int64(1 + (w+i)%3)
				if _, err := s.Append(ledger.Entry{
					Debit: "dev", Credit: "alice", Groats: g, Kind: "spend",
					Job: jobName(w, i), Node: "n_1", Model: "m1",
				}); err != nil {
					t.Errorf("writer %d spend: %v", w, err)
					return
				}
				if _, err := s.Append(ledger.Entry{
					Debit: "dev", Credit: "bob", Groats: g, Kind: "spend",
					Job: jobName(w, i) + "-b", Node: "n_1", Model: "m1",
				}); err != nil {
					t.Errorf("writer %d earn: %v", w, err)
					return
				}
			}
		}(w)
	}
	snap, err := s.Snapshot(backupDir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	close(stop)
	wg.Wait()
	after := snapshotEntryCount(t, s)

	// The snapshot is a whole image: its journal replays to a zero
	// sum (every row is double-entry and Append commits it whole),
	// and its entry count is within the window the writers were
	// live. No parity check: two appends per writer iteration are
	// two independent transactions, and a snapshot between them
	// holds an odd count of perfectly whole rows.
	copied, err := ledger.Open(snap)
	if err != nil {
		t.Fatalf("Open snapshot: %v", err)
	}
	t.Cleanup(func() { _ = copied.Close() })
	zeroSum(t, copied)
	n := snapshotEntryCount(t, copied)
	if n < before || n > after {
		t.Fatalf(
			"snapshot holds %d entries, want between %d and %d",
			n,
			before,
			after,
		)
	}
}

// jobName gives each racing writer's pair a unique job id, so the
// double-entry runs never trip the one-entry-per-job rule.
func jobName(w, i int) string {
	return "j-live-" + string(rune('a'+w)) + "-" + string(rune('a'+i%26))
}

// snapshotEntryCount counts journal rows through the public read.
func snapshotEntryCount(t *testing.T, s *ledger.Store) int {
	t.Helper()
	entries, err := s.Entries()
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	return len(entries)
}

// TestSnapshotNamesOrderChronologically pins the retention order:
// two snapshots sort lexicographically the way they were taken, the
// fixed-width timestamp's promise.
func TestSnapshotNamesOrderChronologically(t *testing.T) {
	s := openStore(t)
	dir := t.TempDir()
	first, err := s.Snapshot(dir)
	if err != nil {
		t.Fatalf("Snapshot #1: %v", err)
	}
	second, err := s.Snapshot(dir)
	if err != nil {
		t.Fatalf("Snapshot #2: %v", err)
	}
	if first == second {
		t.Fatalf(
			"two snapshots share a path %s — timestamps must distinguish them",
			first,
		)
	}
	if strings.Compare(filepath.Base(first), filepath.Base(second)) >= 0 {
		t.Fatalf("names %s then %s do not order chronologically", first, second)
	}
}

// TestSnapshotRefusesMissingDir pins the loud failure: a backup into
// a directory that does not exist is an error, not a silent no-op.
func TestSnapshotRefusesMissingDir(t *testing.T) {
	s := openStore(t)
	if _, err := s.Snapshot(""); err == nil {
		t.Fatal("Snapshot(\"\") succeeded; want a refusal")
	}
	if _, err := s.Snapshot(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("Snapshot into an absent dir succeeded; want a refusal")
	}
}

// TestRestoreRebuildsTheLedger pins the restore path end to end at
// the store level: the restored store replays the same balances and
// the same entries the source held, on a fresh path in an empty dir.
func TestRestoreRebuildsTheLedger(t *testing.T) {
	path := storePath(t)
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.SetFloor("dev", -100); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := s.Append(ledger.Entry{
			Debit:  "dev",
			Credit: "alice",
			Groats: int64(i + 1),
			Kind:   "spend",
			Job:    "j" + string(rune('a'+i)),
		}); err != nil {
			t.Fatalf("Append #%d: %v", i, err)
		}
	}
	wantBals, err := s.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	wantEntries, err := s.Entries()
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}

	backupDir := t.TempDir()
	snap, err := s.Snapshot(backupDir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "ledger.db")
	if err := ledger.Restore(snap, dest); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	r, err := ledger.Open(dest)
	if err != nil {
		t.Fatalf("Open restored: %v", err)
	}
	t.Cleanup(func() { _ = r.Close() })
	gotBals, err := r.ReplayBalances()
	if err != nil {
		t.Fatalf("ReplayBalances restored: %v", err)
	}
	if !maps.Equal(gotBals, wantBals) {
		t.Fatalf("restored balances = %v, want %v", gotBals, wantBals)
	}
	gotEntries, err := r.Entries()
	if err != nil {
		t.Fatalf("Entries restored: %v", err)
	}
	if len(gotEntries) != len(wantEntries) {
		t.Fatalf(
			"restored holds %d entries, want %d",
			len(gotEntries),
			len(wantEntries),
		)
	}
	for i, e := range gotEntries {
		if e.ID != wantEntries[i].ID || e.Debit != wantEntries[i].Debit ||
			e.Credit != wantEntries[i].Credit || e.Groats != wantEntries[i].Groats {
			t.Fatalf("restored entry #%d = %+v, want %+v", i, e, wantEntries[i])
		}
	}
	// The restore kept writing possible: an append on the restored
	// store lands and replays — a restored ledger is a working
	// ledger, not a museum piece.
	if _, err := r.Append(ledger.Entry{
		Debit:  "dev",
		Credit: "alice",
		Groats: 99,
		Kind:   "spend",
		Job:    "post-restore",
	}); err != nil {
		t.Fatalf("Append on restored store: %v", err)
	}
	if bal, err := r.Balance("dev"); err != nil || bal != wantBals["dev"]-99 {
		t.Fatalf(
			"Balance after post-restore append = %d, %v; want %d",
			bal,
			err,
			wantBals["dev"]-99,
		)
	}
}

// TestRestoreRefusals pins the restore's guards: an absent snapshot,
// a destination that already exists (never restore over a store),
// and the same path on both sides are all refusals.
func TestRestoreRefusals(t *testing.T) {
	s := openStore(t)
	dir := t.TempDir()
	snap, err := s.Snapshot(dir)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	if err := ledger.Restore(
		filepath.Join(dir, "absent.db"),
		filepath.Join(dir, "x.db"),
	); err == nil {
		t.Fatal("Restore from an absent snapshot succeeded; want a refusal")
	}
	existing := filepath.Join(dir, "already-there.db")
	if err := os.WriteFile(existing, []byte("x"), 0o600); err != nil {
		t.Fatalf("seed dest: %v", err)
	}
	if err := ledger.Restore(snap, existing); err == nil {
		t.Fatal(
			"Restore over an existing destination succeeded; want a refusal",
		)
	}
	if err := ledger.Restore(snap, snap); err == nil {
		t.Fatal(
			"Restore with the snapshot as its own destination succeeded; want a refusal",
		)
	}
	if err := ledger.Restore(snap, ""); err == nil {
		t.Fatal("Restore to an empty destination succeeded; want a refusal")
	}
}

// TestRestoreRefusesANonLedgerFile pins the copy verification: a
// file that is not a ledger store fails the restore, and the
// unusable copy is removed — the drill fails loudly, never
// "restored" into a store that cannot boot.
func TestRestoreRefusesANonLedgerFile(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake.db")
	if err := os.WriteFile(
		fake,
		[]byte("this is not a database"),
		0o600,
	); err != nil {
		t.Fatalf("seed fake: %v", err)
	}
	dest := filepath.Join(dir, "dest.db")
	if err := ledger.Restore(fake, dest); err == nil {
		t.Fatal("Restore of a non-ledger file succeeded; want a refusal")
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused restore left %s behind: %v", dest, err)
	}
}

// TestPruneSnapshots pins retention: keep the newest N, delete the
// rest, and never delete the only copy — keep below 1 is refused,
// and a prune that has nothing over keep leaves every file.
func TestPruneSnapshots(t *testing.T) {
	s := openStore(t)
	dir := t.TempDir()
	var snaps []string
	for i := 0; i < 3; i++ {
		snap, err := s.Snapshot(dir)
		if err != nil {
			t.Fatalf("Snapshot #%d: %v", i+1, err)
		}
		snaps = append(snaps, snap)
	}

	if err := ledger.PruneSnapshots(dir, 2); err != nil {
		t.Fatalf("PruneSnapshots(keep=2): %v", err)
	}
	for _, gone := range snaps[:1] {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf(
				"the oldest snapshot %s survived a keep=2 prune: %v",
				gone,
				err,
			)
		}
	}
	for _, kept := range snaps[1:] {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("prune deleted a kept snapshot %s: %v", kept, err)
		}
	}

	// Nothing over keep: a prune with room to spare deletes nothing.
	if err := ledger.PruneSnapshots(dir, 5); err != nil {
		t.Fatalf("PruneSnapshots(keep=5): %v", err)
	}
	remaining := 0
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if !e.IsDir() {
			remaining++
		}
	}
	if remaining != 2 {
		t.Fatalf("keep=5 prune left %d files, want 2", remaining)
	}

	// The only copy: keep=1 over one file leaves it.
	if err := ledger.PruneSnapshots(dir, 1); err != nil {
		t.Fatalf("PruneSnapshots(keep=1): %v", err)
	}
	entries, _ = os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf(
			"keep=1 prune left %d files, want 1 — the newest",
			len(entries),
		)
	}

	if err := ledger.PruneSnapshots(dir, 0); err == nil {
		t.Fatal("PruneSnapshots(keep=0) succeeded; want a refusal")
	}
	if err := ledger.PruneSnapshots(dir, -1); err == nil {
		t.Fatal("PruneSnapshots(keep=-1) succeeded; want a refusal")
	}
}
