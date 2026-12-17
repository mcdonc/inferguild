package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Metered is one finished job's metering row — the audit pairing
// PROTOCOL.md §6 names: the gateway's count (the metering authority,
// #33) beside the node's report (informational only, kept for
// audit). #34 and #35 post journal entries from the gateway's
// counts; #36 judges the pair. NodePrompt and NodeOutput are nil
// when no report arrived — a client-gone job or a dead connection
// has no report to keep.
type Metered struct {
	Job    string
	Member string
	Node   string
	Model  string
	// Prompt and Output are the gateway's own count of what it
	// relayed — the number balances move on.
	Prompt int64
	Output int64
	// NodePrompt and NodeOutput are the node's usage_report. Audit
	// data, never credit data.
	NodePrompt *int64
	NodeOutput *int64
}

// InsertMetered records a finished job's counts — one row per job,
// written once (every terminal path calls it; the table refuses
// UPDATE and DELETE the same way the journal does, and the primary
// key refuses a second row for the same job: a double-post on the
// terminal paths is a bug the store catches, not one it absorbs).
func (s *Store) InsertMetered(m Metered) error {
	if m.Job == "" || m.Member == "" || m.Node == "" || m.Model == "" {
		return fmt.Errorf("ledger: a metered row needs job, member, node, and model, not empty strings")
	}
	if m.Prompt < 0 || m.Output < 0 {
		return fmt.Errorf("ledger: the gateway's counts are non-negative, not %d/%d", m.Prompt, m.Output)
	}
	if (m.NodePrompt != nil && *m.NodePrompt < 0) || (m.NodeOutput != nil && *m.NodeOutput < 0) {
		return fmt.Errorf("ledger: the node's reported counts are non-negative, not %d/%d", deref(m.NodePrompt), deref(m.NodeOutput))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(
		"INSERT INTO metered_jobs (job, member, node, model, prompt, output, node_prompt, node_output, created) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)",
		m.Job, m.Member, m.Node, m.Model, m.Prompt, m.Output, m.NodePrompt, m.NodeOutput, formatTS(time.Now())); err != nil {
		return fmt.Errorf("ledger: metered %s: %w", m.Job, err)
	}
	return nil
}

// Metered reads a job's metering row. It returns (nil, nil) when
// the job was never recorded — an absent row is a fact callers
// distinguish from a broken store.
func (s *Store) Metered(job string) (*Metered, error) {
	if job == "" {
		return nil, fmt.Errorf("ledger: metered needs a job, not an empty string")
	}
	var m Metered
	var np, no sql.NullInt64
	err := s.db.QueryRow(
		"SELECT job, member, node, model, prompt, output, node_prompt, node_output FROM metered_jobs WHERE job = ?",
		job).Scan(&m.Job, &m.Member, &m.Node, &m.Model, &m.Prompt, &m.Output, &np, &no)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: metered %s: %w", job, err)
	}
	if np.Valid {
		v := np.Int64
		m.NodePrompt = &v
	}
	if no.Valid {
		v := no.Int64
		m.NodeOutput = &v
	}
	return &m, nil
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
