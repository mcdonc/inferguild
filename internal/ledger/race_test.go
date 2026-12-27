package ledger_test

// The ledger's race invariants (#362): the money verbs under
// concurrency. The single connection plus the write lock serialize
// every transaction in-process, so the property to hold is not
// ordering — it is that whatever order the races land in, the
// journal stays conservative and the bounds hold. Every check here
// reads the journal back and replays it: the store's own projection
// is the witness, not the goroutines' return values.

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// journalWitness replays the journal in entry order and checks the
// bounds that must hold at every prefix: the box never dips below
// zero after a draw, a sweep entry never leaves its member below
// the keep-back, and (with one fixed clock) each member's draw
// entries in the cycle never exceed the cap. A race that broke a
// bound would show up as a prefix where it does not hold — the
// interleaving's order is already baked into the entry order.
func journalWitness(
	t *testing.T,
	s *ledger.Store,
	cap int64,
	keepBack int64,
) (drawTotal, box int64) {
	ctx := context.Background()
	t.Helper()
	entries, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("Entries: %v", err)
	}
	running := map[string]int64{}
	drawn := map[string]int64{}
	for _, e := range entries {
		running[e.Debit] -= e.Groats
		if !e.Voided {
			running[e.Credit] += e.Groats
		}
		switch e.Kind {
		case "draw":
			drawn[e.Credit] += e.Groats
			drawTotal += e.Groats
			if running[ledger.BoxMember] < 0 {
				t.Fatalf("entry %d: the box holds %d after a draw — "+
					"the depth check lost a race", e.ID,
					running[ledger.BoxMember])
			}
		case "sweep":
			if running[e.Debit] < keepBack {
				t.Fatalf("entry %d: the sweep left %s at %d, below the "+
					"keep-back %d", e.ID, e.Debit, running[e.Debit],
					keepBack)
			}
		}
	}
	for m, d := range drawn {
		if d > cap {
			t.Fatalf("%s drew %d in one cycle, past the cap of %d",
				m, d, cap)
		}
	}
	return drawTotal, running[ledger.BoxMember]
}

// TestConcurrentDrawsCannotDrainTheBox: more concurrent draws than
// the box can fund. Exactly the fundable number succeed, the box
// never dips negative at any journal prefix, and the balances agree
// with the journal's arithmetic.
func TestConcurrentDrawsCannotDrainTheBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	fundBox(t, s, 100)
	drawers := []string{"alice", "bob", "carol", "dave", "erin",
		"frank", "grace", "heidi"}
	for _, m := range drawers {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		if err := s.SetDrawCap(
			ctx,
			m,
			1000,
			"the assembly granted a cap",
		); err != nil {
			t.Fatalf("SetDrawCap(%s): %v", m, err)
		}
	}
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	for _, m := range drawers {
		wg.Add(1)
		go func(member string) {
			defer wg.Done()
			// A refusal here is the box running dry mid-race; the
			// witness below judges the outcome, not the returns.
			_, _ = s.Draw(ctx, member, 25, 24*time.Hour, now, 1000)
		}(m)
	}
	wg.Wait()

	drawTotal, box := journalWitness(t, s, 1000, 0)
	if drawTotal != 100 {
		t.Errorf("draws totaled %d, want exactly 100 — the box had "+
			"exactly four draws of 25 in it, and the fifth is refused",
			drawTotal)
	}
	if box != 100-drawTotal {
		t.Errorf("box holds %d, want %d — 100 less the draws", box,
			100-drawTotal)
	}
}

// TestSweepRacingGifts: the day's sweep runs while gifts move money
// between members and into the box. Whatever the interleaving, the
// sweep's entries took only the slice of a real surplus, the box
// never dipped, and the projection still equals the replay.
func TestSweepRacingGifts(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "carol", "dave", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	earn(t, s, "alice", 500)
	earn(t, s, "bob", 400)
	earn(t, s, "carol", 300)
	now := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	day := ledger.SweepDay(now, 24*time.Hour)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := s.Sweep(ctx, ledger.SweepOpts{
			Day: day, Interval: "24h0m0s", SliceBP: 1000, KeepBack: 50,
			Now: now,
		})
		if err != nil && !errors.Is(err, ledger.ErrSweepLogged) {
			t.Errorf("sweep failed: %v", err)
		}
	}()
	pairs := [][2]string{
		{"alice", "bob"}, {"bob", "carol"}, {"carol", "dave"},
		{"dave", "alice"}, {"alice", ledger.BoxMember},
		{"bob", ledger.BoxMember},
	}
	for _, p := range pairs {
		wg.Add(1)
		go func(from, to string) {
			defer wg.Done()
			// A refusal is a floor refusing the giver mid-race; the
			// balances below judge the outcome.
			_, _ = s.Gift(ctx, from, to, 30, "", -1000)
		}(p[0], p[1])
	}
	wg.Wait()

	// No draws ran, so the cap argument is unreachable; the keep-back
	// is the sweep's own.
	journalWitness(t, s, 1<<62, 50)

	replay, err := s.ReplayBalances(ctx)
	if err != nil {
		t.Fatalf("ReplayBalances: %v", err)
	}
	var sum int64
	for m, want := range replay {
		got, err := s.Balance(ctx, m)
		if err != nil {
			t.Fatalf("Balance(%s): %v", m, err)
		}
		if got != want {
			t.Errorf("Balance(%s) = %d, replay says %d", m, got, want)
		}
		sum += want
	}
	if sum != 0 {
		t.Errorf("balances sum to %d, want 0 — nothing burned here",
			sum)
	}
}
