// The daily sweep (#265): the common box's feed. Positive balances
// give up their surplus slice once per interval — daily by default,
// the assembly's knob — and the guildhall executes. Each sweep
// writes one journal entry per member (debit the member, credit the
// box, kind "sweep") and one sweep_log row: the books stay open,
// every day, and the assembly's monthly job is review — the log,
// the totals, the exemptions, the box's depth trajectory.
//
// The sweep is a function of the present, not a historical accrual:
// it reads the balances the journal holds now and takes the slice of
// each surplus above the keep-back. The interval bucket the sweep
// covers is its dedup key — the day's primary key on sweep_log makes
// "each interval is swept once" true across restarts and races, the absence
// episode records' dedup applied to money. A backfilled day replays
// the journal as it stood at the bucket's close (the Cutoff), so a
// day the hall missed sweeps the surplus it actually held.
//
// Opting out is an assembly decision, not a config flag: the default
// contributes, and a member the assembly exempts carries a
// sweep_opt_out row whose decision rides member_events where the
// member's history can see it. The club's own account is never
// swept — it is the box, the receiver.

package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger/queries"
)

// sweepDayLayout is the interval bucket's shape: RFC3339 to the
// second, fixed-width so lexicographic order is time order — the
// store's timestamp discipline at the bucket's precision. A daily
// bucket reads "2026-06-07T00:00:00Z"; a twelve-hour one carries
// the half-day it covers.
const sweepDayLayout = "2006-01-02T15:04:05Z07:00"

// sweepBP is the slice's denominator: the slice is basis points of
// the surplus, so 100 is one percent and 10000 the whole of it.
const sweepBP = 10000

// SweepDay returns the interval bucket a moment falls in — the
// sweep's dedup key and the log row's label. The bucket is the
// moment truncated to the interval: for the daily default, the UTC
// day. A non-positive interval falls back to the daily default, so
// a misconfigured caller sweeps the day rather than every instant.
func SweepDay(at time.Time, interval time.Duration) string {
	day, _ := SweepWindow(at, interval)
	return day
}

// SweepWindow returns the interval bucket a moment falls in and the
// instant that bucket closes — the backfill's as-of cutoff. The
// cutoff is the bucket's own close, derived the same way the bucket
// is, so the replay window and the bucket agree whatever the
// interval (a non-divisor interval included: the bucket may open
// before the day the founder named, and the cutoff follows the
// bucket, not the day).
func SweepWindow(at time.Time, interval time.Duration) (
	day string,
	close time.Time,
) {
	_, close, day = cycleBucket(at, interval)
	return day, close
}

// cycleBucket returns the interval bucket a moment falls in as its
// open, its close, and its label. The sweep's dedup window and the
// draw's cap-reset window both derive from it, so a cap resets when
// the sweep's bucket rolls and the two never disagree about where
// the boundary is. A non-positive interval falls back to the daily
// default.
func cycleBucket(at time.Time, interval time.Duration) (
	start, end time.Time,
	day string,
) {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	start = at.UTC().Truncate(interval)
	return start, start.Add(interval), start.Format(sweepDayLayout)
}

// ErrSweepLogged is the sweep's answer when the interval bucket
// already has its log row: each interval is swept once, and the second
// attempt — a restart's catch-up, a founder's replay, a second
// guildhall on the same ledger — refuses instead of sweeping the
// same surplus twice. The primary key is the gate; the error is how
// the refusal speaks.
var ErrSweepLogged = errors.New(
	"ledger: the interval is already swept — each interval is swept once",
)

// SweepLine is one member's slice of a sweep: the balance the sweep
// read and the groats it gives up. A member the sweep skips — the
// box, an opt-out, a balance at or below the keep-back, a slice that
// floors to zero — has no line.
type SweepLine struct {
	Member  string
	Balance int64
	Swept   int64
}

// SweepLogRow is one swept interval's public record: the day the
// sweep covered, when it ran, the settings it ran under, and its
// totals. The per-member detail lives in the journal (kind "sweep",
// the day on the note); this row is the log's word.
type SweepLogRow struct {
	Day      string
	TS       string
	Interval string
	SliceBP  int64
	KeepBack int64
	Members  int64
	Groats   int64
}

