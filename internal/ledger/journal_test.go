package ledger_test

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestEntriesForCapsAtTheTabLimit pins #334's cap: the tab's
// default entry list is the newest tabLimit lines, not the whole
// journal. A member with more entries than the cap gets the
// newest slice — newest first — and an explicit limit narrows it
// further.
func TestEntriesForCapsAtTheTabLimit(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"ada", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// More entries than the cap, in append order.
	const n = 25
	var ids []int64
	for i := 0; i < n; i++ {
		id, err := s.Append(ledger.Entry{
			Debit: "ada", Credit: "dev", Groats: 1, Kind: "test-spend",
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	rows, err := s.EntriesFor("ada", 0)
	if err != nil {
		t.Fatalf("EntriesFor: %v", err)
	}
	if len(rows) != 20 {
		t.Fatalf("EntriesFor default cap = %d rows, want 20", len(rows))
	}
	// Newest first: the cap keeps the tail of the journal, the
	// oldest five fall off.
	for i, want := range []int64{ids[n-1], ids[n-2], ids[n-3]} {
		if rows[i].ID != want {
			t.Errorf("rows[%d].ID = %d, want %d (newest first)",
				i, rows[i].ID, want)
		}
	}
	if rows[19].ID != ids[n-20] {
		t.Errorf("rows[19].ID = %d, want %d (the cap's oldest line)",
			rows[19].ID, ids[n-20])
	}
	// An explicit limit narrows further than the default cap.
	rows, err = s.EntriesFor("ada", 5)
	if err != nil {
		t.Fatalf("EntriesFor limit 5: %v", err)
	}
	if len(rows) != 5 || rows[0].ID != ids[n-1] || rows[4].ID != ids[n-5] {
		t.Errorf("limit 5 = %d rows, head %d, tail %d; want 5, %d, %d",
			len(rows), rows[0].ID, rows[4].ID, ids[n-1], ids[n-5])
	}
}
