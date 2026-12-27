package ledger_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

var sweepNow = time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)

const (
	dailyBucket = "2026-06-07T00:00:00Z"
	noonBucket  = "2026-06-07T12:00:00Z"
)

func earn(t *testing.T, s *ledger.Store, member string, groats int64) {
	ctx := context.Background()
	t.Helper()
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn %s: %v", member, err)
	}
}

func TestSweepMovesSurplusIntoTheBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	earn(t, s, "bob", 30)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ctx, ledger.SweepOpts{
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

	if bal, _ := s.Balance(ctx, "alice"); bal != 45 {
		t.Errorf("alice balance = %d, want 45", bal)
	}
	if bal, _ := s.Balance(ctx, "bob"); bal != 27 {
		t.Errorf("bob balance = %d, want 27", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 8 {
		t.Errorf("box balance = %d, want 8", bal)
	}
	if res.BoxAfter != 8 {
		t.Errorf("BoxAfter = %d, want 8", res.BoxAfter)
	}

	entries, err := s.Entries(ctx)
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

	replay, err := s.ReplayBalances(ctx)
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

	logs, err := s.SweepLogs(ctx)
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

// TestSweepCancelledContextWritesNothing drives the store-level path
// the daemon's cancellable sweep context rides: a cancelled context
// must reach the query, so the sweep fails and writes nothing. A
// future edit that re-roots the sweep at context.Background() would
// let the sweep succeed here and fail this test.
func TestSweepCancelledContextWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	dead, cancel := context.WithCancel(ctx)
	cancel()
	_, err := s.Sweep(dead, ledger.SweepOpts{
		Day: dailyBucket, Interval: "24h0m0s", SliceBP: 1000,
		KeepBack: 0, Now: sweepNow,
	})
	if err == nil {
		t.Fatal("the cancelled sweep succeeded; the ctx reached no query")
	}
	if logs, _ := s.SweepLogs(ctx); len(logs) != 0 {
		t.Errorf("sweep log rows = %d, want 0 — the cancelled sweep wrote",
			len(logs))
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the cancelled sweep wrote",
			bal)
	}
}

func TestSweepDedupsTheDay(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	opts := ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	}
	if _, err := s.Sweep(ctx, opts); err != nil {
		t.Fatalf("first sweep: %v", err)
	}

	if _, err := s.Sweep(ctx, opts); !errors.Is(err, ledger.ErrSweepLogged) {
		t.Errorf("second sweep err = %v, want ErrSweepLogged", err)
	}

	logs, _ := s.SweepLogs(ctx)
	if len(logs) != 1 {
		t.Errorf("sweep log rows = %d, want 1", len(logs))
	}
	entries, _ := s.Entries(ctx)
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

func TestSweepKeepBackAndZeroSlices(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "carol", "dan", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	earn(t, s, "bob", 10)
	earn(t, s, "dan", 5)
	earn(t, s, "carol", 20)
	if _, err := s.Gift(ctx, "carol", "dev", 25, "spend", -100); err != nil {
		t.Fatalf("gift: %v", err)
	}
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ctx, ledger.SweepOpts{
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
	if bal, _ := s.Balance(ctx, "bob"); bal != 10 {
		t.Errorf("bob balance = %d, want 10 — the keep-back is exempt", bal)
	}
	if bal, _ := s.Balance(ctx, "carol"); bal != -5 {
		t.Errorf("carol balance = %d, want -5 — a debt is never swept", bal)
	}
	if bal, _ := s.Balance(ctx, "dan"); bal != 5 {
		t.Errorf("dan balance = %d, want 5 — "+
			"a slice that floors to zero writes nothing", bal)
	}
}

func TestSweepSkipsOptOutAndBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "bob", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	earn(t, s, "bob", 30)
	if err := s.SetSweepOptOut(ctx,
		"alice", "the assembly's decision: alice's surplus stays",
	); err != nil {
		t.Fatalf("SetSweepOptOut: %v", err)
	}

	if _, err := s.Gift(ctx,
		"dev", ledger.BoxMember, 20, "donation", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	})
	if err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if len(res.Lines) != 1 || res.Lines[0].Member != "bob" {
		t.Errorf("sweep lines = %+v, want bob only", res.Lines)
	}

	if res.BoxAfter != 23 {
		t.Errorf("BoxAfter = %d, want 23 (20 gifted + 3 swept)", res.BoxAfter)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the opt-out holds", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 23 {
		t.Errorf("box balance = %d, want 23 (20 gifted + 3 swept)", bal)
	}
}

