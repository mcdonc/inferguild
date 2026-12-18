package ledger

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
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
	id, err := s.Append(Entry{Debit: "alice", Credit: "alice", Groats: 5, Kind: "spend", Job: "j1", Node: "n_1", Model: "m1"})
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
		"INSERT OR REPLACE INTO journal (entry, ts, debit, credit, groats, kind) VALUES (" +
			strconv.FormatInt(id, 10) + ", 't2', 'alice', 'alice', 999, 'hacked')",
	} {
		if _, err := r.db.Exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("restored store: %q = %v; want the append-only trigger's refusal", q, err)
		}
	}
	// The entry survived the refused rewrites whole.
	entries, err := r.Entries()
	if err != nil || len(entries) != 1 || entries[0].Groats != 5 {
		t.Fatalf("restored entries after refused rewrites = %+v, %v; want the one original entry", entries, err)
	}
}
