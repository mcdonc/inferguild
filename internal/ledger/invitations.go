// Invitations (#117): the ledger side of the two-member
// attestation. A draft is a row; the cosign moves it to signed; the
// mint moves it to minted and only then carries a code — the
// update queries' WHERE clauses are the two-signature gate, so no
// code can exist on a row that is not signed, and no row mints
// twice. The attested fields (invitee, email, reason, sponsor,
// drafted_at) are immutable by trigger; the lifecycle is the only
// thing an update may move.
//
// The elevation mark rides the same store: members.elevated holds
// the founding-cohort mark, and the member_events row beside it
// carries the assembly decision — the visible event the issue
// promises.

package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// Invitation lifecycle statuses. drafted awaits the cosign, signed
// awaits the mint (the mint follows the cosign immediately in the
// surfaces; the state exists so the gate is a fact in the store,
// not an ordering hope in a handler), minted carries the code.
const (
	StatusDrafted = "drafted"
	StatusSigned  = "signed"
	StatusMinted  = "minted"
)

// Errors the invitation methods answer with, mapped by the HTTP
// surface to statuses.
var (
	// ErrNotDraftable: the invitation is past the draft stage —
	// already signed or minted — and cannot take a first cosign.
	ErrNotDraftable = errors.New("invitation is past the draft stage")
	// ErrSelfCosign: the sponsor tried to be their own cosigner. The
	// store refuses it — an invitation is two members' word, and
	// the gate is a fact in the database, not a handler's habit.
	ErrSelfCosign = errors.New("the cosigner must be someone other " +
		"than the sponsor")
	// ErrNotSignable: the invitation has not gathered both
	// signatures, so no code can mint.
	ErrNotSignable = errors.New("invitation is not signed for minting")
	// ErrNotGrantable: the code is not a live, unexpired, unspent
	// minted code.
	ErrNotGrantable = errors.New("invitation code is not grantable")
)

// Invitation is one attestation row: who vouched for whom, for
// whom, why, and where the lifecycle stands. Times are the store's
// fixed-width UTC strings; Cosigner, MintedAt, Expires, GrantedAt,
// and TokenHash are empty until their lifecycle step lands. Code is
// empty until the mint — the two-signature gate's teeth. TokenHash is
// the minted member token's fingerprint, written by the grant (#120):
// the accepted account answers through the chain down to the key
// it minted, and the founder can match the row to the keys-file
// entry that holds the same hash.
type Invitation struct {
	ID         int64
	Invitee    string
	Email      string
	Reason     string
	Sponsor    string
	Cosigner   string
	Status     string
	Code       string
	DraftedAt  string
	CosignedAt string
	MintedAt   string
	Expires    string
	GrantedAt  string
	TokenHash  string
}

func invitationOf(r queries.Invitation) Invitation {
	return Invitation{
		ID:         r.ID,
		Invitee:    r.Invitee,
		Email:      r.Email,
		Reason:     r.Reason,
		Sponsor:    r.Sponsor,
		Cosigner:   r.Cosigner.String,
		Status:     r.Status,
		Code:       r.Code,
		DraftedAt:  r.DraftedAt,
		CosignedAt: r.CosignedAt,
		MintedAt:   r.MintedAt,
		Expires:    r.Expires,
		GrantedAt:  r.GrantedAt,
		TokenHash:  r.TokenHash,
	}
}

