package ledger_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// sweepNow is the fixed clock the sweep tests run under: a Sunday
// noon UTC, so the daily bucket is the plain day and a twelve-hour
// interval splits it cleanly.
var sweepNow = time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

// The buckets the day tests assert against: sweepNow's daily bucket
// and the noon bucket a twelve-hour interval splits the day into.
const (
	dailyBucket = "2026-06-07T00:00:00Z"
	noonBucket  = "2026-06-07T12:00:00Z"
)

// earn credits a member from the dev account — the test's way of
// putting real credit on a balance.
func earn(t *testing.T, s *ledger.Store, member string, groats int64) {
	t.Helper()
	if _, err := s.Append(ledger.Entry{
		Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn %s: %v", member, err)
	}
}

// TestSweepMovesSurplusIntoTheBox pins #265's core: one sweep reads
// the balances, takes the slice of each surplus above the keep-back,
// writes one journal entry per member into the box plus one log row,
// and the total is unchanged — mutual credit, no minting sink.
func TestSweepMovesSurplusIntoTheBox(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	earn(t, s, "bob", 30)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000, KeepBack: 0,
		Now: sweepNow,
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if res.Total != 8 {
		t.Errorf("sweep total = %d, want 8 (10%% of 50 and 30)", res.Total)
	}
	if len(res.Lines) != 2 {
		t.Errorf("sweep lines = %d, want 2", len(res.Lines))
	}
	// The balances moved: alice 45, bob 27, the box holds the 8.
	if bal, _ := s.Balance("alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45", bal)
	}
	if bal, _ := s.Balance("bob"); bal != 27 {
		t.Errorf("bob balance = %d, want 27", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 8 {
		t.Errorf("box balance = %d, want 8", bal)
	}
	if res.BoxAfter != 8 {
		t.Errorf("BoxAfter = %d, want 8", res.BoxAfter)
	}
	// The journal carries one entry per member: kind "sweep", the
	// day on the note, debit the member, credit the box.
	entries, err := s.Entries()
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	sweeps := 0
	for _, e := range entries {
		if e.Kind != "sweep" {
			continue
		}
		sweeps++
		if e.Note != day {
			t.Errorf("sweep entry note = %q, want %q", e.Note, day)
		}
		if e.Credit != ledger.BoxMember {
			t.Errorf("sweep entry credit = %q, want the box", e.Credit)
		}
		if e.Debit != "alice" && e.Debit != "bob" {
			t.Errorf("sweep entry debit = %q, want a swept member", e.Debit)
		}
	}
	if sweeps != 2 {
		t.Errorf("sweep entries = %d, want 2", sweeps)
	}
	// The total is unchanged: mutual credit, no minting sink.
	replay, err := s.ReplayBalances()
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	var sum int64
	for _, b := range replay {
		sum += b
	}
	if sum != 0 {
		t.Errorf("replay sum = %d, want 0", sum)
	}
	// The log row is the interval's proof, with the settings it ran
	// under and the totals.
	logs, err := s.SweepLogs()
	if err != nil {
		t.Fatalf("sweep logs: %v", err)
	}
	if len(logs) != 1 {
		t.Fatalf("sweep log rows = %d, want 1", len(logs))
	}
	row := logs[0]
	if row.Day != day || row.Interval != "24h0m0s" ||
		row.SliceBP != 1000 || row.KeepBack != 0 ||
		row.Members != 2 || row.Groats != 8 {
		t.Errorf("sweep log row = %+v, want the day's proof", row)
	}
}

// TestSweepDedupsTheDay pins the restart contract: a second sweep of
// the same interval bucket refuses — each interval is swept once — and
// nothing is written twice.
func TestSweepDedupsTheDay(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	opts := ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	}
	if _, err := s.Sweep(opts); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	// A restart's catch-up, a founder's replay, a second guildhall:
	// all refuse the same way.
	if _, err := s.Sweep(opts); !errors.Is(err, ledger.ErrSweepLogged) {
		t.Errorf("second sweep err = %v, want ErrSweepLogged", err)
	}
	// And the refusal wrote nothing: one log row, one sweep entry.
	logs, _ := s.SweepLogs()
	if len(logs) != 1 {
		t.Errorf("sweep log rows = %d, want 1", len(logs))
	}
	entries, _ := s.Entries()
	sweeps := 0
	for _, e := range entries {
		if e.Kind == "sweep" {
			sweeps++
		}
	}
	if sweeps != 1 {
		t.Errorf("sweep entries = %d, want 1 — "+
			"but alice's 10%% is 5 groats in one entry", sweeps)
	}
}

// TestSweepKeepBackAndZeroSlices pins the math's edges: the
// keep-back exempts its groats from the slice, a surplus at or below
// the keep-back is untouched, a negative balance is untouched, and a
// slice that floors to zero writes no entry.
func TestSweepKeepBackAndZeroSlices(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "carol", "dan", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50) // surplus 40 above the keep-back of 10
	earn(t, s, "bob", 10)   // exactly the keep-back: nothing to sweep
	earn(t, s, "dan", 5)    // ten percent of 5 floors to zero
	earn(t, s, "carol", 20) // then spends into debt: never swept
	if _, err := s.Gift("carol", "dev", 25, "spend", -100); err != nil {
		t.Fatalf("gift: %v", err)
	}
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000, KeepBack: 10,
		Now: sweepNow,
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(res.Lines) != 1 || res.Lines[0].Member != "alice" ||
		res.Lines[0].Swept != 4 {
		t.Fatalf("sweep lines = %+v, want alice giving up 4 (10%% of 40)",
			res.Lines)
	}
	if bal, _ := s.Balance("bob"); bal != 10 {
		t.Errorf("bob balance = %d, want 10 — the keep-back is exempt", bal)
	}
	if bal, _ := s.Balance("carol"); bal != -5 {
		t.Errorf("carol balance = %d, want -5 — a debt is never swept", bal)
	}
	if bal, _ := s.Balance("dan"); bal != 5 {
		t.Errorf("dan balance = %d, want 5 — "+
			"a slice that floors to zero writes nothing", bal)
	}
}

