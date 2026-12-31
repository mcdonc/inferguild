// Model proposals (#119): the ledger side of the queue. The
// daemon's model.propose lands here as one row per member+model —
// the member's measured draft of a catalog entry. The founder's
// approve or deny decides the row; a decided row is a record
// (immutable by trigger, like every ledger record). A re-proposal
// replaces the open draft for that member+model in place — the
// queue always holds the member's newest word, never two.

package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/protocol"
)

// Proposal statuses. pending awaits the founder; approved and
// denied are the two decisions, and a decided row never moves
// again.
const (
	ProposalPending  = "pending"
	ProposalApproved = "approved"
	ProposalDenied   = "denied"
)

// ErrNotPending: no open draft answers that member+model — nothing
// queued there, or the founder already decided it. The HTTP
// surface maps it to 404.
var ErrNotPending = errors.New("no pending proposal for that member and model")

// Member-event kinds the proposal lifecycle writes (the visible
// record beside the row): the blessing and the honest no. The deny
// carries its reason as the detail; #126's verdict mail rides the
// same record. The delist (#473) is not a proposal decision — the
// entry left the Book of Rates after the blessing — but it records
// itself in the same visible list, the member's model history in one
// place.
const (
	EventModelApproved = "model_approved"
	EventModelDenied   = "model_denied"
	EventModelDelisted = "model_delisted"
)

// ModelProposal is one queued draft: the member and the node that
// proposed, the technical half of a ModelEntry (id, container,
// quant, context, engine, the measured file set), and the
// lifecycle. Files decodes to the proposal's own shape; the row
// stores it as JSON. Reason is the deny's required word; empty on
// approval. Params and VRAMTotalMB are the declared facts the
// tier suggestion will read at approve time (#536, once the hall
// lands it): the member's word, zero when unstated — the honest
// value, never a guess.
type ModelProposal struct {
	ID          int64
	Member      string
	Node        string
	Model       string
	Container   string
	Quant       string
	Context     int
	Engine      string
	Files       []protocol.ModelFile
	Status      string
	Reason      string
	ProposedAt  string
	DecidedAt   string
	Params      int
	VRAMTotalMB int
}

func proposalOf(r queries.ModelProposal) (ModelProposal, error) {
	var files []protocol.ModelFile
	if err := json.Unmarshal([]byte(r.Files), &files); err != nil {
		return ModelProposal{}, fmt.Errorf(
			"ledger: proposal %d (member %s, model %s): files JSON: %w",
			r.ID, r.Member, r.Model, err,
		)
	}
	return ModelProposal{
		ID:          r.ID,
		Member:      r.Member,
		Node:        r.Node,
		Model:       r.Model,
		Container:   r.Container,
		Quant:       r.Quant,
		Context:     int(r.Context),
		Engine:      r.Engine,
		Files:       files,
		Status:      r.Status,
		Reason:      r.Reason,
		ProposedAt:  r.ProposedAt,
		DecidedAt:   r.DecidedAt,
		Params:      int(r.Params),
		VRAMTotalMB: int(r.VramTotalMb),
	}, nil
}

