package ledger_test

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// fundBox puts groats into the common box — the test's way of giving
// the box something to draw. The debit rides a member that carries
// it: mutual credit, the total unchanged.
func fundBox(t *testing.T, s *ledger.Store, groats int64) {
	t.Helper()
	if err := s.EnsureMember("sponsor"); err != nil {
		t.Fatalf("EnsureMember sponsor: %v", err)
	}
	if _, err := s.Append(ledger.Entry{
		Debit: "sponsor", Credit: ledger.BoxMember,
		Groats: groats, Kind: "gift",
	}); err != nil {
		t.Fatalf("fund box: %v", err)
	}
}

// drawSetup funds the box, ensures alice, and grants her a cap — the
// shape most draw tests start from.
func drawSetup(t *testing.T, s *ledger.Store, box, cap int64) {
	t.Helper()
	fundBox(t, s, box)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap("alice", cap,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
}

// refusalEvents counts the draw-refusal events a member carries.
func refusalEvents(t *testing.T, s *ledger.Store, member string) int {
	t.Helper()
	events, err := s.Events(member)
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
	s := openStore(t)
	drawSetup(t, s, 100, 50)
	res, err := s.Draw("alice", 30, 24*time.Hour, sweepNow, 0)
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
	if bal, _ := s.Balance("alice"); bal != 30 {
		t.Errorf("alice balance = %d, want 30", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 70 {
		t.Errorf("box balance = %d, want 70", bal)
	}
	// The journal carries the draw: kind "draw", the box debited,
	// the member credited, the cycle on the note.
	entries, err := s.Entries()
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
	// A funded draw writes no member event.
	if n := refusalEvents(t, s, "alice"); n != 0 {
		t.Errorf("funded draw wrote %d refusal events, want 0", n)
	}
	// Mutual credit holds through the draw: the books still sum to
	// zero. The draw moves groats from the box to the member; it
	// mints nothing and sinks nothing.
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
}

func TestDrawRespectsTheCap(t *testing.T) {
	s := openStore(t)
	drawSetup(t, s, 100, 50)
	if _, err := s.Draw("alice", 50, 24*time.Hour, sweepNow, 0); err != nil {
		t.Fatalf("Draw: %v", err)
	}
	// The next draw this cycle is refused: the cap cannot fund it.
	_, err := s.Draw("alice", 1, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawCapSpent) {
		t.Fatalf("Draw after cap spent = %v, want ErrDrawCapSpent", err)
	}
	// The assembly hears about it: a refusal event.
	if n := refusalEvents(t, s, "alice"); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}
	// The refused draw moved nothing.
	if bal, _ := s.Balance("alice"); bal != 50 {
		t.Errorf("alice balance = %d, want 50", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 50 {
		t.Errorf("box balance = %d, want 50", bal)
	}
}

func TestDrawRefusesWhenTheBoxIsDry(t *testing.T) {
	s := openStore(t)
	drawSetup(t, s, 10, 50)
	_, err := s.Draw("alice", 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrBoxDry) {
		t.Fatalf("Draw with a dry box = %v, want ErrBoxDry", err)
	}
	if n := refusalEvents(t, s, "alice"); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}
	if bal, _ := s.Balance("alice"); bal != 0 {
		t.Errorf("alice balance = %d, want 0", bal)
	}
	if bal, _ := s.Balance(ledger.BoxMember); bal != 10 {
		t.Errorf("box balance = %d, want 10", bal)
	}
}

// TestDrawCapBindsBeforeTheBox pins the check order: when the cap
// cannot fund the draw and the box is dry at the same time, the cap
// — the member's own bound — is what refuses it, not the box. Both
// conditions hold at once here, so the refusal names the cap.
func TestDrawCapBindsBeforeTheBox(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap("alice", 1,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	// The box is never funded (it sits at 0) and the cap of 1
	// cannot fund a draw of 5: both the cap and the box bind.
	_, err := s.Draw("alice", 5, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawCapSpent) {
		t.Errorf("Draw with a short cap and a dry box = %v, "+
			"want ErrDrawCapSpent — the cap binds before the box",
			err)
	}
}

func TestDrawWithoutACapDrawsNothing(t *testing.T) {
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	// No cap row and the guild default is zero: nothing is granted.
	_, err := s.Draw("alice", 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrDrawNoCap) {
		t.Fatalf("Draw with no cap = %v, want ErrDrawNoCap", err)
	}
	// The refusal is still a record: the assembly hears of the
	// member it turned away, and the detail names the cause.
	events, err := s.Events("alice")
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
	if bal, _ := s.Balance("alice"); bal != 0 {
		t.Errorf("alice balance = %d, want 0", bal)
	}
}

func TestDrawFallsBackToTheGuildDefault(t *testing.T) {
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	// No cap row; the guild default is 20.
	res, err := s.Draw("alice", 15, 24*time.Hour, sweepNow, 20)
	if err != nil {
		t.Fatalf("Draw at the guild default: %v", err)
	}
	if res.Drawn != 15 {
		t.Errorf("drawn = %d, want 15", res.Drawn)
	}
	// The default binds: 15 of 20 drawn, a draw past it is refused.
	if _, err := s.Draw("alice", 10, 24*time.Hour, sweepNow, 20); !errors.Is(
		err, ledger.ErrDrawCapSpent,
	) {
		t.Fatalf("Draw past the default = %v, want ErrDrawCapSpent", err)
	}
}

func TestDrawCapResetsEachCycle(t *testing.T) {
	s := openStore(t)
	drawSetup(t, s, 100, 50)
	if _, err := s.Draw("alice", 50, 24*time.Hour, sweepNow, 0); err != nil {
		t.Fatalf("Draw: %v", err)
	}
	// The same cycle is spent.
	if _, err := s.Draw("alice", 1, 24*time.Hour, sweepNow, 0); !errors.Is(
		err, ledger.ErrDrawCapSpent,
	) {
		t.Fatalf("same-cycle draw = %v, want ErrDrawCapSpent", err)
	}
	// The next cycle resets the cap.
	next := sweepNow.Add(24 * time.Hour)
	if _, err := s.Draw("alice", 50, 24*time.Hour, next, 0); err != nil {
		t.Fatalf("next-cycle Draw: %v", err)
	}
}

func TestSetDrawCapRecordsTheDecision(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap("alice", 50, "the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap: %v", err)
	}
	events, err := s.Events("alice")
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
	caps, err := s.DrawCaps()
	if err != nil {
		t.Fatalf("DrawCaps: %v", err)
	}
	if len(caps) != 1 || caps[0].Member != "alice" || caps[0].Cap != 50 {
		t.Errorf("DrawCaps = %+v, want one cap of 50 for alice", caps)
	}
}

func TestDrawRejectsTheBox(t *testing.T) {
	s := openStore(t)
	fundBox(t, s, 100)
	_, err := s.Draw(ledger.BoxMember, 30, 24*time.Hour, sweepNow, 0)
	if !errors.Is(err, ledger.ErrSystemMember) {
		t.Fatalf("Draw for the box = %v, want ErrSystemMember", err)
	}
}

func TestDrawValidation(t *testing.T) {
	s := openStore(t)
	if _, err := s.Draw("", 30, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with an empty member succeeded")
	}
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if _, err := s.Draw("alice", 0, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with zero groats succeeded")
	}
	if _, err := s.Draw("alice", -5, 24*time.Hour, sweepNow, 0); err == nil {
		t.Error("Draw with negative groats succeeded")
	}
	if _, err := s.Draw("alice", 30, 24*time.Hour, time.Time{}, 0); err == nil {
		t.Error("Draw with a zero clock succeeded")
	}
}

func TestSetDrawCapValidation(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap("alice", -5, "reason"); err == nil {
		t.Error("SetDrawCap with a negative cap succeeded")
	}
	if err := s.SetDrawCap("alice", 50, ""); err == nil {
		t.Error("SetDrawCap with an empty reason succeeded")
	}
	if err := s.SetDrawCap("", 50, "reason"); err == nil {
		t.Error("SetDrawCap with an empty member succeeded")
	}
	if err := s.SetDrawCap("ghost", 50, "reason"); err == nil {
		t.Error("SetDrawCap for an unknown member succeeded")
	}
	if err := s.SetDrawCap(ledger.BoxMember, 50, "reason"); err == nil {
		t.Error("SetDrawCap for the box succeeded")
	}
}

func TestSetDrawCapReDecides(t *testing.T) {
	s := openStore(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	if err := s.SetDrawCap("alice", 50,
		"the assembly granted a cap"); err != nil {
		t.Fatalf("SetDrawCap first: %v", err)
	}
	if err := s.SetDrawCap("alice", 30,
		"the assembly lowered the cap"); err != nil {
		t.Fatalf("SetDrawCap second: %v", err)
	}
	// The row moved to the second decision.
	caps, err := s.DrawCaps()
	if err != nil {
		t.Fatalf("DrawCaps: %v", err)
	}
	if len(caps) != 1 || caps[0].Cap != 30 {
		t.Errorf("DrawCaps = %+v, want one cap of 30 for alice", caps)
	}
	// The history kept both decisions, side by side.
	events, err := s.Events("alice")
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
	s := openStore(t)
	fundBox(t, s, 100)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember alice: %v", err)
	}
	// No cap: every draw is refused for want of one.
	refuse := func(at time.Time) *ledger.DrawRefused {
		t.Helper()
		_, err := s.Draw("alice", 1, 24*time.Hour, at, 0)
		var refused *ledger.DrawRefused
		if !errors.As(err, &refused) ||
			!errors.Is(err, ledger.ErrDrawNoCap) {
			t.Fatalf("draw = %v, want an ErrDrawNoCap refusal", err)
		}
		return refused
	}
	// The first refusal of the cycle is recorded; the rest of the
	// cycle coalesce into it, so the events table does not grow at
	// request rate.
	if r := refuse(sweepNow); !r.Recorded {
		t.Error("first refusal of the cycle should be recorded")
	}
	if r := refuse(sweepNow); r.Recorded {
		t.Error("second refusal of the cycle should coalesce")
	}
	if r := refuse(sweepNow); r.Recorded {
		t.Error("third refusal of the cycle should coalesce")
	}
	if n := refusalEvents(t, s, "alice"); n != 1 {
		t.Errorf("refusal events = %d, want 1", n)
	}
	// The next cycle records its own refusal.
	next := sweepNow.Add(24 * time.Hour)
	if r := refuse(next); !r.Recorded {
		t.Error("first refusal of the next cycle should be recorded")
	}
	if n := refusalEvents(t, s, "alice"); n != 2 {
		t.Errorf("refusal events after next cycle = %d, want 2", n)
	}
}

func TestDrawConcurrentCannotOverspendACap(t *testing.T) {
	s := openStore(t)
	drawSetup(t, s, 1000, 50)
	// Four draws of 20 against a cap of 50: together they ask for
	// 80, but the cap funds at most 40. The store's transaction
	// lock serializes them, so no two can spend one cap between
	// them.
	const n, each = 4, 20
	var wg sync.WaitGroup
	var mu sync.Mutex
	var drawn int64
	var ok int
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := s.Draw(
				"alice", each, 24*time.Hour, sweepNow, 0)
			if err != nil {
				return // refused: the cap is spent
			}
			mu.Lock()
			drawn += res.Drawn
			ok++
			mu.Unlock()
		}()
	}
	wg.Wait()
	// The four draws of 20 are serialized by the store's lock, so
	// the outcome is exact: the first two fund (40 total) and the
	// rest are refused. An off-by-one in the cap accounting would
	// show up here.
	if drawn != 40 {
		t.Errorf("drawn = %d, want 40 — two draws of 20 fund "+
			"against the cap of 50, the rest are refused", drawn)
	}
	if ok != 2 {
		t.Errorf("draws that succeeded = %d, want 2", ok)
	}
	// The journal agrees with what succeeded, and the books still
	// sum to zero.
	entries, err := s.Entries()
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
}
