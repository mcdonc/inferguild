package ledger_test

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestBoxIsTheClubAccount pins #264's core: the common box is a
// member row like any other — it is in the member list from the
// first open, holds a balance, receives gifts through the plain
// gift path, and shows on its own journal slice. The replay still
// sums to zero: the box is no minting sink.
func TestBoxIsTheClubAccount(t *testing.T) {
	s := openStore(t)
	// The box is there from the first open, at zero.
	if bal, err := s.Balance(ledger.BoxMember); err != nil || bal != 0 {
		t.Fatalf("box balance = %d, %v; want 0 on a fresh store", bal, err)
	}
	names, err := s.Members()
	if err != nil {
		t.Fatalf("Members: %v", err)
	}
	found := false
	for _, n := range names {
		if n == ledger.BoxMember {
			found = true
		}
	}
	if !found {
		t.Errorf("Members = %v; want the common box among them", names)
	}
	// Alice earns first, then gifts into the box: an ordinary gift,
	// the box as any receiver.
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	id, err := s.Gift("alice", ledger.BoxMember, 30, "sweep", -100)
	if err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if bal, _ := s.Balance("alice"); bal != 20 {
		t.Errorf("alice balance = %d, want 20", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 30 {
		t.Errorf("box balance = %d, want 30", bal)
	}
	// The entry is a gift, and the box's journal slice carries it.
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
	if gift == nil || gift.Kind != "gift" || gift.Debit != "alice" ||
		gift.Credit != ledger.BoxMember || gift.Groats != 30 {
		t.Errorf("gift entry = %+v; want gift alice→box 30", gift)
	}
	rows, err := s.EntriesFor(ledger.BoxMember, 0)
	if err != nil {
		t.Fatalf("entries for the box: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != id {
		t.Errorf("box journal slice = %+v; want the gift entry", rows)
	}
	// The total is unchanged: the box is a member, not a sink.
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
}

// TestBoxNeverGives pins the box's one-sidedness: groats enter the
// club's account by gift, but a gift may not carry them out — the
// box gives only by draw or assembly spending (#266, #265), which
// do not exist yet, so today nothing does. The box is fed first, so
// the refusal is about the flag, not an empty balance.
func TestBoxNeverGives(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	// Alice gifts into the box first (mutual credit: she may gift
	// down to her floor, so no earn is needed), so the refusal below
	// is about the flag, not an empty balance.
	if _, err := s.Gift("alice", ledger.BoxMember, 30, "", -100); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if _, err := s.Gift(ledger.BoxMember, "alice", 10, "", -100); err == nil {
		t.Error("gift from the box accepted, want a refusal")
	}
	// The refusal moved nothing: the box still holds what it was
	// gifted, and alice's balance stands.
	if bal, _ := s.Balance(ledger.BoxMember); bal != 30 {
		t.Errorf("box balance = %d, want 30 after the refusal", bal)
	}
}

// TestBoxHoldsNoFloor pins "no floor": the assembly's floor verb
// refuses the club's account — it does not spend against a floor,
// and a floor row on the box would be a number nothing reads.
func TestBoxHoldsNoFloor(t *testing.T) {
	s := openStore(t)
	if err := s.SetFloor(ledger.BoxMember, -5); err == nil {
		t.Error("SetFloor on the box accepted, want a refusal")
	}
	if _, ok, err := s.Floor(ledger.BoxMember); ok || err != nil {
		t.Errorf("box floor = %t, %v; want no row", ok, err)
	}
}