// TestSweepSkipsOptOutAndBox pins the two exemptions: the
// assembly's opted-out member is not swept, and the club's own
// account — the receiver — is never swept, whatever its balance.
func TestSweepSkipsOptOutAndBox(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	earn(t, s, "bob", 30)
	if err := s.SetSweepOptOut(
		"alice", "the assembly's decision: alice's surplus stays",
	); err != nil {
		t.Fatalf("SetSweepOptOut: %v", err)
	}
	// The box earns a balance of its own (a gift into it) — the
	// sweep must leave it alone.
	if _, err := s.Gift(
		"dev", ledger.BoxMember, 20, "donation", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(res.Lines) != 1 || res.Lines[0].Member != "bob" {
		t.Errorf("sweep lines = %+v, want bob only", res.Lines)
	}
	// The box's depth the sweep leaves: the 20 it held plus the 3
	// bob gives up.
	if res.BoxAfter != 23 {
		t.Errorf("BoxAfter = %d, want 23 (20 gifted + 3 swept)", res.BoxAfter)
	}
	if bal, _ := s.Balance("alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the opt-out holds", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 23 {
		t.Errorf("box balance = %d, want 23 (20 gifted + 3 swept)", bal)
	}
}

// TestSweepDryWritesNothing pins the preview: the plan computes, the
// box's future depth shows, and the journal and the log stay clean —
// then the real sweep of the same day still works.
func TestSweepDryWritesNothing(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow, Dry: true,
	})
	if err != nil {
		t.Fatalf("dry Sweep: %v", err)
	}
	if !res.Dry || res.Total != 5 || res.BoxAfter != 5 {
		t.Errorf("dry result = %+v, want a 5-groat preview", res)
	}
	if bal, _ := s.Balance("alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the preview wrote nothing", bal)
	}
	logs, _ := s.SweepLogs()
	if len(logs) != 0 {
		t.Errorf("sweep log rows = %d, want 0 — the preview wrote nothing", len(logs))
	}
	// The real sweep then lands.
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("real sweep: %v", err)
	}
	logs, _ = s.SweepLogs()
	if len(logs) != 1 {
		t.Errorf("sweep log rows = %d, want 1 after the real sweep", len(logs))
	}
	// A preview of the swept day refuses, so the preview tells the
	// truth.
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow, Dry: true,
	}); !errors.Is(err, ledger.ErrSweepLogged) {
		t.Errorf("dry sweep of the swept day err = %v, want ErrSweepLogged", err)
	}
}

