package ledger

import (
	"context"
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

// ensureBox leaves the club's account in the store: the member row
// exists and carries the system flag. Every open runs it — the row
// is idempotent to create, and a store that somehow holds the name
// unflagged (a hand edit, a ledger from before #264) comes home
// flagged: the flag is what every guard reads, and the box is the
// only system member today.
func (s *Store) ensureBox() error {
	if err := s.q.EnsureBox(context.Background(), queries.EnsureBoxParams{
		Name:    BoxMember,
		Created: formatTS(time.Now()),
	}); err != nil {
		return fmt.Errorf("ledger: ensure the common box: %w", err)
	}
	return nil
}
