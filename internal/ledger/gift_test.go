package ledger_test

import (
	"context"
	"math"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestGiftMovesBalances(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	id, err := s.Gift(ctx, "alice", "bob", 30, "thanks for the help", -100)
	if err != nil {
		t.Fatalf("Gift: %v", err)
	}
	if id <= 0 {
		t.Fatalf("Gift id = %d, want a positive entry id", id)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 20 {
		t.Errorf("alice balance = %d, want 20", bal)
	}
	if bal, _ := s.Balance(ctx, "bob"); bal != 30 {
		t.Errorf("bob balance = %d, want 30", bal)
	}

	replay, err := s.ReplayBalances(ctx)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	var sum int64
	for _, b := range replay {
		sum += b
	}
	if sum != 0 {
		t.Errorf("replay sum = %d, want 0", sum)
	}

	entries, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	var gift *ledger.Entry
	for i := range entries {
		if entries[i].ID == id {
			gift = &entries[i]
		}
	}
	if gift == nil {
		t.Fatal("the gift entry is not in the journal")
	}
	if gift.Kind != "gift" || gift.Debit != "alice" ||
		gift.Credit != "bob" || gift.Groats != 30 ||
		gift.Note != "thanks for the help" {
		t.Errorf("gift entry = %+v, want gift alice→bob 30 with the note",
			*gift)
	}

	for _, m := range []string{"alice", "bob"} {
		rows, err := s.EntriesFor(ctx, m, 0)
		if err != nil {
			t.Fatalf("entries for %s: %v", m, err)
		}
		found := false
		for _, r := range rows {
			if r.ID == id {
				found = true
			}
		}
		if !found {
			t.Errorf("%s's journal slice lacks the gift entry", m)
		}
	}

	if e, _ := s.Earnings(ctx, "bob"); e != 0 {
		t.Errorf("bob earnings = %d, want 0 — a gift is not earned", e)
	}
}

func TestGiftFloorBound(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if err := s.SetFloor(ctx, "alice", -5); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}

	if _, err := s.Gift(ctx, "alice", "bob", 60, "", -100); err == nil {
		t.Error("gift past the floor accepted, want a refusal")
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d after the refused gift, want 50", bal)
	}

	if _, err := s.Gift(ctx, "alice", "bob", 55, "", -100); err != nil {
		t.Errorf("gift to the floor refused: %v", err)
	}

	if _, err := s.Gift(ctx, "bob", "alice", 156, "", -100); err == nil {
		t.Error("gift past the default floor accepted, want a refusal")
	}
	if _, err := s.Gift(ctx, "bob", "alice", 155, "", -100); err != nil {
		t.Errorf("gift to the default floor refused: %v", err)
	}
}

func TestGiftRefusals(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	cases := []struct {
		name         string
		from, to     string
		groats       int64
		note         string
		floorDefault int64
	}{
		{"self-gift", "alice", "alice", 10, "", -100},
		{"zero", "alice", "bob", 0, "", -100},
		{"negative", "alice", "bob", -10, "", -100},
		{"empty giver", "", "bob", 10, "", -100},
		{"empty receiver", "alice", "", 10, "", -100},
		{"unknown giver", "carol", "bob", 10, "", -100},
		{"unknown receiver", "alice", "carol", 10, "", -100},
		{"positive floor default", "alice", "bob", 10, "", 100},

		{"from the club's account", ledger.BoxMember, "bob", 10, "", -100},

		{"max int64", "alice", "bob", math.MaxInt64, "", -100},
		{"newline in the note", "alice", "bob", 10, "two\nlines", -100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.Gift(ctx, c.from, c.to, c.groats, c.note,
				c.floorDefault); err == nil {
				t.Errorf("Gift(%q, %q, %d) accepted, want a refusal",
					c.from, c.to, c.groats)
			}
		})
	}

	for _, m := range []string{"alice", "bob"} {
		if bal, _ := s.Balance(ctx, m); bal != 0 {
			t.Errorf("%s balance = %d after the refusals, want 0", m, bal)
		}
	}
}
