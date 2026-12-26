package ledger_test

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestFlaggedJobsIsTheReviewQueue pins #339's review queue: the
// store lists exactly the metered rows the plausibility check marked
// sharpened, oldest first, each carrying the timestamp the founder
// reviews against. An unflagged row is absent — the queue is the
// flagged jobs, not the whole journal.
func TestFlaggedJobsIsTheReviewQueue(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	rows := []ledger.Metered{
		{Job: "j_1", Member: "alice", Node: "n_1", Model: "m1",
			Output: 100, Sharpened: true},
		{Job: "j_2", Member: "bob", Node: "n_2", Model: "m2",
			Output: 200, Sharpened: false},
		{Job: "j_3", Member: "alice", Node: "n_1", Model: "m1",
			Output: 300, Sharpened: true},
	}
	for _, m := range rows {
		if err := s.InsertMetered(m); err != nil {
			t.Fatalf("InsertMetered %s: %v", m.Job, err)
		}
	}
	got, err := s.FlaggedJobs()
	if err != nil {
		t.Fatalf("FlaggedJobs: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("FlaggedJobs returned %d rows, want 2 (sharpened only)",
			len(got))
	}
	if got[0].Job != "j_1" || got[1].Job != "j_3" {
		t.Errorf("FlaggedJobs = [%s %s], want [j_1 j_3]",
			got[0].Job, got[1].Job)
	}
	for _, j := range got {
		if !j.Sharpened {
			t.Errorf("FlaggedJobs row %s is not Sharpened", j.Job)
		}
		if j.Created == "" {
			t.Errorf("FlaggedJobs row %s has no Created timestamp", j.Job)
		}
	}
}
