package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// Metered is one finished job's metering row — the audit pairing
// PROTOCOL.md §5 names: the gateway's count (the metering
// authority, #33) beside the node's report ("informational only …
// kept for audit, never used for credit"). #34 and #35 post
// journal entries from the gateway's counts; #36 judges the pair.
// NodePrompt and NodeOutput are nil when no report arrived — a
// client-gone job or a dead connection has no report to keep.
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
	// data, never credit data — nil when no report arrived: a dead
	// connection, a timeout, or a client that walked away mid-stream.
	// A done whose final chunks could not be written still carries
	// the report that did arrive.
	NodePrompt *int64
	NodeOutput *int64
	// NodeCached is the engine's measured prefix-cache hit count
	// (#257), which the node repacks from the engine's
	// usage.prompt_tokens_details.cached_tokens. Audit data like the
	// two above: the gateway narrows the billed prompt by the cached
	// share this implies, but the number never moves a balance on its
	// own. nil when no report arrived.
	NodeCached *int64
	// Sharpened is #36's verdict on this row: the measured delivery
	// rate exceeded the model's band, so the job is flagged for
	// review (#336). The credit is not denied — the entry posts as
	// earned — and the flag becomes a member event on the node
	// operator's tab. Recorded per node.
	Sharpened bool
	// Token is the API key's label (#133) — the app whose
	// credential authenticated the request. A leak is attributable
	// to its app here, not only in the guildhall's log. Empty for
	// the dev loop and for rows written before #133.
	Token string
	// Created is when the terminal path wrote the row — the
	// review queue's timestamp (#339).
	Created string
}

// InsertMetered records a finished job's counts — one row per job,
// written once (every terminal path calls it; the table refuses
// UPDATE, DELETE, and REPLACE the same way the journal does, and the
// primary key refuses a second row for the same job: a double-post
// on the terminal paths is a bug the store catches, not one it
// absorbs).
func (s *Store) InsertMetered(m Metered) error {
	if m.Job == "" || m.Member == "" || m.Node == "" || m.Model == "" {
		return fmt.Errorf(
			"ledger: a metered row needs job, member, node, and model, not empty " +
				"strings",
		)
	}
	if m.Prompt < 0 || m.Output < 0 {
		return fmt.Errorf(
			"ledger: the gateway's counts are non-negative, not %d/%d",
			m.Prompt,
			m.Output,
		)
	}
	if (m.NodePrompt != nil && *m.NodePrompt < 0) ||
		(m.NodeOutput != nil && *m.NodeOutput < 0) ||
		(m.NodeCached != nil && *m.NodeCached < 0) {
		return fmt.Errorf(
			"ledger: the node's reported counts are non-negative, not %d/%d/%d",
			deref(m.NodePrompt),
			deref(m.NodeOutput),
			deref(m.NodeCached),
		)
	}
	var sharpened int64
	if m.Sharpened {
		sharpened = 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.InsertMetered(context.Background(), queries.InsertMeteredParams{
		Job: m.Job, Member: m.Member, Node: m.Node, Model: m.Model,
		Prompt: m.Prompt, Output: m.Output,
		NodePrompt: nullInt64(m.NodePrompt), NodeOutput: nullInt64(m.NodeOutput),
		NodeCached: nullInt64(m.NodeCached),
		Created:    formatTS(time.Now()), Sharpened: sharpened, Token: m.Token,
	}); err != nil {
		return fmt.Errorf("ledger: metered %s: %w", m.Job, err)
	}
	return nil
}

// Metered reads a job's metering row. It returns (nil, nil) when
// the job was never recorded — an absent row is a fact callers
// distinguish from a broken store.
func (s *Store) Metered(job string) (*Metered, error) {
	if job == "" {
		return nil, fmt.Errorf(
			"ledger: metered needs a job, not an empty string",
		)
	}
	row, err := s.q.GetMetered(context.Background(), job)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: metered %s: %w", job, err)
	}
	return &Metered{
		Job: row.Job, Member: row.Member, Node: row.Node, Model: row.Model,
		Prompt: row.Prompt, Output: row.Output,
		NodePrompt: ptrInt64(
			row.NodePrompt,
		), NodeOutput: ptrInt64(row.NodeOutput),
		NodeCached: ptrInt64(row.NodeCached),
		Sharpened:  row.Sharpened != 0,
		Token:      row.Token,
		Created:    row.Created,
	}, nil
}

// FlaggedJobs is the founder's review queue (#339): every metered
// job the plausibility check marked sharpened, oldest first. The
// credit posted as earned for each, so a flagged job is a
// conversation to open, not a loss already taken. The rows carry the
// same shape Metered reads back — node report and all — so the
// review sees the audit pair beside the gateway's count.
func (s *Store) FlaggedJobs() ([]Metered, error) {
	rows, err := s.q.ListFlaggedJobs(context.Background())
	if err != nil {
		return nil, fmt.Errorf("ledger: flagged jobs: %w", err)
	}
	out := make([]Metered, 0, len(rows))
	for _, r := range rows {
		out = append(out, Metered{
			Job: r.Job, Member: r.Member, Node: r.Node, Model: r.Model,
			Prompt: r.Prompt, Output: r.Output,
			NodePrompt: ptrInt64(
				r.NodePrompt,
			), NodeOutput: ptrInt64(r.NodeOutput),
			NodeCached: ptrInt64(r.NodeCached),
			Sharpened:  r.Sharpened != 0,
			Token:      r.Token,
			Created:    r.Created,
		})
	}
	return out, nil
}

// MaxJobNum returns the largest job-id number the store carries —
// the maximum numeric suffix of the job column across metered_jobs
// and journal together. A restarted relay seeds its id counter with
// it, so a fresh process never mints a job id a previous process
// already recorded (#214): the ledger outlives the process, the
// counter does not, and an unseeded counter re-mints the old ids —
// each one refused by the row's primary key and the journal's
// per-job index. The parse takes SQLite's leading-numeric-prefix
// semantics: SUBSTR reads everything after the first `_`, and CAST
// extracts the longest numeric prefix from that. The only ids ever
// written to these tables are the relay's `j_<digits>` ids minted
// by nextID("j_"), and for those the parse is exact — so the max is
// exact for every id the store can hold. 0 when the store carries no
// numeric job suffix.
func (s *Store) MaxJobNum() (int64, error) {
	n, err := s.q.MaxJobNum(context.Background())
	if err != nil {
		return 0, fmt.Errorf("ledger: max job num: %w", err)
	}
	return n, nil
}

// nullInt64 and ptrInt64 translate between the store's honest
// nil-means-absent pointers and SQL's NULL, which sqlc models as
// sql.NullInt64.
func nullInt64(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func ptrInt64(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func deref(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}