// TestSweepBackfillReplaysTheDay pins the --day mechanics: the
// cutoff replays the journal as it stood before the instant, so a
// day backfilled before the earning sweeps nothing, and a later
// sweep's own entries never leak into an earlier day's replay.
func TestSweepBackfillReplaysTheDay(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50) // ts is the real now
	// The earning's timestamp is the real now, so the cutoffs are
	// too: a day before it, the journal as it stood holds no
	// credit, and the sweep finds no surplus. The two cutoffs sit
	// on different days whatever hour the test runs in.
	now := time.Now()
	past := now.Add(-48 * time.Hour)
	pastDay := ledger.SweepDay(past, 24*time.Hour)
	res, err := s.Sweep(ledger.SweepOpts{
		Day: pastDay, Interval: "24h0m0s", SliceBP: 1000,
		Now: now, Cutoff: past,
	})
	if err != nil {
		t.Fatalf("backfill sweep: %v", err)
	}
	if len(res.Lines) != 0 || res.Total != 0 {
		t.Errorf("backfill before the earning = %+v, want no surplus", res)
	}
	// The cutoff after the earning: the replay sees the 50.
	future := now.Add(time.Hour)
	day := ledger.SweepDay(future, 24*time.Hour)
	res, err = s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: now, Cutoff: future,
	})
	if err != nil {
		t.Fatalf("backfill after the earning: %v", err)
	}
	if len(res.Lines) != 1 || res.Lines[0].Swept != 5 {
		t.Errorf("backfill after the earning = %+v, want alice giving up 5", res)
	}
}

// TestSweepOptOutDecisions pins the assembly's exemption as a
// recorded decision: the state row the sweep reads, the member_events
// record beside it, and the refusals a typo deserves.
func TestSweepOptOutDecisions(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if err := s.SetSweepOptOut("alice", "the assembly's decision"); err != nil {
		t.Fatalf("SetSweepOptOut: %v", err)
	}
	out, err := s.SweepOptOuts()
	if err != nil {
		t.Fatalf("SweepOptOuts: %v", err)
	}
	if len(out) != 1 || out[0] != "alice" {
		t.Errorf("opt-outs = %v, want [alice]", out)
	}
	events, err := s.Events("alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Kind != ledger.EventSweepOptOut ||
		events[0].Detail != "the assembly's decision" {
		t.Errorf("alice events = %+v, want the opt-out decision", events)
	}
	// A second opt-out re-decides: the row moves, the new decision
	// rides beside the old.
	if err := s.SetSweepOptOut("alice", "the assembly reconsiders"); err != nil {
		t.Fatalf("re-decide: %v", err)
	}
	events, _ = s.Events("alice")
	if len(events) != 2 {
		t.Errorf("alice events = %d, want 2 after the re-decision", len(events))
	}
	// Clearing ends the exemption and records the decision.
	if err := s.ClearSweepOptOut(
		"alice", "the assembly invites her back",
	); err != nil {
		t.Fatalf("ClearSweepOptOut: %v", err)
	}
	out, _ = s.SweepOptOuts()
	if len(out) != 0 {
		t.Errorf("opt-outs = %v, want empty after the clear", out)
	}
	events, _ = s.Events("alice")
	if len(events) != 3 || events[2].Kind != ledger.EventSweepOptIn {
		t.Errorf("alice events = %+v, want the opt-in decision last", events)
	}
	// Clearing a member who never opted out is a typo, not a
	// decision.
	if err := s.ClearSweepOptOut("alice", "again"); err == nil {
		t.Error("clear of a non-opt-out = nil, want a refusal")
	}
	// The club's account holds no opt-out — it never contributes.
	err = s.SetSweepOptOut(ledger.BoxMember, "x")
	if !errors.Is(err, ledger.ErrSystemMember) {
		t.Errorf("box opt-out err = %v, want ErrSystemMember", err)
	}
	// A ghost member is refused, and a decision without a reason is
	// not a decision.
	if err := s.SetSweepOptOut("ghost", "x"); err == nil {
		t.Error("opt-out of a ghost = nil, want a refusal")
	}
	if err := s.SetSweepOptOut("alice", ""); err == nil {
		t.Error("opt-out without a reason = nil, want a refusal")
	}
}

// TestSweepLogIsAppendOnly pins the log's discipline: the triggers
// refuse the rewrite, the way the journal's do.
func TestSweepLogIsAppendOnly(t *testing.T) {
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if _, err := s.DB().Exec(
		"UPDATE sweep_log SET groats = 0 WHERE day = ?", day,
	); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Errorf("sweep_log update err = %v, want the append-only refusal", err)
	}
	if _, err := s.DB().Exec(
		"DELETE FROM sweep_log WHERE day = ?", day,
	); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Errorf("sweep_log delete err = %v, want the append-only refusal", err)
	}
}