// ProposeModel queues one draft: the member's newest word for that
// model id. An open draft for the same member+model is replaced in
// place — a corrected declared fact; a decided row is
// never touched, and a second draft after a decision opens fresh.
// now stamps the row.
//
// params and vramTotalMB are the declared facts (#536) the tier
// suggestion will read at approve time, once the hall lands it:
// the parameter count and the serving-box VRAM, the member's
// word. Zero is the honest unstated value; the daemon lane (#539)
// puts them on the frame and the hall's intake passes them
// through.
//
// It answers the row it wrote and the row it replaced: the open
// draft this write overwrote, or nil when the write opened the
// draft fresh. The read of the standing row happens under the same
// write lock as the upsert, so the replaced row is exactly the row
// the upsert overwrites — no decision or rival re-send lands
// between the two. An undecodable standing row is unknowable
// content: it answers as no standing draft, and the write below
// heals it with the member's newest word. The intake gates the
// founder's notice on the pair (#523): a re-send that replaced an
// identical standing draft is the member's same word arriving
// again, not a new draft to hear about.
func (s *Store) ProposeModel(
	ctx context.Context,
	member, node string,
	p *protocol.ModelPropose,
	params, vramTotalMB int,
	now time.Time,
) (ModelProposal, *ModelProposal, error) {
	// The frame carries no bytes (#541): the wire sub-issue removed
	// the container and file set from model.propose, so the row's
	// own columns write the empty shape — "" and a JSON null, the
	// same values the hall's intake wrote for a legacy frame's
	// cleared set. Rows written before the collapse keep whatever
	// they hold: a decided row is a record.
	filesJSON := "null"
	s.mu.Lock()
	defer s.mu.Unlock()
	var standing *ModelProposal
	open, err := s.q.GetPendingModelProposal(ctx,
		queries.GetPendingModelProposalParams{
			Member: member, Model: p.Model,
		},
	)
	if err == nil {
		if old, oerr := proposalOf(open); oerr == nil {
			standing = &old
		}
		// An undecodable standing row is unknowable content: it
		// answers as no standing draft, and the write below heals
		// it — the doorbell rings as fresh, which is honest, and
		// the queue converges on the word that can be read.
	} else if !errors.Is(err, sql.ErrNoRows) {
		return ModelProposal{}, nil, fmt.Errorf(
			"ledger: read standing draft: %w", err)
	}
	row, err := s.q.ProposeModel(ctx,
		queries.ProposeModelParams{
			Member:      member,
			Node:        node,
			Model:       p.Model,
			Container:   "",
			Quant:       p.Quant,
			Context:     int64(p.Context),
			Engine:      p.Engine,
			Files:       filesJSON,
			Params:      int64(params),
			VramTotalMb: int64(vramTotalMB),
			ProposedAt:  formatTS(now),
		},
	)
	if err != nil {
		return ModelProposal{}, nil, fmt.Errorf("ledger: propose model: %w", err)
	}
	written, err := proposalOf(row)
	if err != nil {
		return ModelProposal{}, nil, err
	}
	return written, standing, nil
}