// DraftInvitation records a sponsor's draft: the attested fields
// land once and never change. The sponsor must be a member — the
// foreign key refuses a ghost, and the caller has ensured the name
// exists before this call.
func (s *Store) DraftInvitation(
	ctx context.Context,
	invitee, email, reason, sponsor string,
) (*Invitation, error) {
	if invitee == "" || email == "" || sponsor == "" {
		return nil, fmt.Errorf(
			"ledger: a draft needs invitee, email, and sponsor, not empty " +
				"strings",
		)
	}
	if reason == "" {
		return nil, fmt.Errorf(
			"ledger: a draft needs a reason — the invitee and the founder " +
				"will both read it",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseSystemInvitee(ctx, "draft invitation", invitee); err != nil {
		return nil, err
	}
	r, err := s.q.DraftInvitation(ctx,
		queries.DraftInvitationParams{
			Invitee:   invitee,
			Email:     email,
			Reason:    reason,
			Sponsor:   sponsor,
			DraftedAt: formatTS(time.Now()),
		})
	if err != nil {
		return nil, fmt.Errorf("ledger: draft invitation: %w", err)
	}
	inv := invitationOf(r)
	return &inv, nil
}

// refuseSystemInvitee refuses an invitee that is the club's account
// (#264): an invitation to the common box would mint a code that
// could never be redeemed, and a dead-end code is one the
// attestation should never reach. The box is not an invitee. The
// caller holds the store's lock; the read runs under it.
func (s *Store) refuseSystemInvitee(
	ctx context.Context, verb, invitee string,
) error {
	r, err := s.q.GetMember(ctx, invitee)
	if err == nil && r.System != 0 {
		return fmt.Errorf(
			"ledger: %s: %w — %s is not an invitee",
			verb, ErrSystemMember, invitee,
		)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("ledger: %s: member %s: %w", verb, invitee, err)
	}
	return nil
}

// SelfExecuteInvitation records the founder's prerogative: sponsor
// and cosigner are both the founder, and the code is minted in the
// same insert — a one-member guild has no distinct cosigner to wait
// for, and no half-approved row ever exists.
func (s *Store) SelfExecuteInvitation(
	ctx context.Context,
	invitee, email, reason, founder, code string,
	expires time.Time,
) (*Invitation, error) {
	if invitee == "" || email == "" || reason == "" || founder == "" ||
		code == "" {
		return nil, fmt.Errorf(
			"ledger: a self-executed invitation needs invitee, email, reason, " +
				"founder, and code, not empty strings",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.refuseSystemInvitee(
		ctx, "self-execute invitation", invitee,
	); err != nil {
		return nil, err
	}
	now := formatTS(time.Now())
	r, err := s.q.SelfExecuteInvitation(ctx,
		queries.SelfExecuteInvitationParams{
			Invitee:    invitee,
			Email:      email,
			Reason:     reason,
			Sponsor:    founder,
			Cosigner:   sql.NullString{String: founder, Valid: true},
			Code:       code,
			DraftedAt:  now,
			CosignedAt: now,
			MintedAt:   now,
			Expires:    formatTS(expires),
		})
	if err != nil {
		return nil, fmt.Errorf("ledger: self-execute invitation: %w", err)
	}
	inv := invitationOf(r)
	return &inv, nil
}

// CosignInvitation records the second signature. The update's WHERE
// clause is the gate: only a drafted row with no cosigner and a
// different sponsor moves, so a racing or repeated cosign fails
// instead of overwriting, and the rubber stamp — the sponsor vouching
// for their own invitation — is refused by the store, not by
// convention. The cosigner must be a member (the foreign key refuses
// a ghost).
func (s *Store) CosignInvitation(
	ctx context.Context,
	id int64,
	cosigner string,
) (*Invitation, error) {
	if cosigner == "" {
		return nil, fmt.Errorf(
			"ledger: a cosign needs a cosigner, not an empty string",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// A legacy drafted invitation can still name the box (#264):
	// refuse it here so the dead-end code never reaches cosign or
	// mint. The draft verbs already refuse; this closes the
	// pre-#264 upgrade path the delta review flagged.
	inv, err := s.invitation(ctx, id)
	if err != nil {
		return nil, err
	}
	if inv != nil {
		if err := s.refuseSystemInvitee(
			ctx, "cosign invitation", inv.Invitee,
		); err != nil {
			return nil, err
		}
	}
	if _, cerr := s.q.CosignInvitation(ctx,
		queries.CosignInvitationParams{
			Cosigner:   sql.NullString{String: cosigner, Valid: true},
			CosignedAt: formatTS(time.Now()),
			ID:         id,
			Sponsor:    cosigner,
		}); cerr != nil {
		if errors.Is(cerr, sql.ErrNoRows) {
			// The gate refused: the row is past the draft stage, or
			// the sponsor tried to cosign their own draft. The
			// distinction is a read, not a guess.
			if cur, gerr := s.invitation(ctx, id); gerr == nil && cur != nil &&
				cur.Sponsor == cosigner && cur.Status == StatusDrafted {
				return nil, ErrSelfCosign
			}
			return nil, ErrNotDraftable
		}
		return nil, fmt.Errorf("ledger: cosign invitation %d: %w", id, cerr)
	}
	return s.invitation(ctx, id)
}

// MintInvitation moves a signed row to minted and stamps the code
// and its expiry. The WHERE clause refuses anything but a signed,
// code-less row: no code exists before both signatures, and no row
// mints twice.
func (s *Store) MintInvitation(
	ctx context.Context,
	id int64,
	code string,
	expires time.Time,
) (*Invitation, error) {
	if code == "" {
		return nil, fmt.Errorf(
			"ledger: a mint needs a code, not an empty string",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.q.MintInvitation(ctx,
		queries.MintInvitationParams{
			Code:     code,
			MintedAt: formatTS(time.Now()),
			Expires:  formatTS(expires),
			ID:       id,
		}); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotSignable
		}
		return nil, fmt.Errorf("ledger: mint invitation %d: %w", id, err)
	}
	return s.invitation(ctx, id)
}

// Invitation reads one row by id.
func (s *Store) Invitation(ctx context.Context, id int64) (*Invitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invitation(ctx, id)
}

func (s *Store) invitation(ctx context.Context, id int64) (*Invitation, error) {
	r, err := s.q.GetInvitation(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: invitation %d: %w", id, err)
	}
	inv := invitationOf(r)
	return &inv, nil
}

// InvitationByCode resolves one minted code to its attestation. A
// draft never resolves — the code does not exist before the mint.
// nil, nil answers an unknown code (the surfaces' 404).
func (s *Store) InvitationByCode(
	ctx context.Context,
	code string,
) (*Invitation, error) {
	if code == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, err := s.q.GetInvitationByCode(ctx, code)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ledger: invitation by code: %w", err)
	}
	inv := invitationOf(r)
	return &inv, nil
}

// Invitations lists every attestation row in id order — the
// founder's readable chain.
func (s *Store) Invitations(ctx context.Context) ([]Invitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListInvitations(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: invitations: %w", err)
	}
	out := make([]Invitation, 0, len(rows))
	for _, r := range rows {
		out = append(out, invitationOf(r))
	}
	return out, nil
}

// InvitationsFor lists the rows the member stands behind — the ones
// they sponsored or cosigned, in id order.
func (s *Store) InvitationsFor(
	ctx context.Context,
	member string,
) ([]Invitation, error) {
	if member == "" {
		return nil, fmt.Errorf(
			"ledger: invitations for a member needs a name",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListInvitationsFor(ctx,
		queries.ListInvitationsForParams{
			Sponsor:  member,
			Cosigner: sql.NullString{String: member, Valid: true},
		})
	if err != nil {
		return nil, fmt.Errorf("ledger: invitations for %s: %w", member, err)
	}
	out := make([]Invitation, 0, len(rows))
	for _, r := range rows {
		out = append(out, invitationOf(r))
	}
	return out, nil
}

// PendingInvitations lists the drafts awaiting a cosign — the
// queue every member may read (#321), in id order. Pending means
// drafted: a cosign moves a row to signed and the mint moves it to
// minted, both inside one handler call, so a signed row is past
// cosign and is not queue material.
func (s *Store) PendingInvitations(ctx context.Context) ([]Invitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListPendingInvitations(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: pending invitations: %w", err)
	}
	out := make([]Invitation, 0, len(rows))
	for _, r := range rows {
		out = append(out, invitationOf(r))
	}
	return out, nil
}

// Grants lists the accepted accounts — the rows whose code was
// redeemed, grant order. Every member who joined through an
// invitation appears here with their sponsor, cosigner, accepted
// stamp, and the fingerprint of the key the grant minted (#120):
// the founder's provenance read, one row per member the chain
// vouched in.
func (s *Store) Grants(ctx context.Context) ([]Invitation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.GrantedInvitations(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: grants: %w", err)
	}
	out := make([]Invitation, 0, len(rows))
	for _, r := range rows {
		out = append(out, invitationOf(r))
	}
	return out, nil
}

// GrantInvitation marks a minted code spent — the signup surfaces'
// (#120) redemption step, the browser page and the JSON route
// alike. keyHash is the minted member token's fingerprint (the
// membertoken store's own SHA-256 hex): the accepted account lands
// in the attestation chain answerable — sponsor, cosigner, reason,
// accepted-at, key. Exactly once, and only while the code lives:
// an expired code refuses here, the one place that owns the
// capability's death. A spent or unminted code refuses too, and a
// grant that carries no fingerprint is refused before the write —
// an account without its key on the record is not accepted, it is
// lost.
func (s *Store) GrantInvitation(
	ctx context.Context,
	id int64,
	keyHash string,
) error {
	if keyHash == "" {
		return fmt.Errorf(
			"ledger: grant invitation %d needs the minted token's fingerprint",
			id,
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.q.GrantInvitation(ctx,
		queries.GrantInvitationParams{
			GrantedAt: formatTS(time.Now()),
			TokenHash: keyHash,
			ID:        id,
			Expires:   formatTS(time.Now()),
		})
	if err != nil {
		return fmt.Errorf("ledger: grant invitation %d: %w", id, err)
	}
	if res == 0 {
		return ErrNotGrantable
	}
	return nil
}

// MemberFacts reads one member's join time and elevation mark. ok
// is false for a name that is not a member.
func (s *Store) MemberFacts(
	ctx context.Context,
	name string,
) (created time.Time, elevated bool, ok bool, err error) {
	if name == "" {
		return time.Time{}, false, false, fmt.Errorf(
			"ledger: member facts needs a name",
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, qerr := s.q.GetMember(ctx, name)
	if errors.Is(qerr, sql.ErrNoRows) {
		return time.Time{}, false, false, nil
	}
	if qerr != nil {
		return time.Time{}, false, false,
			fmt.Errorf("ledger: member %s: %w", name, qerr)
	}
	created, perr := parseTS(r.Created)
	if perr != nil {
		return time.Time{}, false, false,
			fmt.Errorf("ledger: member %s: %w", name, perr)
	}
	return created, r.Elevated != "", true, nil
}

// Elevate marks a member into the founding cohort — the late-
// founder path (#117). The member must exist (a typo must not
// succeed silently), the mark is permanent (a second elevate
// refuses — including the concurrent one, whose UPDATE matches
// nothing), and the assembly's decision lands as a visible
// member_events row beside the mark, in one transaction.
func (s *Store) Elevate(ctx context.Context, name, reason string) error {
	if name == "" {
		return fmt.Errorf("ledger: elevate needs a member name")
	}
	if reason == "" {
		return fmt.Errorf(
			"ledger: elevate %s needs a reason — the assembly's decision is "+
				"the record",
			name,
		)
	}
	return s.WithTx(ctx, func(q *queries.Queries) error {
		if _, err := q.GetMember(ctx, name); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("ledger: elevate %s: no such member", name)
			}
			return fmt.Errorf("ledger: elevate %s: %w", name, err)
		}
		res, err := q.ElevateMember(ctx,
			queries.ElevateMemberParams{
				Elevated: formatTS(time.Now()),
				Name:     name,
			})
		if err != nil {
			return fmt.Errorf("ledger: elevate %s: %w", name, err)
		}
		if res == 0 {
			return fmt.Errorf(
				"ledger: %s is already of the founding cohort — the mark is "+
					"permanent",
				name,
			)
		}
		if _, err := q.InsertMemberEvent(ctx,
			queries.InsertMemberEventParams{
				Ts:     formatTS(time.Now()),
				Member: name,
				Kind:   EventElevated,
				Detail: reason,
			}); err != nil {
			return fmt.Errorf("ledger: elevate %s: %w", name, err)
		}
		return nil
	})
}

// EventElevated is the member_events kind for a founding-cohort
// elevation; the detail is the assembly decision the founder typed.
const EventElevated = "elevate"

// Event is one visible member event: what happened to a member and
// when — the elevation's rationale lives here, not on the mark.
type Event struct {
	ID     int64
	TS     string
	Member string
	Kind   string
	Detail string
}

// Events lists a member's visible events in id order.
func (s *Store) Events(ctx context.Context, member string) ([]Event, error) {
	if member == "" {
		return nil, fmt.Errorf("ledger: events needs a member name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListMemberEvents(ctx, member)
	if err != nil {
		return nil, fmt.Errorf("ledger: events for %s: %w", member, err)
	}
	out := make([]Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, Event{
			ID: r.ID, TS: r.Ts, Member: r.Member, Kind: r.Kind,
			Detail: r.Detail,
		})
	}
	return out, nil
}

// Genesis is the guild's tenure origin: the ledger's first row —
// migration v1's apply time, the moment the store (and with it the
// guild's key material) came to be. The row rides every backup and
// restore, so tenure measured against it survives a restore-from-
// backup unchanged.
func (s *Store) Genesis(ctx context.Context) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var applied string
	err := s.db.QueryRowContext(
		ctx,
		"SELECT applied_at FROM schema_migrations WHERE version = 1",
	).Scan(&applied)
	if err != nil {
		return time.Time{}, fmt.Errorf("ledger: genesis: %w", err)
	}
	g, err := parseTS(applied)
	if err != nil {
		return time.Time{}, fmt.Errorf("ledger: genesis: %w", err)
	}
	return g, nil
}

func parseTS(ts string) (time.Time, error) {
	t, err := time.Parse(tsLayout, ts)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse timestamp %q: %w", ts, err)
	}
	return t, nil
}

// EventAddress is the member_events kind for a self-executed
// address change (#128): the detail is the new mailbox, recorded
// verbatim. Never verified — the member's word is the record.
const EventAddress = "address"

// EventSessionMint is the member_events kind for a browser
// session's mint (#437): the detail is the session ID's SHA-256
// hash, the sessions row's own key, so an operator can match the
// event to the row it minted. Never the ID itself — the hash is
// the whole storage story.
const EventSessionMint = "session-mint"

// EventSessionRevoke is the member_events kind for one browser
// session's end (#437): a logout. The detail is the session ID's
// SHA-256 hash — the mint event's own detail — so one session's
// two rows read as one story. The disable sweep writes no events:
// the disable itself is the record, the member-token store's own
// rule.
const EventSessionRevoke = "session-revoke"

// RecordAddress writes the address change as a member event
// (#128): self-executing, visible in the ledger, never verified.
// The member must exist (EnsureMember first — the caller has it).
// The old address is whatever the previous record says; the ledger
// keeps history, so nothing is overwritten.
func (s *Store) RecordAddress(
	ctx context.Context,
	member, address string,
) error {
	if member == "" {
		return fmt.Errorf("ledger: address change needs a member")
	}
	if address == "" {
		return fmt.Errorf(
			"ledger: address change for %s needs the new address",
			member,
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.q.InsertMemberEvent(ctx,
		queries.InsertMemberEventParams{
			Ts:     formatTS(time.Now()),
			Member: member,
			Kind:   EventAddress,
			Detail: address,
		}); err != nil {
		return fmt.Errorf("ledger: address change for %s: %w", member, err)
	}
	return nil
}

// AddressOf is the member's address on file (#128): the latest
// self-executed change when one stands, else the sponsor-attested
// mailbox of the invitation that granted the account, else none.
// Mail reads this one word once its consumers land (#122's nudge,
// #126's verdict): a re-point then takes effect at the next send,
// and an address recorded where none stood heals the empty case at
// the same verb. The fallback reads Grants' rows, the only read the
// attestation chain offers. Nothing refuses a re-invite, so one
// invitee can hold two granted rows; the walk-back reads latest
// grant wins, the same rule the events follow.
func (s *Store) AddressOf(
	ctx context.Context,
	member string,
) (string, bool, error) {
	if member == "" {
		return "", false, fmt.Errorf("ledger: address needs a member name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events, err := s.q.ListMemberEvents(ctx, member)
	if err != nil {
		return "", false, fmt.Errorf("ledger: address for %s: %w", member, err)
	}
	// ListMemberEvents returns id order, so the walk back reads the
	// newest row first. RecordAddress refuses an empty detail, so an
	// address row always carries the word.
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind == EventAddress {
			return events[i].Detail, true, nil
		}
	}
	grants, err := s.q.GrantedInvitations(ctx)
	if err != nil {
		return "", false, fmt.Errorf("ledger: address for %s: %w", member, err)
	}
	for i := len(grants) - 1; i >= 0; i-- {
		if grants[i].Invitee == member && grants[i].Email != "" {
			return grants[i].Email, true, nil
		}
	}
	return "", false, nil
}
