// ledgercheck is the chaos lane's referee (issue #371): it opens a
// ledger store after the chaos rounds and checks the invariants the
// ledger's own tests pin — the store must open (WAL recovery,
// migrations, pragmas), the journal must replay to exactly the
// balances the store projects, the box must never have gone
// negative at any prefix, the money must be conserved (balances sum
// to zero, minus voided credit legs), and every spend entry must
// have its metering row (the terminal path writes the row before
// the entry, so an entry without a row means the entry was posted
// from nowhere). Run: ledgercheck --ledger path. Exit 0 is
// consistent; exit 1 prints every finding.
//
// The reads are separate queries, not one snapshot: a live writer
// can interleave them and land an entry between the journal fold
// and the projection reads. Run it against a quiesced store — the
// chaos lane stops every process before the verdict.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"slices"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	path := flag.String("ledger", "", "the ledger store to check")
	flag.Parse()
	if *path == "" {
		log.Error("ledgercheck: --ledger is required")
		os.Exit(1)
	}
	ctx := context.Background()
	if err := check(ctx, *path); err != nil {
		var fs *findings
		if errors.As(err, &fs) {
			for _, f := range fs.list {
				fmt.Printf("ledgercheck: %s\n", f)
			}
			fmt.Printf("ledgercheck: FAIL — %d finding(s) on %s\n",
				len(fs.list), *path)
			os.Exit(1)
		}
		fmt.Printf("ledgercheck: FAIL — %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("ledgercheck: consistent\n")
}

// findings collects every invariant break before printing, the same
// posture as the audit: one pass names every offender at once.
type findings struct {
	list []string
}

func (f *findings) add(format string, args ...any) {
	f.list = append(f.list, fmt.Sprintf(format, args...))
}

func (f *findings) Error() string {
	if len(f.list) == 0 {
		return "ledgercheck: consistent"
	}
	return fmt.Sprintf("%d ledger invariant finding(s)", len(f.list))
}

func (f *findings) err() error {
	if len(f.list) == 0 {
		return nil
	}
	return f
}

func check(ctx context.Context, path string) error {
	// Open is itself the first check: WAL recovery, the migration
	// catalog, the pragma verification — a store a killed process
	// left half-written must either open clean or refuse loudly.
	s, err := ledger.Open(ctx, path)
	if err != nil {
		return fmt.Errorf("the store does not open: %w", err)
	}
	defer s.Close()

	f := &findings{}

	entries, err := s.Entries(ctx)
	if err != nil {
		return fmt.Errorf("the journal does not read: %w", err)
	}

	running, burned := foldJournal(ctx, entries, s, f)
	checkConservation(running, burned, f)
	members := checkProjection(ctx, s, running, f)

	fmt.Printf("ledgercheck: %d entries, %d members, box %d, "+
		"burned %d\n", len(entries), len(members),
		running[ledger.BoxMember], burned)
	return f.err()
}

// foldJournal is the dumb replay: the journal is the money's whole
// story, so a plain fold over it must land on whatever the store
// projects. Voided burns skip the credit leg — the same rule the
// invariants tests hold. The box must never dip below zero at any
// prefix, and every spend entry must carry its metering row: the
// relay's terminal path writes the row before the entry, so an
// entry whose job has no row was posted from nowhere. A kill can
// strand the row without the entry (billed nothing) — never the
// reverse.
func foldJournal(
	ctx context.Context,
	entries []ledger.Entry,
	s *ledger.Store,
	f *findings,
) (running map[string]int64, burned int64) {
	running = map[string]int64{}
	box := ledger.BoxMember
	for _, e := range entries {
		running[e.Debit] -= e.Groats
		if e.Voided {
			burned += e.Groats
		} else {
			running[e.Credit] += e.Groats
		}
		if running[box] < 0 {
			f.add("entry %d: the box holds %d after a %s — the box "+
				"never goes negative", e.ID, running[box], e.Kind)
		}
		if e.Kind == "spend" && e.Job != "" {
			// Metered answers (nil, nil) for a job that was never
			// recorded — an absent row is a fact, not an error — so
			// the check reads both.
			m, err := s.Metered(ctx, e.Job)
			if err != nil || m == nil {
				f.add("entry %d: spend job %s has no metering row",
					e.ID, e.Job)
			}
		}
	}
	return running, burned
}

// checkConservation holds mutual credit's zero-sum: the balances
// sum to zero plus exactly the burned credit legs, which the void
// flag itself accounts for.
func checkConservation(
	running map[string]int64,
	burned int64,
	f *findings,
) {
	var sum int64
	for _, v := range running {
		sum += v
	}
	if want := -burned; sum != want {
		f.add("conservation: balances sum to %d, want %d (voided "+
			"burns)", sum, want)
	}
}

// checkProjection holds the store's own reads against the fold:
// every member's Balance, and ReplayBalances' whole map, must equal
// the journal fold. It returns the members in order, for the
// summary line.
func checkProjection(
	ctx context.Context,
	s *ledger.Store,
	running map[string]int64,
	f *findings,
) []string {
	members := make([]string, 0, len(running))
	for m := range running {
		members = append(members, m)
	}
	slices.Sort(members)
	for _, m := range members {
		got, err := s.Balance(ctx, m)
		if err != nil {
			f.add("member %s: Balance: %v", m, err)
			continue
		}
		if got != running[m] {
			f.add("member %s: Balance %d, journal replay %d",
				m, got, running[m])
		}
	}
	replay, err := s.ReplayBalances(ctx)
	if err != nil {
		f.add("ReplayBalances: %v", err)
		return members
	}
	for _, m := range members {
		if replay[m] != running[m] {
			f.add("member %s: ReplayBalances %d, journal fold %d",
				m, replay[m], running[m])
		}
	}
	if len(replay) != len(running) {
		f.add("ReplayBalances knows %d members, the journal "+
			"folds %d", len(replay), len(running))
	}
	return members
}