func TestSweepDryWritesNothing(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	res, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow, Dry: true,
	})
	if err != nil {
		t.Fatalf("dry Sweep: %v", err)
	}
	if !res.Dry || res.Total != 5 || res.BoxAfter != 5 {
		t.Errorf("dry result = %+v, want a 5-groat preview", res)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50 — the preview wrote nothing", bal)
	}
	logs, _ := s.SweepLogs(ctx)
	if len(logs) != 0 {
		t.Errorf("sweep log rows = %d, want 0 — the preview wrote nothing", len(logs))
	}

	if _, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("real sweep: %v", err)
	}
	logs, _ = s.SweepLogs(ctx)
	if len(logs) != 1 {
		t.Errorf("sweep log rows = %d, want 1 after the real sweep", len(logs))
	}

	if _, err := s.Sweep(ctx, ledger.SweepOpts{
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
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)

	now := time.Now()
	past := now.Add(-48 * time.Hour)
	pastDay := ledger.SweepDay(past, 24*time.Hour)
	res, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: pastDay, Interval: "24h0m0s", SliceBP: 1000,
		Now: now, Cutoff: past,
	})
	if err != nil {
		t.Fatalf("backfill sweep: %v", err)
	}
	if len(res.Lines) != 0 || res.Total != 0 {
		t.Errorf("backfill before the earning = %+v, want no surplus", res)
	}

	future := now.Add(time.Hour)
	day := ledger.SweepDay(future, 24*time.Hour)
	res, err = s.Sweep(ctx, ledger.SweepOpts{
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

func TestSweepOptOutDecisions(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if err := s.SetSweepOptOut(
		ctx,
		"alice",
		"the assembly's decision",
	); err != nil {
		t.Fatalf("SetSweepOptOut: %v", err)
	}
	out, err := s.SweepOptOuts(ctx)
	if err != nil {
		t.Fatalf("SweepOptOuts: %v", err)
	}
	if len(out) != 1 || out[0] != "alice" {
		t.Errorf("opt-outs = %v, want [alice]", out)
	}
	events, err := s.Events(ctx, "alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	if len(events) != 1 || events[0].Kind != ledger.EventSweepOptOut ||
		events[0].Detail != "the assembly's decision" {
		t.Errorf("alice events = %+v, want the opt-out decision", events)
	}

	if err := s.SetSweepOptOut(
		ctx,
		"alice",
		"the assembly reconsiders",
	); err != nil {
		t.Fatalf("re-decide: %v", err)
	}
	events, _ = s.Events(ctx, "alice")
	if len(events) != 2 {
		t.Errorf("alice events = %d, want 2 after the re-decision", len(events))
	}

	if err := s.ClearSweepOptOut(ctx,
		"alice", "the assembly invites her back",
	); err != nil {
		t.Fatalf("ClearSweepOptOut: %v", err)
	}
	out, _ = s.SweepOptOuts(ctx)
	if len(out) != 0 {
		t.Errorf("opt-outs = %v, want empty after the clear", out)
	}
	events, _ = s.Events(ctx, "alice")
	if len(events) != 3 || events[2].Kind != ledger.EventSweepOptIn {
		t.Errorf("alice events = %+v, want the opt-in decision last", events)
	}

	if err := s.ClearSweepOptOut(ctx, "alice", "again"); err == nil {
		t.Error("clear of a non-opt-out = nil, want a refusal")
	}

	err = s.SetSweepOptOut(ctx, ledger.BoxMember, "x")
	if !errors.Is(err, ledger.ErrSystemMember) {
		t.Errorf("box opt-out err = %v, want ErrSystemMember", err)
	}

	if err := s.SetSweepOptOut(ctx, "ghost", "x"); err == nil {
		t.Error("opt-out of a ghost = nil, want a refusal")
	}
	if err := s.SetSweepOptOut(ctx, "alice", ""); err == nil {
		t.Error("opt-out without a reason = nil, want a refusal")
	}
}

func TestSweepLogIsAppendOnly(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	earn(t, s, "alice", 50)
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ctx, ledger.SweepOpts{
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

func TestSweepValidatesItsInputs(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	base := ledger.SweepOpts{
		Day: "2026-06-07T00:00:00Z", Interval: "24h0m0s",
		SliceBP: 100, Now: sweepNow,
	}
	if _, err := s.Sweep(ctx, base); err != nil {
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
		if _, err := s.Sweep(ctx, opts); err == nil {
			t.Errorf("bad opts %d = %+v, want a refusal", i, opts)
		}
	}
}
