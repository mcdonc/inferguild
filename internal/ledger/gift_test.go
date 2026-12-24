package ledger_test

import (
	"math"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestGiftMovesBalances pins #263's core: one journal entry moves
// groats from the giver to the receiver, the total is unchanged,
// and the replay agrees with the projection. The note rides the
// entry, and the gift shows on both members' journal slices.
func TestGiftMovesBalances(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// Alice earns first, so the gift moves real credit.
	if _, err := s.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	id, err := s.Gift("alice", "bob", 30, "thanks for the help", -100)
	if err != nil {
		t.Fatalf("Gift: %v", err)
	}
	if id <= 0 {
		t.Fatalf("Gift id = %d, want a positive entry id", id)
	}
	if bal, _ := s.Balance("alice"); bal != 20 {
		t.Errorf("alice balance = %d, want 20", bal)
	}
	if bal, _ := s.Balance("bob"); bal != 30 {
		t.Errorf("bob balance = %d, want 30", bal)
	}
	// The total is unchanged: mutual credit, no minting sink.
	replay, err := s.ReplayBalances()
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
	// The entry carries the kind and the note.
	entries, err := s.Entries()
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
	// Both members see it on their journal slice.
	for _, m := range []string{"alice", "bob"} {
		rows, err := s.EntriesFor(m, 0)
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
	// A gift credit is not earnings: it is given, not served for.
	if e, _ := s.Earnings("bob"); e != 0 {
		t.Errorf("bob earnings = %d, want 0 — a gift is not earned", e)
	}
}

// TestGiftFloorBound pins the giver's floor as the gift's bound:
// the entry refuses when it would carry the giver below the floor,
// and a giver with no floors row is gated at the caller's default.
func TestGiftFloorBound(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// Alice earns 50 and sets her floor at -5.
	if _, err := s.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if err := s.SetFloor("alice", -5); err != nil {
		t.Fatalf("SetFloor: %v", err)
	}
	// A gift past the floor refuses: 50 − 60 = −10 < −5.
	if _, err := s.Gift("alice", "bob", 60, "", -100); err == nil {
		t.Error("gift past the floor accepted, want a refusal")
	}
	if bal, _ := s.Balance("alice"); bal != 50 {
		t.Errorf("alice balance = %d after the refused gift, want 50", bal)
	}
	// A gift down to the floor passes: 50 − 55 = −5, not below.
	if _, err := s.Gift("alice", "bob", 55, "", -100); err != nil {
		t.Errorf("gift to the floor refused: %v", err)
	}
	// Bob has no floors row: the caller's default gates him. He now
	// holds +55; the default −100 allows 155, not 156.
	if _, err := s.Gift("bob", "alice", 156, "", -100); err == nil {
		t.Error("gift past the default floor accepted, want a refusal")
	}
	if _, err := s.Gift("bob", "alice", 155, "", -100); err != nil {
		t.Errorf("gift to the default floor refused: %v", err)
	}
}

// TestGiftRefusals pins the shapes a gift may not take: a self-
// gift (the entry would net to zero), a non-positive amount, an
// empty name, an unknown member, and a positive floor default.
func TestGiftRefusals(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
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
		// The club's account gives only by draw or assembly
		// spending (#264): the gift refuses on the flag, whatever
		// the box's balance.
		{"from the club's account", ledger.BoxMember, "bob", 10, "", -100},
		// The overflow-safe floor comparison (bal < floor+groats)
		// holds at the int64 ceiling: the gift refuses, it does not
		// wrap.
		{"max int64", "alice", "bob", math.MaxInt64, "", -100},
		{"newline in the note", "alice", "bob", 10, "two\nlines", -100},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.Gift(c.from, c.to, c.groats, c.note,
				c.floorDefault); err == nil {
				t.Errorf("Gift(%q, %q, %d) accepted, want a refusal",
					c.from, c.to, c.groats)
			}
		})
	}
	// Nothing moved: the balances still stand at zero.
	for _, m := range []string{"alice", "bob"} {
		if bal, _ := s.Balance(m); bal != 0 {
			t.Errorf("%s balance = %d after the refusals, want 0", m, bal)
		}
	}
}
