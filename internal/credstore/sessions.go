package credstore

// The ledger-backed session store (#437): the board's browser
// login mints, reads, and revokes through here. Split from
// credstore.go when the package crossed its file-length limit —
// the session store is a credential kind of its own, and the
// split follows the kinds.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/ledger/queries"
	"github.com/mcdonc/inferguild/internal/session"
)

// stamp is a session row's expiry in the ledger's fixed-width UTC
// shape, so the TEXT column compares and orders like time.
func stamp(t time.Time) string { return t.UTC().Format(tsLayout) }

// parseStamp reads one back. A row that stopped parsing is
// expired — fail closed, the way a token file that stopped
// parsing authenticates nobody.
func parseStamp(s string) (time.Time, error) {
	return time.Parse(tsLayout, s)
}

// Sessions is the ledger-backed session store (#437): the
// session.Store surface over the ledger's sessions table. The
// board's login mints through it; the row holds the session ID's
// SHA-256 hash, never the ID. The record is the row itself, the
// member-token store's own discipline: mint inserts it, revoke
// deletes it, and no member-event rows ride the acts — a login
// is a scriptable surface, and an append-only event table fed
// from one grows without bound.
type Sessions struct{ led *ledger.Store }

// NewSessions builds the store over an open ledger.
func NewSessions(led *ledger.Store) *Sessions {
	return &Sessions{led: led}
}

// MaxSessionsPerMember caps one member's live sessions: five
// browsers is every device a member plausibly reads the board
// from, and the cap is what keeps a scripted login loop from
// growing the table — every mint above the cap evicts the oldest
// session, so the member is never locked out and the table never
// grows past the cap per member. The node-token quota's own
// shape (#437's answer to it).
const MaxSessionsPerMember = 5

// Mint mints a session for member and records its hash. The ID is
// returned once — nothing in the store can reproduce it. The
// mint's transaction prunes every expired row (the table's only
// unbounded-growth risk), refuses a disabled member (the disable
// sweep and the mint then agree, closing the sweep-mint race the
// same way the token issue refuses the club's account), evicts
// the oldest rows above the cap, and inserts.
func (s *Sessions) Mint(
	ctx context.Context, member string,
) (string, error) {
	id, h, err := session.Mint(member)
	if err != nil {
		return "", err
	}
	err = s.led.WithTx(ctx, func(q *queries.Queries) error {
		if r, err := q.GetMember(ctx, member); err == nil &&
			r.Disabled != "" {
			return errors.New("credstore: a disabled member logs " +
				"in nowhere — the disable sweeps sessions too")
		}
		if _, err := q.DeleteExpiredSessions(
			ctx, stamp(time.Now().UTC()),
		); err != nil {
			return err
		}
		n, err := q.CountSessionsByMember(ctx, member)
		if err != nil {
			return err
		}
		// At the cap the insert would pass it: evict the oldest
		// surplus (count - cap + 1) first, so the cap holds after
		// the insert too.
		if n >= int64(MaxSessionsPerMember) {
			drop, err := q.OldestSessionsForMember(
				ctx, queries.OldestSessionsForMemberParams{
					Member: member,
					Limit:  n - int64(MaxSessionsPerMember) + 1,
				})
			if err != nil {
				return err
			}
			for _, old := range drop {
				if _, err := q.DeleteSession(ctx, old); err != nil {
					return err
				}
			}
		}
		return q.InsertSession(ctx, queries.InsertSessionParams{
			IDHash: h, Member: member, Issued: now(),
			Expires: stamp(time.Now().UTC().Add(session.TTL)),
		})
	})
	if err != nil {
		return "", fmt.Errorf("credstore: mint session: %w", err)
	}
	return id, nil
}

// Lookup names the member a presented session ID reads for. A
// store error authenticates nobody — the member-token store's
// fail-closed rule. A hit slides the expiry forward (the rolling
// window), and an expired row dies here, the lazy sweep.
func (s *Sessions) Lookup(
	ctx context.Context, presented string,
) (string, bool) {
	if presented == "" {
		return "", false
	}
	q := queries.New(s.led.DB())
	h := session.Fingerprint(presented)
	row, err := q.SessionByHash(ctx, h)
	if err != nil || row.Member == "" {
		return "", false
	}
	expires, err := parseStamp(row.Expires)
	if err != nil || !expires.After(time.Now().UTC()) {
		_, _ = q.DeleteSession(ctx, h)
		return "", false
	}
	_ = q.TouchSession(ctx, queries.TouchSessionParams{
		Expires: stamp(time.Now().UTC().Add(session.TTL)), IDHash: h,
	})
	return row.Member, true
}

// errNoSession is Revoke's answer for an ID the store never held
// or already dropped: the member-token store's rule — a revoke
// that names nothing is an error, not a silent success. It is
// session.ErrUnknown wrapped, so a logout can tell "already gone"
// from a broken store across the interface.
var errNoSession = session.ErrUnknown

// Revoke removes one presented session; an unknown session is an
// error.
func (s *Sessions) Revoke(ctx context.Context, presented string) error {
	if presented == "" {
		return fmt.Errorf("credstore: revoke needs an ID, not empty")
	}
	h := session.Fingerprint(presented)
	n, err := queries.New(s.led.DB()).DeleteSession(ctx, h)
	if err != nil {
		return fmt.Errorf("credstore: revoke session: %w", err)
	}
	if n == 0 {
		return errNoSession
	}
	return nil
}

// RevokeMember removes every session of a member and returns the
// count; zero is a normal answer, not an error.
func (s *Sessions) RevokeMember(
	ctx context.Context, member string,
) (int, error) {
	if member == "" {
		return 0, fmt.Errorf("credstore: revoke needs a member, not empty")
	}
	n, err := queries.New(s.led.DB()).DeleteSessionsByMember(ctx, member)
	if err != nil {
		return 0, fmt.Errorf("credstore: revoke member sessions: %w", err)
	}
	return int(n), nil
}
