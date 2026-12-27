package ledger_test

import (
	"context"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestBoxIsTheClubAccount(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)

	if bal, err := s.Balance(ctx, ledger.BoxMember); err != nil || bal != 0 {
		t.Fatalf("box balance = %d, %v; want 0 on a fresh store", bal, err)
	}
	names, err := s.Members(ctx)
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

	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	id, err := s.Gift(ctx, "alice", ledger.BoxMember, 30, "sweep", -100)
	if err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 20 {
		t.Errorf("alice balance = %d, want 20", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 30 {
		t.Errorf("box balance = %d, want 30", bal)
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
	if gift == nil || gift.Kind != "gift" || gift.Debit != "alice" ||
		gift.Credit != ledger.BoxMember || gift.Groats != 30 {
		t.Errorf("gift entry = %+v; want gift alice→box 30", gift)
	}
	rows, err := s.EntriesFor(ctx, ledger.BoxMember, 0)
	if err != nil {
		t.Fatalf("entries for the box: %v", err)
	}
	if len(rows) != 1 || rows[0].ID != id {
		t.Errorf("box journal slice = %+v; want the gift entry", rows)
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
}

func TestBoxNeverGives(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}

	if _, err := s.Gift(ctx, "alice", ledger.BoxMember, 30, "", -100); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if _, err := s.Gift(ctx, ledger.BoxMember, "alice", 10, "", -100); err == nil {
		t.Error("gift from the box accepted, want a refusal")
	}

	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 30 {
		t.Errorf("box balance = %d, want 30 after the refusal", bal)
	}
}

func TestBoxHoldsNoFloor(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.SetFloor(ctx, ledger.BoxMember, -5); err == nil {
		t.Error("SetFloor on the box accepted, want a refusal")
	}
	if _, ok, err := s.Floor(ctx, ledger.BoxMember); ok || err != nil {
		t.Errorf("box floor = %t, %v; want no row", ok, err)
	}
}
