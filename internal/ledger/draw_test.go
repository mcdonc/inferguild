package ledger_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func fundBox(t *testing.T, s *ledger.Store, groats int64) {
	ctx := context.Background()
	t.Helper()
	if err := s.EnsureMember(ctx, "sponsor"); err != nil {
		t.Fatalf("EnsureMember sponsor: %v", err)
	}
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "sponsor", Credit: ledger.BoxMember,
		Groats: groats, Kind: "gift",
	}); err != nil {
		t.Fatalf("fund box: %v", err)
	}
}

func drawSetup(t *testing.T, s *ledger.Store, box int64) {
	ctx := context.Background()
	t.Helper()
	fundBox(t, s, box)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap(ctx, "alice", 50,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
}

func refusalEvents(t *testing.T, s *ledger.Store) int {
	ctx := context.Background()
	t.Helper()
	events, err := s.Events(ctx, "alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	n := 0
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawRefused {
			n++
		}
	}
	return n
}

func TestDrawFundsAMemberFromTheBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 100)
	res, err := s.Draw(ctx, "alice", 30, 24*time.Hour, sweepNow, 0)
	if err != nil {
		t.Fatalf("Draw: %v", err)
	}
	if res.Drawn != 30 {
		t.Errorf("drawn = %d, want 30", res.Drawn)
	}
	if res.Cycle != dailyBucket {
		t.Errorf("cycle = %q, want %q", res.Cycle, dailyBucket)
	}
	if res.Remaining != 20 {
		t.Errorf("remaining = %d, want 20", res.Remaining)
	}
	if res.BoxAfter != 70 {
		t.Errorf("box after = %d, want 70", res.BoxAfter)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 30 {
		t.Errorf("alice balance = %d, want 30", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 70 {
		t.Errorf("box balance = %d, want 70", bal)
	}

	entries, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	draws := 0
	for _, e := range entries {
		if e.Kind != "draw" {
			continue
		}
		draws++
		if e.Debit != ledger.BoxMember {
			t.Errorf("draw debit = %q, want the box", e.Debit)
		}
		if e.Credit != "alice" {
			t.Errorf("draw credit = %q, want alice", e.Credit)
		}
		if e.Groats != 30 {
			t.Errorf("draw groats = %d, want 30", e.Groats)
		}
		if e.Note != dailyBucket {
			t.Errorf("draw note = %q, want %q", e.Note, dailyBucket)
		}
	}
	if draws != 1 {
		t.Errorf("draw entries = %d, want 1", draws)
	}

	if n := refusalEvents(t, s); n != 0 {
		t.Errorf("funded draw wrote %d refusal events, want 0", n)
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
}

func TestDrawRespectsTheCap(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 100)
	if _, err := s.Draw(ctx, "alice", 50, 24*time.Hour, sweepNow, 0); err != nil {
		t.Fatalf("Draw: %v", err)
	}

	_, err := s.Draw(ctx, "alice", 1, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawCapSpent) {
		t.Fatalf("Draw after cap spent = %v, want ErrDrawCapSpent", err)
	}

	if n := refusalEvents(t, s); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}

	if bal, _ := s.Balance(ctx, "alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 50 {
		t.Errorf("box balance = %d, want 50", bal)
	}
}

func TestDrawRefusesWhenTheBoxIsDry(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 10)
	_, err := s.Draw(ctx, "alice", 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrBoxDry) {
		t.Fatalf("Draw with a dry box = %v, want ErrBoxDry", err)
	}
	if n := refusalEvents(t, s); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 0 {
		t.Errorf("alice balance = %d, want 0", bal)
	}
	if bal, _ := s.Balance(ctx, ledger.BoxMember); bal != 10 {
		t.Errorf("box balance = %d, want 10", bal)
	}
}

func TestDrawCapBindsBeforeTheBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap(ctx, "alice", 1,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}

	_, err := s.Draw(ctx, "alice", 5, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawCapSpent) {
		t.Errorf("Draw with a short cap and a dry box = %v, "+
			"want ErrDrawCapSpent — the cap binds before the box",
			err)
	}
}

func TestDrawWithoutACapDrawsNothing(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}

	_, err := s.Draw(ctx, "alice", 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawNoCap) {
		t.Fatalf("Draw with no cap = %v, want ErrDrawNoCap", err)
	}

	events, err := s.Events(ctx, "alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	var found bool
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawRefused {
			found = true
			if !strings.Contains(ev.Detail, "no draw cap") {
				t.Errorf("refusal detail = %q, want it to name the cause",
					ev.Detail)
			}
		}
	}
	if !found {
		t.Error("no-cap draw wrote no refusal event")
	}
	if bal, _ := s.Balance(ctx, "alice"); bal != 0 {
		t.Errorf("alice balance = %d, want 0", bal)
	}
}

