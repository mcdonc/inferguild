package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// Entry is one double-entry line: groats move from debit to credit.
// Debit and credit are member names; both directions are members'
// balances moving, so the sum over all entries is zero for every
// single entry — mutual credit has no minting sink (DESIGN: "All
// balances sum to ≈ 0. Every positive balance is someone's debt").
// A self-dealt job posts debit and credit as the same account: the
// entry exists for audit, the balance is unchanged.
type Entry struct {
	Debit  string
	Credit string
	Groats int64
	Kind   string // what the entry is for — the writers' vocabulary
	Job    string // provenance, when the entry came from a relayed job
	Node   string
	Model  string
	Voided bool   // #36: the credit leg earned nothing — a burn, audit-visible
	Note   string // #263: an optional one-line record on the entry (gifts)
	// the read half: Entries fills it; Append assigns it and returns it separately
	ID int64
}

// Append writes one journal entry and returns its id — the store's
// single-entry write path (the gift verb appends its own entry
// inside its transaction, #263). The database's foreign keys refuse
// a ghost member, and the entry is committed whole: an appended
// entry never changes (the triggers refuse UPDATE, DELETE, and
// REPLACE).
func (s *Store) Append(ctx context.Context, e Entry) (int64, error) {
	if e.Debit == "" || e.Credit == "" {
		return 0, fmt.Errorf(
			"ledger: an entry needs debit and credit members, not empty strings",
		)
	}
	if e.Kind == "" {
		return 0, fmt.Errorf("ledger: an entry needs a kind — what it is for")
	}
	if e.Groats < 0 {
		return 0, fmt.Errorf(
			"ledger: an entry's groats are a magnitude (debit → credit), not %d",
			e.Groats,
		)
	}
	var voided int64
	if e.Voided {
		voided = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.q.AppendEntry(ctx, queries.AppendEntryParams{
		Ts:     formatTS(time.Now()),
		Debit:  e.Debit,
		Credit: e.Credit,
		Groats: e.Groats,
		Kind:   e.Kind,
		Job:    e.Job,
		Node:   e.Node,
		Model:  e.Model,
		Voided: voided,
		Note:   e.Note,
	})
	if err != nil {
		return 0, fmt.Errorf(
			"ledger: append %s → %s %d (%s): %w",
			e.Debit,
			e.Credit,
			e.Groats,
			e.Kind,
			err,
		)
	}
	return id, nil
}

// Balance is a member's balance as the SQL projection over the
// journal. Negative is what the member owes the guild's other
// members (spending); positive is what they owe the member
// (earning). A voided entry's credit leg counts nowhere: the
// debit stands, the counterparty earned nothing, and the burn is
// the sum dipping below zero (DESIGN's "All balances sum to ≈ 0" —
// the ≈ is the voided credit). Nothing stores a balance —
// ReplayBalances is the source of truth this projection must
// always agree with, and because neither is a stored number,
// neither can drift.
func (s *Store) Balance(ctx context.Context, member string) (int64, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"ledger: balance needs a member, not an empty string",
		)
	}
	bal, err := s.q.BalanceOf(ctx, queries.BalanceOfParams{
		Credit: member, Debit: member,
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: balance for %s: %w", member, err)
	}
	return bal, nil
}

// Entries is the journal's read: every entry in append order,
// ids filled — the shape #34's tests and the later member-facing
// surfaces read. The list is whole; callers paginate when it
// grows.
func (s *Store) Entries(ctx context.Context) ([]Entry, error) {
	rows, err := s.q.ListJournal(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: entries: %w", err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, Entry{
			ID: r.Entry, Debit: r.Debit, Credit: r.Credit, Groats: r.Groats,
			Kind: r.Kind, Job: r.Job, Node: r.Node, Model: r.Model,
			Voided: r.Voided != 0, Note: r.Note,
		})
	}
	return out, nil
}

// ReplayBalances rebuilds every balance from the journal alone, in
// entry order — the proof the store is swappable by replay: the
// storage engine is a detail, the journal is the truth. A member
// absent from the map has no journal entries (Balance returns 0 for
// it); with no voided entries the map's values sum to zero, and a
// voided credit dips the sum below zero by exactly its groats —
// the burn, honest because no minting sink absorbs it.
func (s *Store) ReplayBalances(ctx context.Context) (map[string]int64, error) {
	rows, err := s.q.ReplayJournal(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: replay: %w", err)
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.Debit] -= r.Groats
		if r.Voided == 0 {
			out[r.Credit] += r.Groats
		}
	}
	return out, nil
}

// Earnings is a member's credited total: every non-voided credit
// leg that names the member, summed, less the refunds a manual
// reversal (#339) debited back off them — what serving others has
// truly paid them, the number the account surface shows beside the
// balance (#55). A refund is not earnings in either direction: the
// requester who receives it did not serve for it, and the operator
// who gives it back did not keep it. Gift credits are not earnings
// (#263): a gift is given, not served for. Draw credits are neither
// (#266): a draw is the box funding a member's shortfall, given by
// the club, not served for — counting it would show drawn groats as
// serving income on the member's tab. Sweep credits are the box's
// receipts and pay no member's tab either. Like Balance it is a
// projection over the journal alone; a member with no entries has
// earned 0. A self-dealt entry (the member on both legs) counts here
// and nets to nothing on the balance — the audit entry exists, the
// account does not move.
func (s *Store) Earnings(ctx context.Context, member string) (int64, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"ledger: earnings needs a member, not an empty string",
		)
	}
	e, err := s.q.EarningsOf(ctx, queries.EarningsOfParams{
		Credit: member, Debit: member,
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: earnings for %s: %w", member, err)
	}
	return e, nil
}

// EntriesFor is the member's slice of the journal — every entry
// whose debit or credit leg names the member, newest first, capped
// at limit rows (0: the default cap, tabLimit). The tab (#157)
// reads it; the whole-journal read stays Entries'.
func (s *Store) EntriesFor(
	ctx context.Context, member string, limit int,
) ([]Entry, error) {
	if member == "" {
		return nil, fmt.Errorf(
			"ledger: entries for a member needs a name",
		)
	}
	if limit <= 0 {
		limit = tabLimit
	}
	rows, err := s.q.ListJournalForMember(ctx,
		queries.ListJournalForMemberParams{
			Debit:  member,
			Credit: member,
			Limit:  int64(limit),
		})
	if err != nil {
		return nil, fmt.Errorf("ledger: entries for %s: %w", member, err)
	}
	out := make([]Entry, 0, len(rows))
	for _, r := range rows {
		out = append(out, Entry{
			ID: r.Entry, Debit: r.Debit, Credit: r.Credit, Groats: r.Groats,
			Kind: r.Kind, Job: r.Job, Node: r.Node, Model: r.Model,
			Voided: r.Voided != 0, Note: r.Note,
		})
	}
	return out, nil
}

// The list is a pull-record view, not a bulk export; a member who
// wants more history asks the founder. The cap is display-sized
// (#334): the tab renders the last ~20 entries, not the journal.
const tabLimit = 20