// SweepOpts is one sweep's resolved inputs. Day is the interval
// bucket to sweep (SweepDay's shape); Interval is the interval's
// word for the log row; SliceBP the slice in basis points; KeepBack
// the balance exempt from sweeping; Now when the sweep runs — the
// journal entries and the log row carry it. Cutoff replays the
// journal as it stood before this instant (the backfill's as-of
// balance); zero reads the whole journal. Dry computes the plan and
// writes nothing — the founder's preview with the books open.
type SweepOpts struct {
	Day      string
	Interval string
	SliceBP  int64
	KeepBack int64
	Now      time.Time
	Cutoff   time.Time
	Dry      bool
}

// SweepResult is one sweep's outcome: the bucket, the per-member
// lines in member order, the total groats, whether the run was a
// preview, and the box's depth the sweep leaves (or would leave,
// dry).
type SweepResult struct {
	Day      string
	Lines    []SweepLine
	Total    int64
	Dry      bool
	BoxAfter int64
}

// Sweep runs one interval's sweep: the dedup check, the per-member
// plan, the journal entries, and the log row — one transaction or
// none. The plan reads every member's balance from the journal (the
// projection, never a stored number), skips the club's account and
// the opted-out, and takes each remaining surplus above the
// keep-back down by the slice, floored to whole groats — the sweep
// never takes more than the slice says. A member whose slice floors
// to zero gets no entry: the log's totals count what moved.
//
// The day's primary key is the dedup's teeth: a second sweep of the
// same bucket loses the insert and rolls the whole sweep back, so
// even two guildhalls on one ledger sweep the bucket once. Dry stops
// after the plan — nothing is written, but an already-swept day is
// still refused, so a preview tells the truth.
func (s *Store) Sweep(opts SweepOpts) (SweepResult, error) {
	if opts.Day == "" {
		return SweepResult{}, fmt.Errorf(
			"ledger: sweep needs an interval bucket to sweep, not an empty day")
	}
	if opts.Interval == "" {
		return SweepResult{}, fmt.Errorf(
			"ledger: sweep needs the interval's word for the log row")
	}
	if opts.SliceBP < 0 || opts.SliceBP > sweepBP {
		return SweepResult{}, fmt.Errorf(
			"ledger: sweep slice %d basis points — one of 0 to %d",
			opts.SliceBP, sweepBP)
	}
	if opts.KeepBack < 0 {
		return SweepResult{}, fmt.Errorf(
			"ledger: sweep keep-back %d — a balance kept exempt is not negative",
			opts.KeepBack)
	}
	if opts.Now.IsZero() {
		return SweepResult{}, fmt.Errorf(
			"ledger: sweep needs a run time, not a zero clock")
	}
	var res SweepResult
	err := s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		// The dedup first: an already-swept bucket refuses the whole
		// sweep, so a restart's catch-up and a founder's replay
		// cannot double-take the same surplus.
		if _, err := q.GetSweepLog(ctx, opts.Day); err == nil {
			return fmt.Errorf("ledger: sweep %s: %w", opts.Day, ErrSweepLogged)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("ledger: sweep %s: log read: %w", opts.Day, err)
		}
		lines, total, boxBal, err := sweepPlan(ctx, q, opts)
		if err != nil {
			return err
		}
		if !opts.Dry {
			if err := sweepWrite(ctx, q, opts, lines, total); err != nil {
				return err
			}
		}
		res = SweepResult{
			Day:      opts.Day,
			Lines:    lines,
			Total:    total,
			Dry:      opts.Dry,
			BoxAfter: boxBal + total,
		}
		return nil
	})
	if err != nil {
		// The loser of a cross-process race fails on the write — the
		// deferred transaction's snapshot conflict, or the winner's
		// committed row under the primary key. The winner's row is
		// the truth: re-read it outside the dead transaction and
		// speak the dedup's word, so both halls see the same
		// refusal instead of one seeing a raw lock error.
		if _, gerr := s.q.GetSweepLog(context.Background(), opts.Day); gerr == nil {
			return SweepResult{}, fmt.Errorf(
				"ledger: sweep %s: %w", opts.Day, ErrSweepLogged)
		}
		return SweepResult{}, err
	}
	return res, nil
}

