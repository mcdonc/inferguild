package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// BoxMember is the common box (#264): the club's own account, a
// member row in the members table flagged system. DESIGN: "The common
// box is the club's own account. A member can gift into it like any
// other gift." So the box holds a balance, appears in the journal,
// and receives gifts through the plain gift path — and what it is
// not matters as much: it holds no floor, binds no node, and carries
// no API key, so it cannot spend or serve. Groats leave it only by
// draw or assembly spending (#266, #265), never by gift.
//
// The name is the club's: every open leaves the row flagged system,
// so the name never answers for a member's own account.
const BoxMember = "common-box"

// ErrSystemMember marks the store's refusals of acts that name the
// club's account (#264): the common box is not an invitee, holds no
// floor, and carries no credential — it gives groats only by draw or
// assembly spending, never by gift. The surfaces map it to a client
// refusal; the store's sentences carry the why.
var ErrSystemMember = errors.New("the club's account")

// ensureBox leaves the club's account in the store: the member row
// exists and carries the system flag, and the credential stores hold
// no row the name claims. Every open runs it — the row is idempotent
// to create, a store that somehow holds the name unflagged (a hand
// edit, a ledger from before #264) comes home flagged, and a
// credential the name carries — a legacy member's token or API key,
// a seeded file's node binding — is swept, because the box holds no
// credential and the flag is what every guard reads. On a healthy
// store the deletes match nothing and write nothing.
func (s *Store) ensureBox() error {
	return s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		if err := q.EnsureBox(ctx, queries.EnsureBoxParams{
			Name:    BoxMember,
			Created: formatTS(time.Now()),
		}); err != nil {
			return fmt.Errorf("ledger: ensure the common box: %w", err)
		}
		// The box authenticates nowhere, spends nowhere, and serves
		// nowhere: sweep the credential rows the name carries so
		// the flag and the credential stores agree. The sweep is
		// member disable's, applied to the club's own name.
		if _, err := q.DeleteMemberTokensByMember(ctx, BoxMember); err != nil {
			return fmt.Errorf("ledger: sweep the box's member tokens: %w", err)
		}
		if _, err := q.DeleteApiKeysByMember(ctx, BoxMember); err != nil {
			return fmt.Errorf("ledger: sweep the box's api keys: %w", err)
		}
		if _, err := q.DeleteNodeTokensByMember(ctx, BoxMember); err != nil {
			return fmt.Errorf("ledger: sweep the box's nodes: %w", err)
		}
		return nil
	})
}

// IsSystem reports whether member is the club's account (#264): the
// common box, the member row flagged system. It authenticates
// nowhere, spends nowhere, and serves nowhere, so the credential
// seams that resolve a member name consult it — a key or a binding
// that names the box is refused like any unknown. An unknown member
// is not the box: the box is always known, because every open
// creates it. The read runs without the write lock, like Balance and
// Floor: the single connection serializes it, and the box's flag is
// set at open and never moves after.
func (s *Store) IsSystem(member string) (bool, error) {
	if member == "" {
		return false, fmt.Errorf(
			"ledger: a system check needs a member, not an empty string",
		)
	}
	r, err := s.q.GetMember(context.Background(), member)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ledger: system check %s: %w", member, err)
	}
	return r.System != 0, nil
}