// TestSweepDayBuckets pins the dedup key's shape: the daily bucket
// is the UTC day, a twelve-hour interval splits the day in half, and
// a non-positive interval falls back to the daily default.
func TestSweepDayBuckets(t *testing.T) {
	if got := ledger.SweepDay(sweepNow, 24*time.Hour); got != dailyBucket {
		t.Errorf("daily bucket = %q, want the UTC day", got)
	}
	morning := time.Date(2026, 6, 7, 8, 0, 0, 0, time.UTC)
	if got := ledger.SweepDay(morning, 12*time.Hour); got != dailyBucket {
		t.Errorf("morning half-day bucket = %q, want midnight", got)
	}
	evening := time.Date(2026, 6, 7, 14, 0, 0, 0, time.UTC)
	if got := ledger.SweepDay(evening, 12*time.Hour); got != noonBucket {
		t.Errorf("afternoon half-day bucket = %q, want noon", got)
	}
	if got := ledger.SweepDay(sweepNow, 0); got != dailyBucket {
		t.Errorf("zero-interval bucket = %q, want the daily default", got)
	}
}

// TestSweepValidatesItsInputs pins the refusals: a slice outside the
// basis points, a negative keep-back, an empty day, and a zero clock
// are misconfigurations, not sweeps.
func TestSweepValidatesItsInputs(t *testing.T) {
	s := openStore(t)
	base := ledger.SweepOpts{
		Day: "2026-06-07T00:00:00Z", Interval: "24h0m0s",
		SliceBP: 100, Now: sweepNow,
	}
	if _, err := s.Sweep(base); err != nil {
		t.Fatalf("valid sweep: %v", err)
	}
	bad := []ledger.SweepOpts{
		{Day: "", Interval: "24h0m0s", SliceBP: 100, Now: sweepNow},
		{Day: base.Day, Interval: "", SliceBP: 100, Now: sweepNow},
		{Day: base.Day, Interval: "24h0m0s", SliceBP: -1, Now: sweepNow},
		{Day: base.Day, Interval: "24h0m0s", SliceBP: 10001, Now: sweepNow},
		{Day: base.Day, Interval: "24h0m0s", SliceBP: 100,
			KeepBack: -1, Now: sweepNow},
		{Day: base.Day, Interval: "24h0m0s", SliceBP: 100, Now: time.Time{}},
	}
	for i, opts := range bad {
		if _, err := s.Sweep(opts); err == nil {
			t.Errorf("bad opts %d = %+v, want a refusal", i, opts)
		}
	}
}