// sweepPlan walks the members and builds the sweep's plan: the
// balances, the exemptions, and the slice of each surplus above the
// keep-back, floored to whole groats — the sweep never takes more
// than the slice says. A member whose slice floors to zero gets no
// line: the log's totals count what moved. It answers with the
// lines, the total, and the box's balance the sweep starts from.
func sweepPlan(
	ctx context.Context,
	q *queries.Queries,
	opts SweepOpts,
) ([]SweepLine, int64, int64, error) {
	bals, err := sweepBalances(ctx, q, opts.Cutoff)
	if err != nil {
		return nil, 0, 0, err
	}
	exempt, err := sweepExempt(ctx, q)
	if err != nil {
		return nil, 0, 0, err
	}
	names, err := q.ListMembers(ctx)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("ledger: sweep %s: members: %w",
			opts.Day, err)
	}
	var total int64
	lines := make([]SweepLine, 0, len(names))
	for _, name := range names {
		r, err := q.GetMember(ctx, name)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("ledger: sweep %s: member %s: %w",
				opts.Day, name, err)
		}
		// The club's account is the receiver, never the giver; the
		// flag is the check, and the box is the only system member
		// today.
		if r.System != 0 || exempt[name] {
			continue
		}
		bal := bals[name]
		surplus := bal - opts.KeepBack
		if surplus <= 0 {
			continue
		}
		// The product must not wrap: a surplus beyond the int64
		// reckoning is skipped rather than swept by an arbitrary
		// wrapped value. No journal path produces such a balance;
		// the guard is for the shape of the math, not the economy.
		if opts.SliceBP > 0 && surplus > math.MaxInt64/int64(opts.SliceBP) {
			continue
		}
		swept := surplus * opts.SliceBP / sweepBP
		if swept <= 0 {
			continue
		}
		lines = append(lines, SweepLine{
			Member: name, Balance: bal, Swept: swept,
		})
		total += swept
	}
	// The box's balance reads straight from the replay — the loop
	// above never needs to have seen the box for it to be right.
	return lines, total, bals[BoxMember], nil
}

// sweepWrite writes the sweep: one journal entry per member into the
// box — debit the member, credit the box, kind "sweep", the day on
// the note — and the log row that proves the interval swept. It
// rides the sweep's transaction: the entries and the log are one act
// or none, and the log's primary key is the dedup's teeth.
func sweepWrite(
	ctx context.Context,
	q *queries.Queries,
	opts SweepOpts,
	lines []SweepLine,
	total int64,
) error {
	for _, line := range lines {
		if _, err := q.AppendEntry(ctx, queries.AppendEntryParams{
			Ts:     formatTS(opts.Now),
			Debit:  line.Member,
			Credit: BoxMember,
			Groats: line.Swept,
			Kind:   "sweep",
			Note:   opts.Day,
		}); err != nil {
			return fmt.Errorf("ledger: sweep %s: entry %s: %w",
				opts.Day, line.Member, err)
		}
	}
	if _, err := q.InsertSweepLog(ctx, queries.InsertSweepLogParams{
		Day:      opts.Day,
		Ts:       formatTS(opts.Now),
		Interval: opts.Interval,
		SliceBp:  opts.SliceBP,
		KeepBack: opts.KeepBack,
		Members:  int64(len(lines)),
		Groats:   total,
	}); err != nil {
		return fmt.Errorf("ledger: sweep %s: log row: %w", opts.Day, err)
	}
	return nil
}

// sweepBalances replays the journal — wholly, or as it stood before
// the cutoff — into one map of every member's balance. The math is
// ReplayBalances': debits down, non-voided credits up. A member
// absent from the map holds no entries and balances zero. The
// cutoff is the backfill's as-of word: the journal's timestamps are
// fixed-width, so the string comparison is the time comparison, and
// entries written after the cutoff — including a later sweep's own
// entries — stay out of the replay.
func sweepBalances(
	ctx context.Context,
	q *queries.Queries,
	cutoff time.Time,
) (map[string]int64, error) {
	rows, err := q.ReplayJournal(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: sweep: replay: %w", err)
	}
	before := ""
	if !cutoff.IsZero() {
		before = formatTS(cutoff)
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		if before != "" && r.Ts >= before {
			continue
		}
		out[r.Debit] -= r.Groats
		if r.Voided == 0 {
			out[r.Credit] += r.Groats
		}
	}
	return out, nil
}

