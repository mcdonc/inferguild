package main

// The founder's gift verb end to end (#263): one verb, one ledger —
// the gift lands as a journal entry, the books print open, and the
// refusals (a gift past the floor, an unknown member, a bad amount)
// are loud, not silent.

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestGiftCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// Alice earns 50 so the gift moves real credit.
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	// A bad amount is a usage refusal, not a ledger act.
	if exit := runGift(discardLog(), []string{
		"alice", "bob", "abc", "--ledger", path,
	}); exit != 2 {
		t.Fatalf("bad-amount gift exit = %d, want 2", exit)
	}

	// The gift itself: one verb, one ledger, the books print open.
	out := captureOutput(t, func() {
		if exit := runGift(discardLog(), []string{
			"alice", "bob", "30", "--note", "thanks", "--ledger", path,
		}); exit != 0 {
			t.Fatalf("gift exit = %d, want 0", exit)
		}
	})
	for _, want := range []string{
		"entry", "alice → bob: 30 groats", `"thanks"`,
		"alice balance: 20 groats", "bob balance: 30 groats",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("gift output %q lacks %q", out, want)
		}
	}

	// A gift past the floor refuses loudly, and nothing moved.
	s, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer s.Close()
	if exit := runGift(discardLog(), []string{
		"alice", "bob", "9999", "--ledger", path,
	}); exit != 1 {
		t.Fatalf("past-floor gift exit = %d, want 1", exit)
	}
	if bal, _ := s.Balance("alice"); bal != 20 {
		t.Errorf("alice balance = %d after the refused gift, want 20", bal)
	}
	if bal, _ := s.Balance("bob"); bal != 30 {
		t.Errorf("bob balance = %d after the refused gift, want 30", bal)
	}

	// An unknown member refuses loudly, naming the member.
	if exit := runGift(discardLog(), []string{
		"carol", "bob", "5", "--ledger", path,
	}); exit != 1 {
		t.Fatalf("unknown-member gift exit = %d, want 1", exit)
	}

	// The gift is in the journal with its note, and the tab's read
	// (EntriesFor) carries it to both members.
	entries, err := s.Entries()
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	var gift *ledger.Entry
	for i := range entries {
		if entries[i].Kind == "gift" {
			gift = &entries[i]
		}
	}
	if gift == nil {
		t.Fatal("the gift entry is not in the journal")
	}
	if gift.Note != "thanks" || gift.Groats != 30 {
		t.Errorf("gift entry = %+v, want 30 groats with the note", *gift)
	}
	for _, m := range []string{"alice", "bob"} {
		rows, err := s.EntriesFor(m, 0)
		if err != nil {
			t.Fatalf("entries for %s: %v", m, err)
		}
		found := false
		for _, r := range rows {
			if r.Kind == "gift" && r.Note == "thanks" {
				found = true
			}
		}
		if !found {
			t.Errorf("%s's journal slice lacks the gift entry", m)
		}
	}
}
