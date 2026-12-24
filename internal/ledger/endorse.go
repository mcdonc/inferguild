package ledger

// Endorsements (#275): the trusted sensitivity tier's fuel. The
// requester vouches for a member — "I know Dana" — and the router
// reads the vouches into a set at dispatch, considering only nodes
// whose owner the requester endorses. The fact lives in
// member_events like every other visible member act: kind
// "endorse", member the endorser, detail the endorsed member.
// Append-only like everything here — a vouch stands until the
// assembly's revocation lands (a later issue; phase 0 has no
// un-endorse verb).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// EventEndorsed is the member_events kind for an endorsement
// (#275): the member is the endorser, the detail the endorsed
// member's name. The row is the vouch; the set the router reads is
// the row's projection.
const EventEndorsed = "endorse"

// RecordEndorsement writes one vouch as a member event (#275): the
// endorser endorses the endorsed member, whose nodes then take the
// endorser's trusted-tier requests. Both names must be members —
// the endorser's row carries the foreign key, and the endorsed
// name rides the detail, so it is checked here: a vouch for a
// nobody would put an unroutable name in every trusted set.
func (s *Store) RecordEndorsement(endorser, endorsed string) error {
	if endorser == "" {
		return fmt.Errorf("ledger: endorsement needs an endorser")
	}
	if endorsed == "" {
		return fmt.Errorf("ledger: endorsement needs a member to endorse")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ok, err := s.memberExists(endorser)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf(
			"ledger: endorsement from %s — the endorser is not a member",
			endorser)
	}
	ok, err = s.memberExists(endorsed)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf(
			"ledger: endorsement target %s is not a member — a vouch names somebody",
			endorsed)
	}
	if _, err := s.q.InsertMemberEvent(context.Background(),
		queries.InsertMemberEventParams{
			Ts:     formatTS(time.Now()),
			Member: endorser,
			Kind:   EventEndorsed,
			Detail: endorsed,
		}); err != nil {
		return fmt.Errorf("ledger: endorsement %s → %s: %w",
			endorser, endorsed, err)
	}
	return nil
}

// EndorsedMembers returns the set of members the endorser vouches
// for (#275) — the read the router takes at dispatch for a
// trusted-tier request. The walk reads every member_events row of
// the endorser's and keeps the "endorse" details; a duplicate vouch
// (the same name twice) lands in the set once, because a set is a
// set. An endorser with no vouches gets an empty set, not an error:
// their trusted-tier requests simply find no endorsed nodes.
func (s *Store) EndorsedMembers(endorser string) (map[string]bool, error) {
	if endorser == "" {
		return nil, fmt.Errorf("ledger: endorsed set needs a member name")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListMemberEvents(context.Background(), endorser)
	if err != nil {
		return nil, fmt.Errorf("ledger: endorsements for %s: %w",
			endorser, err)
	}
	set := make(map[string]bool, len(rows))
	for _, r := range rows {
		if r.Kind == EventEndorsed {
			set[r.Detail] = true
		}
	}
	return set, nil
}

// memberExists reports whether the members table carries the name.
// ok false is a normal answer — the caller turns it into its own
// sentence. The store's lock is the caller's.
func (s *Store) memberExists(name string) (bool, error) {
	_, err := s.q.GetMember(context.Background(), name)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ledger: member %s: %w", name, err)
	}
	return true, nil
}