// sweepExempt reads the opt-out state: the members the assembly has
// exempted from the sweep. The default contributes — a member with
// no row is not here.
func sweepExempt(
	ctx context.Context, q *queries.Queries,
) (map[string]bool, error) {
	names, err := q.ListSweepOptOuts(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: sweep: opt-outs: %w", err)
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out, nil
}

// The member_events kinds for the assembly's opt-out decisions: the
// decision is the record, the way the elevation's is.
const (
	EventSweepOptOut = "sweep-opt-out"
	EventSweepOptIn  = "sweep-opt-in"
)

// SetSweepOptOut exempts one member from the sweep — the assembly's
// decision, recorded in one transaction: the state row the sweep
// reads and the member_events record where the member's history can
// see it. The member must exist (a typo must not succeed silently),
// and the club's account holds no opt-out — it never contributes,
// being the box. A second opt-out re-decides: the state row moves
// and the new decision rides beside the old.
func (s *Store) SetSweepOptOut(member, reason string) error {
	if member == "" {
		return fmt.Errorf("ledger: sweep opt-out needs a member, not an empty string")
	}
	if reason == "" {
		return fmt.Errorf(
			"ledger: sweep opt-out for %s needs a reason — the assembly's "+
				"decision is the record", member)
	}
	return s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		now := formatTS(time.Now())
		r, err := q.GetMember(ctx, member)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf(
					"ledger: sweep opt-out: no such member %s", member)
			}
			return fmt.Errorf("ledger: sweep opt-out: member %s: %w", member, err)
		}
		if r.System != 0 {
			return fmt.Errorf(
				"ledger: sweep opt-out for %s: %w — it never contributes, "+
					"being the box", member, ErrSystemMember)
		}
		if err := q.SetSweepOptOut(ctx, queries.SetSweepOptOutParams{
			Member:  member,
			Decided: now,
		}); err != nil {
			return fmt.Errorf("ledger: sweep opt-out %s: %w", member, err)
		}
		if _, err := q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
			Ts:     now,
			Member: member,
			Kind:   EventSweepOptOut,
			Detail: reason,
		}); err != nil {
			return fmt.Errorf("ledger: sweep opt-out %s: event: %w", member, err)
		}
		return nil
	})
}

// ClearSweepOptOut ends one member's exemption — the assembly
// deciding the member contributes again. The member must exist and
// must be opted out (a clear of nothing is a typo, not a decision);
// the decision rides member_events like every other.
func (s *Store) ClearSweepOptOut(member, reason string) error {
	if member == "" {
		return fmt.Errorf("ledger: sweep opt-in needs a member, not an empty string")
	}
	if reason == "" {
		return fmt.Errorf(
			"ledger: sweep opt-in for %s needs a reason — the assembly's "+
				"decision is the record", member)
	}
	return s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		now := formatTS(time.Now())
		if _, err := q.GetMember(ctx, member); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf(
					"ledger: sweep opt-in: no such member %s", member)
			}
			return fmt.Errorf("ledger: sweep opt-in: member %s: %w", member, err)
		}
		n, err := q.DeleteSweepOptOut(ctx, member)
		if err != nil {
			return fmt.Errorf("ledger: sweep opt-in %s: %w", member, err)
		}
		if n == 0 {
			return fmt.Errorf(
				"ledger: sweep opt-in %s: the member is not opted out — "+
					"nothing to clear", member)
		}
		if _, err := q.InsertMemberEvent(ctx, queries.InsertMemberEventParams{
			Ts:     now,
			Member: member,
			Kind:   EventSweepOptIn,
			Detail: reason,
		}); err != nil {
			return fmt.Errorf("ledger: sweep opt-in %s: event: %w", member, err)
		}
		return nil
	})
}

// SweepOptOuts lists the members the assembly has exempted from the
// sweep, in name order — the exemptions the assembly's monthly
// review asks about.
func (s *Store) SweepOptOuts() ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	names, err := s.q.ListSweepOptOuts(context.Background())
	if err != nil {
		return nil, fmt.Errorf("ledger: sweep opt-outs: %w", err)
	}
	return names, nil
}

// SweepLogs reads the public sweep log in day order — the assembly's
// review surface: the intervals swept, the settings each ran under,
// and the totals. The journal carries the per-member detail.
func (s *Store) SweepLogs() ([]SweepLogRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.q.ListSweepLogs(context.Background())
	if err != nil {
		return nil, fmt.Errorf("ledger: sweep log: %w", err)
	}
	out := make([]SweepLogRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, SweepLogRow{
			Day: r.Day, TS: r.Ts, Interval: r.Interval,
			SliceBP: r.SliceBp, KeepBack: r.KeepBack,
			Members: r.Members, Groats: r.Groats,
		})
	}
	return out, nil
}
