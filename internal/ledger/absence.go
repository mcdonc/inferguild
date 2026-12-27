// Absence (#122): the doorbell sweep's persistence — what the hall
// last observed holding, the open episodes, and the owner-mail
// daily cap. Operational state, not records: rows move forward as
// the presence they name keeps holding, and rows for nodes, models,
// and resolved conditions are deleted, not archived. Nothing here
// answers an audit question (the journal and the immutable records
// do that); the tables only keep the sweep from re-nagging after a
// restart, so an episode the daily cap held overnight still sends
// the next day, and a quiet spell dates its mail from when the
// presence actually stopped.

package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// The absence episode's kinds: 'node' is the owner mail's episode —
// the member's beadle gone quiet (disconnected past the hold, or a
// cataloged slot vanished while the node stayed up); 'model' is the
// founder's — a catalog promise no connected node serves.
const (
	AbsenceNode  = "node"
	AbsenceModel = "model"
)

// AbsenceSeen is one observation: a node's session (Model "" when
// the row is the node's own) or one cataloged model's
// advertisement, and when the sweep last saw it hold. A row whose
// LastSeen stops moving is the absence clock.
type AbsenceSeen struct {
	Node     string
	Model    string
	LastSeen time.Time
}

// AbsenceEpisode is one open doorbell. Subject is the node id (the
// owner mail's episode) or the model id (the founder's); Detail
// names the last serving node on the model kind. OpenedAt is when
// the condition began — the last-seen the absence counts from — and
// MailedAt is when the answering mail actually left. A zero
// MailedAt is a detected episode whose mail has not gone out yet:
// the daily cap may hold an owner episode overnight, and a dead
// relay holds any episode until the send succeeds.
type AbsenceEpisode struct {
	Subject  string
	Kind     string
	Detail   string
	OpenedAt time.Time
	MailedAt time.Time
}

// Mailed reads whether the episode's mail has gone out: a false
// Mailed is a detected episode still waiting for its send — the
// daily cap may hold it overnight, a dead relay holds it longer.
func (e AbsenceEpisode) Mailed() bool {
	return !e.MailedAt.IsZero()
}

// SetAbsenceSeen moves one observed presence's last-seen forward.
func (s *Store) SetAbsenceSeen(
	ctx context.Context, node, model string, at time.Time,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.UpsertAbsenceSeen(ctx,
		queries.UpsertAbsenceSeenParams{
			Node: node, Model: model, LastSeen: formatTS(at),
		}); err != nil {
		return fmt.Errorf("ledger: absence seen %s/%s: %w", node, model, err)
	}
	return nil
}

// AbsenceSeen returns every observation, ordered by node then model.
func (s *Store) AbsenceSeen(ctx context.Context) ([]AbsenceSeen, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListAbsenceSeen(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: absence seen list: %w", err)
	}
	out := make([]AbsenceSeen, 0, len(rows))
	for i := range rows {
		t, err := parseTS(rows[i].LastSeen)
		if err != nil {
			return nil, fmt.Errorf("ledger: absence seen %s/%s: %w",
				rows[i].Node, rows[i].Model, err)
		}
		out = append(out, AbsenceSeen{
			Node: rows[i].Node, Model: rows[i].Model, LastSeen: t,
		})
	}
	return out, nil
}

// DropAbsenceNode forgets every observation of one node — the
// revoked or unbound node's rows are the sweep's garbage, not its
// history.
func (s *Store) DropAbsenceNode(ctx context.Context, node string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.DeleteAbsenceSeenNode(ctx, node); err != nil {
		return fmt.Errorf("ledger: absence drop node %s: %w", node, err)
	}
	return nil
}

// DropAbsenceSeen forgets one model's observation on one node — the
// model left the catalog, so the slot is no longer the guild's to
// promise.
func (s *Store) DropAbsenceSeen(
	ctx context.Context, node, model string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.q.DeleteAbsenceSeenModel(ctx,
		queries.DeleteAbsenceSeenModelParams{Node: node, Model: model}); err != nil {
		return fmt.Errorf("ledger: absence drop seen %s/%s: %w",
			node, model, err)
	}
	return nil
}

