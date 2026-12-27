package ledger_test

import (
	"context"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestEntriesForCapsAtTheTabLimit(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"ada", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	const n = 25
	var ids []int64
	for i := 0; i < n; i++ {
		id, err := s.Append(ctx, ledger.Entry{
			Debit: "ada", Credit: "dev", Groats: 1, Kind: "test-spend",
		})
		if err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	rows, err := s.EntriesFor(ctx, "ada", 0)
	if err != nil {
		t.Fatalf("EntriesFor: %v", err)
	}
	if len(rows) != 20 {
		t.Fatalf("EntriesFor default cap = %d rows, want 20", len(rows))
	}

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

	rows, err = s.EntriesFor(ctx, "ada", 5)
	if err != nil {
		t.Fatalf("EntriesFor limit 5: %v", err)
	}
	if len(rows) != 5 || rows[0].ID != ids[n-1] || rows[4].ID != ids[n-5] {
		t.Errorf("limit 5 = %d rows, head %d, tail %d; want 5, %d, %d",
			len(rows), rows[0].ID, rows[4].ID, ids[n-1], ids[n-5])
	}
}
