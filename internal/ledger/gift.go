package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// Gift moves groats from one member to another (#263): one journal
// entry, the giver's balance down and the receiver's up, the total
// unchanged. The gift checks the giver's floor — the entry refuses
// when it would carry the giver below it; the receiver has no
// ceiling. The giver may not be the club's account (#264): the box
// gives only by draw or assembly spending, never by gift. The check
// and the entry ride one transaction, so the gate cannot pass
// against a balance the entry then moves past.
//
// floorDefault is the assembly's number for a giver with no floors
// row (the relay's gate resolves the same way: the row when it
// stands, the caller's default when it does not). note is the
// gift's optional one-line record, carried on the entry.
//
// Selling groats for cash is not a gift; no code enforces that —
// the entry's visibility does (DESIGN: "Gifts keep that line. Sales
// break it.").
func (s *Store) Gift(
	from, to string,
	groats int64,
	note string,
	floorDefault int64,
) (int64, error) {
	if from == "" || to == "" {
		return 0, fmt.Errorf(
			"ledger: a gift needs a giver and a receiver, not empty strings",
		)
	}
	if from == to {
		return 0, fmt.Errorf(
			"ledger: a gift from %s to themselves moves nothing — "+
				"the entry would net to zero",
			from,
		)
	}
	if groats <= 0 {
		return 0, fmt.Errorf(
			"ledger: a gift's groats are positive, not %d",
			groats,
		)
	}
	if floorDefault > 0 {
		return 0, fmt.Errorf(
			"ledger: floor default %d is positive — a floor is "+
				"negative or zero",
			floorDefault,
		)
	}
	// The note is one line: a newline would break the tab's
	// rendering.
	if strings.ContainsAny(note, "\n\r") {
		return 0, errors.New(
			"ledger: a gift's note is one line, and this one is not",
		)
	}
	var id int64
	err := s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		if err := giftPartners(ctx, q, from, to); err != nil {
			return err
		}
		bal, err := q.BalanceOf(ctx, queries.BalanceOfParams{
			Credit: from, Debit: from,
		})
		if err != nil {
			return fmt.Errorf("ledger: gift: balance for %s: %w", from, err)
		}
		floor := floorDefault
		if f, err := q.GetFloor(ctx, from); err == nil {
			floor = f
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("ledger: gift: floor for %s: %w", from, err)
		}
		// bal < floor+groats, not bal−groats < floor: groats is positive
		// and the floors are ≤ 0, so floor+groats can neither wrap nor
		// reach below the minimum — the comparison never overflows on
		// either side, whatever the giver's balance and the amount.
		if bal < floor+groats {
			return fmt.Errorf(
				"ledger: gift of %d groats from %s: balance %d minus %d is "+
					"below the floor %d",
				groats, from, bal, groats, floor,
			)
		}
		id, err = q.AppendEntry(ctx, queries.AppendEntryParams{
			Ts:     formatTS(time.Now()),
			Debit:  from,
			Credit: to,
			Groats: groats,
			Kind:   "gift",
			Note:   note,
		})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: gift %s → %s %d: %w", from, to, groats, err)
	}
	return id, nil
}

// giftPartners reads both members' rows before the entry is written:
// the existence check names the unknown member (the journal's foreign
// keys would refuse a ghost anyway — the read only makes the refusal
// name it), and the giver's system flag is the box's guard (#264).
// The club's account gives only by draw or assembly spending: a gift
// carries groats into the box, never out of it. The flag is the check
// — the box is the only system member today, and the day another joins
// the same sentence holds for it.
func giftPartners(
	ctx context.Context,
	q *queries.Queries,
	from, to string,
) error {
	for _, m := range []string{from, to} {
		r, err := q.GetMember(ctx, m)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf(
					"ledger: gift %s → %s: member %s is unknown",
					from, to, m,
				)
			}
			return fmt.Errorf("ledger: gift: member %s: %w", m, err)
		}
		if m == from && r.System != 0 {
			return fmt.Errorf(
				"ledger: gift %s → %s: %s is the club's account — groats "+
					"leave it only by draw or assembly spending, never by gift",
				from, to, from,
			)
		}
	}
	return nil
}