func TestDrawFallsBackToTheGuildDefault(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}

	res, err := s.Draw(ctx, "alice", 15, 24*time.Hour, sweepNow, 20)
	if err != nil {
		t.Fatalf("Draw at the guild default: %v", err)
	}
	if res.Drawn != 15 {
		t.Errorf("drawn = %d, want 15", res.Drawn)
	}

	if _, err := s.Draw(ctx, "alice", 10, 24*time.Hour, sweepNow, 20); !errors.Is(
		err, ledger.ErrDrawCapSpent,
	) {
		t.Fatalf("Draw past the default = %v, want ErrDrawCapSpent", err)
	}
}

func TestDrawCapResetsEachCycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 100)
	if _, err := s.Draw(ctx, "alice", 50, 24*time.Hour, sweepNow, 0); err != nil {
		t.Fatalf("Draw: %v", err)
	}

	if _, err := s.Draw(ctx, "alice", 1, 24*time.Hour, sweepNow, 0); !errors.Is(
		err, ledger.ErrDrawCapSpent,
	) {
		t.Fatalf("same-cycle draw = %v, want ErrDrawCapSpent", err)
	}

	next := sweepNow.Add(24 * time.Hour)
	if _, err := s.Draw(ctx, "alice", 50, 24*time.Hour, next, 0); err != nil {
		t.Fatalf("next-cycle Draw: %v", err)
	}
}

func TestSetDrawCapRecordsTheDecision(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap(
		ctx,
		"alice",
		50,
		"the assembly granted a cap",
	); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	events, err := s.Events(ctx, "alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	found := false
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawCapSet {
			found = true
			if ev.Detail != "the assembly granted a cap" {
				t.Errorf("event detail = %q", ev.Detail)
			}
		}
	}
	if !found {
		t.Error("SetDrawCap wrote no member event")
	}
	caps, err := s.DrawCaps(ctx)
	if err != nil {
		t.Fatalf("DrawCaps: %v", err)
	}
	if len(caps) != 1 || caps[0].Member != "alice" || caps[0].Cap != 50 {
		t.Errorf("DrawCaps = %+v, want one cap of 50 for alice", caps)
	}
}

func TestDrawRejectsTheBox(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	fundBox(t, s, 100)
	_, err := s.Draw(ctx, ledger.BoxMember, 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrSystemMember) {
		t.Fatalf("Draw for the box = %v, want ErrSystemMember", err)
	}
}

func TestDrawValidation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if _, err := s.Draw(ctx, "", 30, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with an empty member succeeded")
	}
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if _, err := s.Draw(ctx, "alice", 0, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with zero groats succeeded")
	}
	if _, err := s.Draw(ctx, "alice", -5, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with negative groats succeeded")
	}
	if _, err := s.Draw(
		ctx,
		"alice",
		30,
		24*time.Hour,
		time.Time{},
		0,
	); err == nil {
		t.Error("Draw with a zero clock succeeded")
	}
}

func TestSetDrawCapValidation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap(ctx, "alice", -5, "reason"); err == nil {
		t.Error("SetDrawCap with a negative cap succeeded")
	}
	if err := s.SetDrawCap(ctx, "alice", 50, ""); err == nil {
		t.Error("SetDrawCap with an empty reason succeeded")
	}
	if err := s.SetDrawCap(ctx, "", 50, "reason"); err == nil {
		t.Error("SetDrawCap with an empty member succeeded")
	}
	if err := s.SetDrawCap(ctx, "ghost", 50, "reason"); err == nil {
		t.Error("SetDrawCap for an unknown member succeeded")
	}
	if err := s.SetDrawCap(ctx, ledger.BoxMember, 50, "reason"); err == nil {
		t.Error("SetDrawCap for the box succeeded")
	}
}

func TestSetDrawCapReDecides(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap(ctx, "alice", 50,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap first: %v", err)
	}
	if err := s.SetDrawCap(ctx, "alice", 30,
		"the assembly lowered the cap"); err != nil {
		t.Fatalf("SetDrawCap second: %v", err)
	}

	caps, err := s.DrawCaps(ctx)
	if err != nil {
		t.Fatalf("DrawCaps: %v", err)
	}
	if len(caps) != 1 || caps[0].Cap != 30 {
		t.Errorf("DrawCaps = %+v, want one cap of 30 for alice", caps)
	}

	events, err := s.Events(ctx, "alice")
	if err != nil {
		t.Fatalf("events: %v", err)
	}
	decisions := 0
	for _, ev := range events {
		if ev.Kind == ledger.EventDrawCapSet {
			decisions++
		}
	}
	if decisions != 2 {
		t.Errorf("draw-cap-set events = %d, want 2", decisions)
	}
}

func TestDrawRefusalCoalescesWithinACycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember(ctx, "alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}

	refuse := func(at time.Time) *ledger.DrawRefused {
		t.Helper()
		_, err := s.Draw(ctx, "alice", 1, 24*time.Hour, at, 0)
		var refused *ledger.DrawRefused
		if !errors.As(err, &refused) ||
			!errors.Is(err, ledger.ErrDrawNoCap) {
			t.Fatalf("draw = %v, want an ErrDrawNoCap refusal", err)
		}
		return refused
	}

	if r := refuse(sweepNow); !r.Recorded {
		t.Error("first refusal of the cycle should be recorded")
	}
	if r := refuse(sweepNow); r.Recorded {
		t.Error("second refusal of the cycle should coalesce")
	}
	if r := refuse(sweepNow); r.Recorded {
		t.Error("third refusal of the cycle should coalesce")
	}
	if n := refusalEvents(t, s); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}

	next := sweepNow.Add(24 * time.Hour)
	if r := refuse(next); !r.Recorded {
		t.Error("first refusal of the next cycle should be recorded")
	}
	if n := refusalEvents(t, s); n != 2 {
		t.Errorf("refusal events after next cycle = %d, want 2", n)
	}
}

