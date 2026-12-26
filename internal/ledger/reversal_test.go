package ledger_test

import (
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestReverseUnwindsAFlaggedJob pins #339's manual reversal: the
// compensating entry returns the requester's groats and takes the
// operator's, both balances back to where they stood before the job,
// the total unchanged. The refund is not the requester's earnings.
// The operator gets the member event that closes the flag's
// conversation. A second reversal of the same job is refused, and an
// unknown job is named.
func TestReverseUnwindsAFlaggedJob(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// alice requests, bob serves: bob earns 500, alice pays 500.
	if _, err := s.Append(ledger.Entry{
		Debit: "alice", Credit: "bob", Groats: 500, Kind: "spend",
		Job: "j_1", Node: "n_1", Model: "m1",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if bal, _ := s.Balance("bob"); bal != 500 {
		t.Fatalf("bob balance before reversal = %d, want 500", bal)
	}
	if _, err := s.Reverse("j_1"); err != nil {
		t.Fatalf("Reverse: %v", err)
	}
	if bal, _ := s.Balance("bob"); bal != 0 {
		t.Errorf("bob balance after reversal = %d, want 0", bal)
	}
	if bal, _ := s.Balance("alice"); bal != 0 {
		t.Errorf("alice balance after reversal = %d, want 0", bal)
	}
	// The refund went back to alice; it is not something she earned.
	if e, _ := s.Earnings("alice"); e != 0 {
		t.Errorf("alice earnings after reversal = %d, want 0", e)
	}
	// The reversal entry mirrors the spend.
	entries, err := s.Entries()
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
	// The operator hears what became of the flagged job.
	events, err := s.Events("bob")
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
	// The per-job index is the once-gate: a second reversal refuses.
	if _, err := s.Reverse("j_1"); err == nil {
		t.Error("Reverse accepted a second reversal of j_1")
	}
	// An unknown job is named, not silent.
	if _, err := s.Reverse("j_999"); err == nil ||
		!strings.Contains(err.Error(), "j_999") {
		t.Errorf("Reverse(j_999) = %v; want an error naming the job", err)
	}
}