// PendingProposal returns one open draft. nil, nil: the member+model
// pair has nothing pending — the caller's honest empty answer.
func (s *Store) PendingProposal(
	ctx context.Context,
	member, model string,
) (*ModelProposal, error) {
	row, err := s.q.GetPendingModelProposal(ctx,
		queries.GetPendingModelProposalParams{
			Member: member,
			Model:  model,
		},
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: read proposal: %w", err)
	}
	p, err := proposalOf(row)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// PendingProposals lists every open draft, oldest first — the
// founder's queue, one screen.
func (s *Store) PendingProposals(
	ctx context.Context,
) ([]ModelProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListPendingModelProposals(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: list proposals: %w", err)
	}
	out := make([]ModelProposal, 0, len(rows))
	for i := range rows {
		p, err := proposalOf(rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// PendingProposalsForModel lists every open draft for one model id
// — the collision read (§11): two proposals for one id with
// divergent declared facts is a founder-visible conflict, and this is how
// the queue shows its halves.
func (s *Store) PendingProposalsForModel(
	ctx context.Context,
	model string,
) ([]ModelProposal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListPendingModelProposalsForModel(
		ctx,
		model,
	)
	if err != nil {
		return nil, fmt.Errorf("ledger: list proposals: %w", err)
	}
	out := make([]ModelProposal, 0, len(rows))
	for i := range rows {
		p, err := proposalOf(rows[i])
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// DecideProposal moves one open draft to its decision: approved
// (reason empty) or denied (the reason is the deny's required
// word). ErrNotPending when nothing open answers the pair; a
// decided row refuses by the same gate (the store's trigger and
// this WHERE clause agree). now stamps the decision.
//
// entryID is the catalog entry the approval lands on — the
// proposal's own id, or the namespaced id a --as blessing chose.
// The approval writes it into the provenance table in the same
// transaction, the only record of which member stands behind which
// entry id (#473). A deny passes the empty string: nothing lands in
// the book, nothing is owned.
func (s *Store) DecideProposal(
	ctx context.Context,
	member, model, status, reason, entryID string,
	now time.Time,
) (ModelProposal, error) {
	if status != ProposalApproved && status != ProposalDenied {
		return ModelProposal{}, fmt.Errorf(
			"ledger: decide %s/%s: %q is not a decision (%s or %s)",
			member, model, status, ProposalApproved, ProposalDenied,
		)
	}
	if status == ProposalDenied && reason == "" {
		return ModelProposal{}, errors.New(
			"ledger: a deny carries its reason — the honest no says why",
		)
	}
	if status == ProposalApproved {
		reason = ""
	}
	// Decision and record commit together: a deny whose event insert
	// failed must not leave a decided row with no reason recorded —
	// the founder's retry would answer ErrNotPending and the honest
	// no would never land (#126's mail rides this record).
	return inTx(s, ctx, func(q *queries.Queries) (ModelProposal, error) {
		row, err := q.DecideModelProposal(ctx,
			queries.DecideModelProposalParams{
				Status:    status,
				Reason:    reason,
				DecidedAt: formatTS(now),
				Member:    member,
				Model:     model,
			},
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ModelProposal{}, ErrNotPending
		}
		if err != nil {
			return ModelProposal{}, fmt.Errorf("ledger: decide proposal: %w", err)
		}
		// The decision records itself in the member's visible events —
		// the approve and the honest no both land there (#126's verdict
		// mail rides the same record).
		kind, detail := EventModelApproved, model
		if status == ProposalDenied {
			kind = EventModelDenied
			detail = model + ": " + reason
		}
		if _, err := q.InsertMemberEvent(ctx,
			queries.InsertMemberEventParams{
				Ts:     formatTS(time.Now()),
				Member: member,
				Kind:   kind,
				Detail: detail,
			}); err != nil {
			return ModelProposal{}, fmt.Errorf(
				"ledger: decide proposal: record event: %w", err,
			)
		}
		// The blessing's provenance rides the same transaction (#473):
		// the entry id the approval chose, the member who stands behind
		// it. A deny and an approval without an entry id record none.
		if status == ProposalApproved && entryID != "" {
			if err := q.InsertCatalogOwnership(ctx,
				queries.InsertCatalogOwnershipParams{
					EntryID: entryID, Member: member,
				}); err != nil {
				return ModelProposal{}, fmt.Errorf(
					"ledger: decide proposal: provenance: %w", err,
				)
			}
		}
		return proposalOf(row)
	})
}

// OwnsCatalogEntry reports whether the member stands behind the
// catalog entry: a provenance row from their blessing (#473). The
// answer is strict — only a recorded blessing counts. A delist
// deletes the entry's rows (RecordModelDelisted), so an entry the
// founder re-adds by hand after a delist has no owner, and a
// blessing under a namespaced --as id answers false for the plain
// id. Entries blessed before the provenance table existed carry no
// row and answer false too: the founder pulls those through the
// delist route's founder gate (#504), which asks this first and
// the founder's mark second. The check used to fall back to the
// approved-proposal rows, but a proposal row cannot tell whether
// its blessing produced the entry now in the book, so the fallback
// let a member delist a founder-curated entry under the same id; it
// is gone.
func (s *Store) OwnsCatalogEntry(
	ctx context.Context, entryID, member string,
) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err := s.q.CountCatalogOwnership(ctx,
		queries.CountCatalogOwnershipParams{
			EntryID: entryID, Member: member,
		})
	if err != nil {
		return false, fmt.Errorf(
			"ledger: ownership of %s: %w", entryID, err,
		)
	}
	return n > 0, nil
}

// RecordModelDelisted writes the delist's visible record (#473):
// the model left the Book of Rates at member's own hand. The
// catalog file is the act; this event is the member's history of it.
// It also deletes the entry's provenance rows in the same
// transaction. The entry has left the book, so no one owns it
// anymore. If the founder re-adds the same id later, it is a fresh
// entry with no owner, and the member who delisted it before cannot
// delist it again. Without the delete, a sticky provenance row
// would hand the member ownership of the founder's new entry.
//
// The member's row is ensured first: the founder's first token
// (guildhall token issue) writes no members row, and the events
// table refers to members (#504). When founder is set, the act was
// the founder's pull of an entry the member did not propose
// (#504), and every owner the entry had gets an event too, saying
// who pulled it: the owner's history must show the model leaving.
func (s *Store) RecordModelDelisted(
	ctx context.Context, member, model string, founder bool, now time.Time,
) error {
	return s.WithTx(ctx, func(q *queries.Queries) error {
		if err := q.EnsureMember(ctx, queries.EnsureMemberParams{
			Name: member, Created: formatTS(now),
		}); err != nil {
			return fmt.Errorf("ledger: record delist: ensure %s: %w", member, err)
		}
		owners, err := q.ListCatalogOwners(ctx, model)
		if err != nil {
			return fmt.Errorf("ledger: delist ownership: %w", err)
		}
		if err := q.DeleteCatalogOwnership(ctx, model); err != nil {
			return fmt.Errorf("ledger: delist ownership: %w", err)
		}
		if _, err := q.InsertMemberEvent(ctx,
			queries.InsertMemberEventParams{
				Ts:     formatTS(now),
				Member: member,
				Kind:   EventModelDelisted,
				Detail: model,
			}); err != nil {
			return fmt.Errorf("ledger: record delist: %w", err)
		}
		if !founder {
			return nil
		}
		for _, owner := range owners {
			if owner == member {
				continue
			}
			if _, err := q.InsertMemberEvent(ctx,
				queries.InsertMemberEventParams{
					Ts:     formatTS(now),
					Member: owner, Kind: EventModelDelisted,
					Detail: model + " (pulled by the founder)",
				}); err != nil {
				return fmt.Errorf(
					"ledger: record delist for %s: %w", owner, err)
			}
		}
		return nil
	})
}

// MemberEvent is one visible record in a member's history: the
// blessing, the honest no, the delist, and the other acts the hall
// records under the member's name.
type MemberEvent struct {
	ID     int64
	Ts     string
	Member string
	Kind   string
	Detail string
}

// MemberEvents lists the member's visible records, oldest first —
// the history read beside the proposal view.
func (s *Store) MemberEvents(
	ctx context.Context, member string,
) ([]MemberEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListMemberEvents(ctx, member)
	if err != nil {
		return nil, fmt.Errorf(
			"ledger: events for %s: %w", member, err,
		)
	}
	out := make([]MemberEvent, 0, len(rows))
	for _, r := range rows {
		out = append(out, MemberEvent{
			ID:     r.ID,
			Ts:     r.Ts,
			Member: r.Member,
			Kind:   r.Kind,
			Detail: r.Detail,
		})
	}
	return out, nil
}

// ProposalsFor lists every proposal row a member stands behind —
// pending, approved, and denied alike — newest first. The tab
// (#157) reads it as the record view: what this member's machines
// proposed and where each stands. A member with no proposals gets
// an empty list, not an error.
func (s *Store) ProposalsFor(
	ctx context.Context, member string,
) ([]ModelProposal, error) {
	if member == "" {
		return nil, fmt.Errorf(
			"ledger: proposals for a member needs a name",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListModelProposalsForMember(ctx, member)
	if err != nil {
		return nil, fmt.Errorf(
			"ledger: proposals for %s: %w", member, err,
		)
	}
	out := make([]ModelProposal, 0, len(rows))
	for _, r := range rows {
		p, err := proposalOf(r)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}
