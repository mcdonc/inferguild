package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// Draw is the common box funding a member (#266). When the floor
// gate would refuse a member below its floor, the box pays the
// shortfall instead: the box's balance goes down, the member's goes
// up, and one journal entry of kind "draw" records it. The draw is
// bounded per member per cycle — the sweep's interval is the cycle —
// so a compromised key or a runaway client drains only its own cap,
// never the club's box.
//
// The draw is all-or-nothing: it funds the whole amount or nothing.
// A partial draw would leave the member still short of the gate and
// the job still refused, with groats moved for nothing. The cap and
// the box's depth are read in the same transaction that writes the
// entry, so two draws cannot spend one cap between them.
//
// Refusal survives only in the exceptional cases. The member's draw
// cap cannot fund the draw this cycle — either it is spent
// (ErrDrawCapSpent) or the assembly has granted none (ErrDrawNoCap)
// — or the box is dry (ErrBoxDry). Each refusal returns a
// DrawRefused the assembly's review reads, and the first refusal of
// a member's cycle records a member event; later refusals coalesce
// into that record, so the events table does not grow at request
// rate. The assembly hears of the member it turned away.
//
// amount is the groats the draw funds — the relay passes the
// shortfall that would clear the floor gate. interval is the cycle
// the cap resets on: the sweep's interval. now is the draw's clock.
// capDefault is the guild's cap for a member with no draw_cap row.
func (s *Store) Draw(
	member string,
	amount int64,
	interval time.Duration,
	now time.Time,
	capDefault int64,
) (DrawResult, error) {
	interval, err := validateDraw(member, amount, now, capDefault, interval)
	if err != nil {
		return DrawResult{}, err
	}
	var res DrawResult
	var refusal error
	err = s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		if err := drawMember(q, ctx, member); err != nil {
			return err
		}
		cap, err := drawCap(q, ctx, member, capDefault)
		if err != nil {
			return err
		}
		// The cycle is the sweep's interval bucket — the same
		// cycleBucket the sweep derives its day from, so the cap
		// resets when the sweep runs.
		start, end, day := cycleBucket(now, interval)
		drawn, err := q.SumDrawsInWindow(ctx,
			queries.SumDrawsInWindowParams{
				Credit: member,
				Ts:     formatTS(start),
				Ts_2:   formatTS(end),
			})
		if err != nil {
			return fmt.Errorf(
				"ledger: draw: draws for %s: %w", member, err)
		}
		boxBal, err := q.BalanceOf(ctx, queries.BalanceOfParams{
			Credit: BoxMember, Debit: BoxMember,
		})
		if err != nil {
			return fmt.Errorf("ledger: draw: box balance: %w", err)
		}
		// All-or-nothing: fund the whole amount or refuse. The cap
		// binds first — the member's own bound — then the box's
		// depth. A refusal records the event the assembly reads —
		// the first of the cycle; later refusals coalesce into it.
		// The transaction commits and the error rides out.
		remaining := cap - drawn
		if reason, refErr := drawRefusalReason(
			member, cap, drawn, remaining, boxBal, amount,
		); reason != "" {
			recorded, rerr := recordDrawRefusal(ctx, q, member,
				now, reason, start, end)
			if rerr != nil {
				return rerr
			}
			refusal = &DrawRefused{Reason: refErr, Recorded: recorded}
			return nil
		}
		if _, err := q.AppendEntry(ctx, queries.AppendEntryParams{
			Ts: formatTS(now), Debit: BoxMember, Credit: member,
			Groats: amount, Kind: "draw", Note: day,
		}); err != nil {
			return fmt.Errorf("ledger: draw %s: %w", member, err)
		}
		res = DrawResult{
			Drawn:     amount,
			Cycle:     day,
			Remaining: remaining - amount,
			BoxAfter:  boxBal - amount,
		}
		return nil
	})
	if err != nil {
		return DrawResult{}, err
	}
	if refusal != nil {
		return DrawResult{}, refusal
	}
	return res, nil
}

// validateDraw checks the draw's inputs and returns the cycle the
// cap resets on, a day when the interval is non-positive.
func validateDraw(
	member string,
	amount int64,
	now time.Time,
	capDefault int64,
	interval time.Duration,
) (time.Duration, error) {
	if member == "" {
		return 0, fmt.Errorf(
			"ledger: a draw needs a member, not an empty string")
	}
	if amount <= 0 {
		return 0, fmt.Errorf(
			"ledger: a draw's groats are positive, not %d", amount)
	}
	if now.IsZero() {
		return 0, fmt.Errorf(
			"ledger: a draw needs a time, not a zero clock")
	}
	if capDefault < 0 {
		return 0, fmt.Errorf(
			"ledger: the draw cap default %d — a cap is not negative",
			capDefault)
	}
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	return interval, nil
}

