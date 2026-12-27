package ledger

import (
	"context"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// LeaderboardWindow is the rolling window the leaderboard ranks over
// (#267): ninety days. Groats released in the last ninety days count;
// older circulation fades with the window. A busy month fades, so
// there are no permanent marks and standing is re-earned.
const LeaderboardWindow = 90 * 24 * time.Hour

// LeaderboardRow is one member's place on the board (#267): the member
// and the groats they released to the guild over the window. Released
// can be negative for a member who has received more in gifts than they
// have given; such a member is a net taker, not a contributor, and
// ranks below the members who give.
type LeaderboardRow struct {
	Member   string
	Released int64
}

// Leaderboard ranks the guild's members by the groats they released to
// the guild over a rolling window (#267) — the half-open span
// [now−window, now), so an entry counts from the instant it lands
// and falls out exactly window later. An entry stamped after the
// read clock counts nowhere, the same two-sided bound the draw's
// window queries hold. Released is everything that
// left a member's balance for the guild without buying inference:
// sweeps, gifts into the common box, and gifts to other members, minus
// gifts received, so round-trip gifting between two members nets to
// zero. Spend buys inference and is not a release; earn and draw bring
// groats in and are not releases either. Voided entries never count:
// a voided release burns the giver's groats and their standing
// together, the burn the void discipline already carries.
//
// The board is ordered by released groats, highest first, ties broken by
// name. System members — the common box — are not ranked. Every other
// member appears, including those who released nothing in the window;
// the reading surface shows the top of this list and cuts the rest
// (#267).
func (s *Store) Leaderboard(
	ctx context.Context, window time.Duration, now time.Time,
) ([]LeaderboardRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := formatTS(now.Add(-window))
	rows, err := s.q.LeaderboardReleased(ctx,
		queries.LeaderboardReleasedParams{Ts: start, Ts_2: formatTS(now)})
	if err != nil {
		return nil, fmt.Errorf("ledger: leaderboard: %w", err)
	}
	out := make([]LeaderboardRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, LeaderboardRow{Member: r.Member, Released: r.Released})
	}
	return out, nil
}
