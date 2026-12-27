package ledger_test

import (
	"context"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestReverseUnwindsAFlaggedJob(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 500, Kind: "spend",
		Job: "j_1", Node: "n_1", Model: "m1",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if bal, _ := s.Balance(ctx, "bob"); bal != 500 {
		t.Fatalf("bob balance before reversal = %d, want 500", bal)
	}
	if _, err := s.Reverse(ctx, "j_1"); err != nil {
		t.Fatalf("Reverse: %v", err)
	}
	if bal, _ := s.Balance(ctx, "bob"); bal != 0 {
		t.Errorf("bob balance after reversal = %d, want 0", bal)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 0 {
		t.Errorf("alice balance after reversal = %d, want 0", bal)
	}

	if e, _ := s.Earnings(ctx, "alice"); e != 0 {
		t.Errorf("alice earnings after reversal = %d, want 0", e)
	}

	if e, _ := s.Earnings(ctx, "bob"); e != 0 {
		t.Errorf("bob earnings after reversal = %d, want 0 — net of the refund", e)
	}

	entries, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	var rev *ledger.Entry
	for i := range entries {
		if entries[i].Job == "j_1:rev" {
			rev = &entries[i]
		}
	}
	if rev == nil {
		t.Fatal("no reversal entry (job j_1:rev) in the journal")
	}
	if rev.Kind != "reversal" || rev.Debit != "bob" ||
		rev.Credit != "alice" || rev.Groats != 500 || rev.Voided {
		t.Errorf("reversal entry = %+v; want bob→alice 500, not voided",
			*rev)
	}

	events, err := s.Events(ctx, "bob")
	if err != nil {
		t.Fatalf("Events(bob): %v", err)
	}
	found := false
	for _, e := range events {
		if e.Kind == ledger.EventReversal {
			found = true
			if !strings.Contains(e.Detail, "j_1") {
				t.Errorf("reversal event detail %q lacks the job id",
					e.Detail)
			}
		}
	}
	if !found {
		t.Errorf("bob carries no %s event", ledger.EventReversal)
	}

	if _, err := s.Reverse(ctx, "j_1"); err == nil {
		t.Error("Reverse accepted a second reversal of j_1")
	}

	if _, err := s.Reverse(ctx, "j_999"); err == nil ||
		!strings.Contains(err.Error(), "j_999") {
		t.Errorf("Reverse(j_999) = %v; want an error naming the job", err)
	}
}

func TestReverseRefusesWhatItCannotRefund(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 500, Kind: "spend",
		Job: "j_1", Node: "n_1", Model: "m1", Voided: true,
	}); err != nil {
		t.Fatalf("append voided spend: %v", err)
	}
	if _, err := s.Reverse(ctx, "j_1"); err == nil ||
		!strings.Contains(err.Error(), "voided") {
		t.Errorf("Reverse(voided j_1) = %v; want a refusal naming the void", err)
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 100, Kind: "gift",
		Job: "j_2", Note: "a gift",
	}); err != nil {
		t.Fatalf("append gift: %v", err)
	}
	if _, err := s.Reverse(ctx, "j_2"); err == nil ||
		!strings.Contains(err.Error(), "gift") {
		t.Errorf("Reverse(gift j_2) = %v; want a refusal naming the kind", err)
	}

	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 500, Kind: "spend",
		Job: "j_3", Node: "n_1", Model: "m1",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if _, err := s.Reverse(ctx, "j_3"); err != nil {
		t.Fatalf("Reverse(j_3): %v", err)
	}
	if _, err := s.Reverse(ctx, "j_3:rev"); err == nil ||
		!strings.Contains(err.Error(), "reversal") {
		t.Errorf("Reverse(j_3:rev) = %v; want a refusal naming the kind", err)
	}

	if bal, _ := s.Balance(ctx, "bob"); bal != 100 {
		t.Errorf("bob balance = %d, want 100 — the guards moved nothing", bal)
	}
}
