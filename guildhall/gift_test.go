package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestGiftCLI(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: "alice", Groats: 50, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if exit, _, _ := execGuildhall(t, "gift",
		"alice", "bob", "abc", "--ledger", path,
	); exit != 2 {
		t.Fatalf("bad-amount gift exit = %d, want 2", exit)
	}

	code, out, _ := execGuildhall(t, "gift",
		"alice", "bob", "30", "--note", "thanks", "--ledger", path)
	if code != 0 {
		t.Fatalf("gift exit = %d, want 0", code)
	}
	for _, want := range []string{
		"entry", "alice → bob: 30 groats", `"thanks"`,
		"alice balance: 20 groats", "bob balance: 30 groats",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("gift output %q lacks %q", out, want)
		}
	}

	s, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer s.Close()
	if exit, _, _ := execGuildhall(t, "gift",
		"alice", "bob", "9999", "--ledger", path,
	); exit != 1 {
		t.Fatalf("past-floor gift exit = %d, want 1", exit)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 20 {
		t.Errorf("alice balance = %d after the refused gift, want 20", bal)
	}
	if bal, _ := s.Balance(ctx, "bob"); bal != 30 {
		t.Errorf("bob balance = %d after the refused gift, want 30", bal)
	}

	if exit, _, _ := execGuildhall(t, "gift",
		"carol", "bob", "5", "--ledger", path,
	); exit != 1 {
		t.Fatalf("unknown-member gift exit = %d, want 1", exit)
	}

	entries, err := s.Entries(ctx)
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
		rows, err := s.EntriesFor(ctx, m, 0)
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