// SetAbsenceEpisode stores one episode whole: the upsert is the
// episode's only writer shape — the sweep reads, decides, and writes
// the row back, so no field-level partial update exists to drift.
func (s *Store) SetAbsenceEpisode(
	ctx context.Context,
	ep AbsenceEpisode,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	mailed := ""
	if ep.Mailed() {
		mailed = formatTS(ep.MailedAt)
	}
	if err := s.q.UpsertAbsenceEpisode(ctx,
		queries.UpsertAbsenceEpisodeParams{
			Subject: ep.Subject, Kind: ep.Kind, Detail: ep.Detail,
			OpenedAt: formatTS(ep.OpenedAt), MailedAt: mailed,
		}); err != nil {
		return fmt.Errorf("ledger: absence episode %s/%s: %w",
			ep.Kind, ep.Subject, err)
	}
	return nil
}

// AbsenceEpisode reads one episode; ok is false when none is open.
func (s *Store) AbsenceEpisode(
	ctx context.Context, subject, kind string,
) (AbsenceEpisode, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.q.GetAbsenceEpisode(ctx,
		queries.GetAbsenceEpisodeParams{Subject: subject, Kind: kind})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return AbsenceEpisode{}, false, nil
		}
		return AbsenceEpisode{}, false,
			fmt.Errorf("ledger: absence episode %s/%s: %w",
				kind, subject, err)
	}
	ep, err := episodeOf(r)
	if err != nil {
		return AbsenceEpisode{}, false, err
	}
	return ep, true, nil
}

// AbsenceEpisodes returns every open episode, ordered by kind then
// subject — the sweep's GC pass walks it to forget episodes whose
// subject the hall no longer tracks.
func (s *Store) AbsenceEpisodes(ctx context.Context) ([]AbsenceEpisode, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListAbsenceEpisodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: absence episodes: %w", err)
	}
	out := make([]AbsenceEpisode, 0, len(rows))
	for i := range rows {
		ep, err := episodeOf(rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, ep)
	}
	return out, nil
}

// DropAbsenceEpisode closes one episode: the subject reappeared, or
// the hall no longer tracks it. Nothing keeps a closed episode —
// recurrence after a fresh hold opens a fresh row.
func (s *Store) DropAbsenceEpisode(
	ctx context.Context, subject, kind string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.DeleteAbsenceEpisode(ctx,
		queries.DeleteAbsenceEpisodeParams{
			Subject: subject, Kind: kind,
		}); err != nil {
		return fmt.Errorf("ledger: absence drop episode %s/%s: %w",
			kind, subject, err)
	}
	return nil
}

// AbsenceOwnerMailDay reads the UTC day of the member's last owner
// mail — the daily cap's memory. ok is false when the member has
// been mailed nothing yet.
func (s *Store) AbsenceOwnerMailDay(
	ctx context.Context, member string,
) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	day, err := s.q.GetAbsenceOwnerDay(ctx, member)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false,
			fmt.Errorf("ledger: absence owner day %s: %w", member, err)
	}
	return day, true, nil
}

// SetAbsenceOwnerMailDay records the UTC day a member's owner mail
// went out — the cap's write. The sweep sets it only after the send
// succeeded, so a dead relay holds the episode open instead of
// spending the member's day on nothing.
func (s *Store) SetAbsenceOwnerMailDay(
	ctx context.Context, member, day string,
) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.SetAbsenceOwnerDay(ctx,
		queries.SetAbsenceOwnerDayParams{Member: member, Day: day}); err != nil {
		return fmt.Errorf("ledger: absence owner day %s: %w", member, err)
	}
	return nil
}

func episodeOf(r queries.AbsenceEpisode) (AbsenceEpisode, error) {
	opened, err := parseTS(r.OpenedAt)
	if err != nil {
		return AbsenceEpisode{}, fmt.Errorf(
			"ledger: absence episode %s/%s opened: %w",
			r.Kind, r.Subject, err)
	}
	ep := AbsenceEpisode{
		Subject:  r.Subject,
		Kind:     r.Kind,
		Detail:   r.Detail,
		OpenedAt: opened,
	}
	if r.MailedAt != "" {
		mailed, err := parseTS(r.MailedAt)
		if err != nil {
			return AbsenceEpisode{}, fmt.Errorf(
				"ledger: absence episode %s/%s mailed: %w",
				r.Kind, r.Subject, err)
		}
		ep.MailedAt = mailed
	}
	return ep, nil
}