func TestDrawConcurrentCannotOverspendACap(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 1000)

	const n, each = 4, 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	var drawn int64
	var ok int
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Draw(ctx,
				"alice", each, 24*time.Hour, sweepNow, 0)
			if err != nil {
				return
			}
			mu.Lock()
			drawn += res.Drawn
			ok++
			mu.Unlock()
		}()
	}
	wg.Wait()

	if drawn != 40 {
		t.Errorf("drawn = %d, want 40 — two draws of 20 fund "+
			"against the cap of 50, the rest are refused", drawn)
	}
	if ok != 2 {
		t.Errorf("draws that succeeded = %d, want 2", ok)
	}

	entries, err := s.Entries(ctx)
	if err != nil {
		t.Fatalf("entries: %v", err)
	}
	var journal int64
	for _, e := range entries {
		if e.Kind == "draw" {
			journal += e.Groats
		}
	}
	if journal != drawn {
		t.Errorf("journal draws = %d, want %d", journal, drawn)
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
}

// TestDrawIsNotEarnings pins the earnings surface's semantics
// (#362): a draw is the box funding a member, given by the club, not
// served for. Earnings is what serving others paid the member —
// before the fix, a draw's credit leg inflated it, and the account
// tab showed drawn groats as serving income.
func TestDrawIsNotEarnings(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 100)
	if _, err := s.Draw(ctx, "alice", 30, 24*time.Hour, sweepNow, 0); err != nil {
		t.Fatalf("Draw: %v", err)
	}
	if e, _ := s.Earnings(ctx, "alice"); e != 0 {
		t.Errorf("Earnings(alice) = %d after a draw of 30, want 0 — a "+
			"draw is the box funding the member, not serving income", e)
	}
	// Serving is what the tab counts: a spend credit lands, a draw
	// does not move it.
	if _, err := s.Append(ctx, ledger.Entry{
		Debit: "sponsor", Credit: "alice", Groats: 12, Kind: "spend",
		Job: "j_drawearn",
	}); err != nil {
		t.Fatalf("append spend: %v", err)
	}
	if e, _ := s.Earnings(ctx, "alice"); e != 12 {
		t.Errorf("Earnings(alice) = %d, want 12 — the spend credit "+
			"alone", e)
	}
	// The sweep's receipts are the box's, not a member's keep either.
	day := ledger.SweepDay(sweepNow, 24*time.Hour)
	if _, err := s.Sweep(ctx, ledger.SweepOpts{
		Day: day, Interval: "24h0m0s", SliceBP: 1000, KeepBack: 0,
		Now: sweepNow,
	}); err != nil {
		t.Fatalf("Sweep: %v", err)
	}
	if e, _ := s.Earnings(ctx, ledger.BoxMember); e != 0 {
		t.Errorf("Earnings(box) = %d after a sweep, want 0 — the sweep "+
			"receipt is the box's, not earned", e)
	}
}

// TestDrawWindowBoundaries pins the cycle window's bottom edge: a
// draw landing exactly on the bucket's start counts against that
// cycle's cap. The window is half-open, [start, end), and the store
// sums it with ts >= start — an edge that moved to ts > start would
// let a boundary draw slip the cap (the property test's clock hits
// boundaries only by luck, so the edge gets its own case).
func TestDrawWindowBoundaries(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	drawSetup(t, s, 1000)
	midnight := time.Date(2026, 6, 7, 0, 0, 0, 0, time.UTC)
	noon := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	nextMidnight := midnight.Add(24 * time.Hour)

	if _, err := s.Draw(ctx, "alice", 30, 24*time.Hour, midnight, 0); err != nil {
		t.Fatalf("draw at the cycle's start: %v", err)
	}
	// 30 of the 50 cap is spent; 25 more does not fit — the
	// midnight draw counts against the cycle it opened.
	if _, err := s.Draw(ctx, "alice", 25, 24*time.Hour, noon, 0); err == nil {
		t.Fatal("a draw of 25 past the cap's remaining 20 was allowed" +
			" — the boundary draw escaped the cycle's window")
	}
	// The next bucket opens with the cap reset: the same 25 lands.
	res, err := s.Draw(ctx, "alice", 25, 24*time.Hour, nextMidnight, 0)
	if err != nil {
		t.Fatalf("draw at the next cycle's start: %v", err)
	}
	if res.Remaining != 25 {
		t.Errorf("remaining = %d, want 25 — the cap reset at the bucket",
			res.Remaining)
	}
}
