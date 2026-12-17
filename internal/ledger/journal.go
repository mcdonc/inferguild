package ledger

import (
	"fmt"
	"time"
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
}

// Append writes one journal entry and returns its id — the only way
// journal rows appear. The database's foreign keys refuse a ghost
// member, and the entry is committed whole: an appended entry never
// changes (the triggers refuse UPDATE and DELETE).
func (s *Store) Append(e Entry) (int64, error) {
	if e.Debit == "" || e.Credit == "" {
		return 0, fmt.Errorf("ledger: an entry needs debit and credit members, not empty strings")
	}
	if e.Kind == "" {
		return 0, fmt.Errorf("ledger: an entry needs a kind — what it is for")
	}
	if e.Groats < 0 {
		return 0, fmt.Errorf("ledger: an entry's groats are a magnitude (debit → credit), not %d", e.Groats)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(
		"INSERT INTO journal (ts, debit, credit, groats, kind, job, node, model) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		formatTS(time.Now()), e.Debit, e.Credit, e.Groats, e.Kind, e.Job, e.Node, e.Model)
	if err != nil {
		return 0, fmt.Errorf("ledger: append %s → %s %d (%s): %w", e.Debit, e.Credit, e.Groats, e.Kind, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("ledger: append %s → %s %d: entry id: %w", e.Debit, e.Credit, e.Groats, err)
	}
	return id, nil
}

// Balance is a member's balance as the SQL projection over the
// journal. Negative is what the member owes the guild's other
// members (spending); positive is what they owe the member
// (earning). Nothing stores a balance — ReplayBalances is the
// source of truth this projection must always agree with, and
// because neither is a stored number, neither can drift.
func (s *Store) Balance(member string) (int64, error) {
	if member == "" {
		return 0, fmt.Errorf("ledger: balance needs a member, not an empty string")
	}
	var bal int64
	err := s.db.QueryRow(
		`SELECT COALESCE(SUM(CASE WHEN credit = ? THEN groats ELSE 0 END), 0)
		      - COALESCE(SUM(CASE WHEN debit  = ? THEN groats ELSE 0 END), 0)
		 FROM journal`, member, member).Scan(&bal)
	if err != nil {
		return 0, fmt.Errorf("ledger: balance for %s: %w", member, err)
	}
	return bal, nil
}

// ReplayBalances rebuilds every balance from the journal alone, in
// entry order — the proof the store is swappable by replay: the
// storage engine is a detail, the journal is the truth. A member
// absent from the map has no journal entries (Balance returns 0 for
// it); the map's values sum to zero after any well-formed sequence.
func (s *Store) ReplayBalances() (map[string]int64, error) {
	rows, err := s.db.Query("SELECT debit, credit, groats FROM journal ORDER BY entry")
	if err != nil {
		return nil, fmt.Errorf("ledger: replay: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int64)
	for rows.Next() {
		var debit, credit string
		var groats int64
		if err := rows.Scan(&debit, &credit, &groats); err != nil {
			return nil, fmt.Errorf("ledger: replay: %w", err)
		}
		out[debit] -= groats
		out[credit] += groats
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: replay: %w", err)
	}
	return out, nil
}

// entryCount exists for the discipline tests: the concurrency pin
// asserts every appended entry survived, which the zero-sum alone
// cannot see (a lost entry leaves the projection and the replay
// agreeing on the wrong number).
func (s *Store) entryCount() (int64, error) {
	var n int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM journal").Scan(&n); err != nil {
		return 0, fmt.Errorf("ledger: entry count: %w", err)
	}
	return n, nil
}

// meteredCount is entryCount's twin for the metering table.
func (s *Store) meteredCount() (int64, error) {
	var n int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM metered_jobs").Scan(&n); err != nil {
		return 0, fmt.Errorf("ledger: metered count: %w", err)
	}
	return n, nil
}