// drawMember fetches the member the draw funds. The system members
// are refused: the box funds members, it does not draw.
func drawMember(
	q *queries.Queries,
	ctx context.Context,
	member string,
) error {
	r, err := q.GetMember(ctx, member)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("ledger: draw: no such member %s", member)
		}
		return fmt.Errorf("ledger: draw: member %s: %w", member, err)
	}
	if r.System != 0 {
		return fmt.Errorf(
			"ledger: draw for %s: %w — the box funds members, "+
				"it does not draw", member, ErrSystemMember)
	}
	return nil
}

// drawCap resolves the member's cap: the draw_cap row when it
// stands, the guild's default when it does not.
func drawCap(
	q *queries.Queries,
	ctx context.Context,
	member string,
	capDefault int64,
) (int64, error) {
	row, gerr := q.GetDrawCap(ctx, member)
	if gerr == nil {
		return row.Cap, nil
	}
	if !errors.Is(gerr, sql.ErrNoRows) {
		return 0, fmt.Errorf("ledger: draw: cap for %s: %w", member, gerr)
	}
	return capDefault, nil
}

// drawRefusalReason reports why the draw cannot be funded, or an
// empty reason when it can. The cap binds first — the member's own
// bound — then the box's depth. A non-empty reason always carries
// the matching error; the refusal branch builds a DrawRefused from
// the pair, so the two are never split.
func drawRefusalReason(
	member string,
	cap, drawn, remaining, boxBal, amount int64,
) (string, error) {
	if cap <= 0 {
		return "the assembly has granted no draw cap, so nothing can " +
				"be drawn",
			fmt.Errorf("ledger: draw %s: %w", member, ErrDrawNoCap)
	}
	if remaining < amount {
		return fmt.Sprintf(
				"cap spent: %d of %d drawn this cycle; the cap of %d "+
					"cannot fund %d", drawn, cap, cap, amount),
			fmt.Errorf("ledger: draw %s: %w", member, ErrDrawCapSpent)
	}
	if boxBal < amount {
		return fmt.Sprintf(
				"box dry: the box holds %d and cannot fund %d",
				boxBal, amount),
			fmt.Errorf("ledger: draw %s: %w", member, ErrBoxDry)
	}
	return "", nil
}

// DrawResult is what a funded draw moved: the groats drawn, the
// cycle's bucket the draw counts against, the cap left after it, and
// the box's balance after it.
type DrawResult struct {
	Drawn     int64
	Cycle     string
	Remaining int64
	BoxAfter  int64
}

// The draw's three refusals, carried by a DrawRefused. The cap
// cannot fund the draw — spent (ErrDrawCapSpent) or granted none
// (ErrDrawNoCap) — or the box is dry (ErrBoxDry). The first refusal
// of a member's cycle records a member event; the assembly hears of
// every member it turns away.
var (
	ErrDrawNoCap = errors.New(
		"ledger: draw: the member has no draw cap — the assembly " +
			"has granted none")
	ErrDrawCapSpent = errors.New(
		"ledger: draw: the member's draw cap cannot fund this draw")
	ErrBoxDry = errors.New(
		"ledger: draw: the common box is dry")
)

// The member_events kinds for the draw: the cap decision is the
// record, the way the sweep's opt-out's is, and a refusal is a
// record the assembly's review reads.
const (
	EventDrawCapSet  = "draw-cap-set"
	EventDrawRefused = "draw-refused"
)

// drawRefusalEvent writes the member event a refused draw leaves
// behind, inside the draw's own transaction so the record and the
// refusal agree.
func drawRefusalEvent(
	ctx context.Context,
	q *queries.Queries,
	member string,
	now time.Time,
	detail string,
) error {
	_, err := q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
		Ts:     formatTS(now),
		Member: member,
		Kind:   EventDrawRefused,
		Detail: detail,
	})
	return err
}

// DrawRefused is the error a refused draw returns. Reason is one of
// ErrDrawNoCap, ErrDrawCapSpent, or ErrBoxDry — why the draw could
// not be funded. Recorded is true when this refusal wrote the member
// event: the first refusal of a member's cycle is recorded, and later
// refusals coalesce into that record so the events table does not
// grow at request rate. The relay surfaces a recorded refusal to the
// operator and lets the coalesced ones pass quietly.
type DrawRefused struct {
	Reason   error
	Recorded bool
}

// Error renders the underlying refusal.
func (e *DrawRefused) Error() string { return e.Reason.Error() }

// Unwrap exposes the underlying refusal, so errors.Is still matches
// ErrDrawNoCap, ErrDrawCapSpent, and ErrBoxDry.
func (e *DrawRefused) Unwrap() error { return e.Reason }

// recordDrawRefusal writes the member event a refused draw leaves
// behind, inside the draw's own transaction so the record and the
// refusal agree. It writes the event once per member per cycle: the
// first refusal records, later refusals of the same cycle coalesce
// into it, so a client retrying the gate does not grow the events
// table at request rate. The recorded detail is the cycle's first
// refusal reason; a reason that changes later in the cycle — the
// assembly moves the cap, a funded draw shifts what remains — is
// not re-recorded. It reports whether this call wrote the event.
func recordDrawRefusal(
	ctx context.Context,
	q *queries.Queries,
	member string,
	now time.Time,
	detail string,
	start, end time.Time,
) (bool, error) {
	n, err := q.CountMemberEventsInWindow(ctx,
		queries.CountMemberEventsInWindowParams{
			Member: member, Kind: EventDrawRefused,
			Ts: formatTS(start), Ts_2: formatTS(end),
		})
	if err != nil {
		return false, fmt.Errorf(
			"ledger: draw: refusal count for %s: %w", member, err)
	}
	if n > 0 {
		return false, nil
	}
	if err := drawRefusalEvent(ctx, q, member, now, detail); err != nil {
		return false, err
	}
	return true, nil
}

// SetDrawCap records the assembly's draw decision for one member —
// the cap the member may draw per cycle — in one transaction: the
// state row the draw reads and the member_events record where the
// member's history can see it. The member must exist, and the club's
// account holds no cap — it does not draw. A cap of zero opts the
// member out: the draw draws nothing for them. A second decision
// re-decides: the row moves and the new decision rides beside the
// old.
func (s *Store) SetDrawCap(member string, cap int64, reason string) error {
	if member == "" {
		return fmt.Errorf(
			"ledger: a draw cap needs a member, not an empty string")
	}
	if cap < 0 {
		return fmt.Errorf(
			"ledger: draw cap for %s: %d — a cap is not negative",
			member, cap)
	}
	if reason == "" {
		return fmt.Errorf(
			"ledger: draw cap for %s needs a reason — the assembly's "+
				"decision is the record", member)
	}
	return s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		now := formatTS(time.Now())
		r, err := q.GetMember(ctx, member)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf(
					"ledger: draw cap: no such member %s", member)
			}
			return fmt.Errorf(
				"ledger: draw cap: member %s: %w", member, err)
		}
		if r.System != 0 {
			return fmt.Errorf(
				"ledger: draw cap for %s: %w — the box does not draw",
				member, ErrSystemMember)
		}
		if err := q.SetDrawCap(ctx, queries.SetDrawCapParams{
			Member: member, Cap: cap, Decided: now,
		}); err != nil {
			return fmt.Errorf("ledger: draw cap %s: %w", member, err)
		}
		if _, err := q.InsertMemberEvent(ctx,
			queries.InsertMemberEventParams{
				Ts: now, Member: member, Kind: EventDrawCapSet,
				Detail: reason,
			}); err != nil {
			return fmt.Errorf(
				"ledger: draw cap %s: event: %w", member, err)
		}
		return nil
	})
}

// DrawCapRow is one member's recorded draw cap: the member, the cap
// in groats per cycle, and when the assembly decided it.
type DrawCapRow struct {
	Member  string
	Cap     int64
	Decided string
}

// DrawCaps lists the members the assembly has given a draw cap, in
// name order — the bounds the assembly's monthly review reads.
func (s *Store) DrawCaps() ([]DrawCapRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListDrawCaps(context.Background())
	if err != nil {
		return nil, fmt.Errorf("ledger: draw caps: %w", err)
	}
	out := make([]DrawCapRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, DrawCapRow{
			Member: r.Member, Cap: r.Cap, Decided: r.Decided,
		})
	}
	return out, nil
}
