package relay

import (
	"testing"
	"time"
)

// --- #276: the reject tracker's discipline — hysteresis, the
// --- routine share, the window's fade, the ring's bound — on a
// --- controlled clock.

func TestRejectsColdStartIsNeverRoutine(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)
	if ratio, concluded, routine := rj.reject("n_a"); routine ||
		ratio != 0 || concluded != 1 {
		t.Fatalf(
			"a node's first reject read %v/%d routine=%v — one confession "+
				"is not a routine",
			ratio, concluded, routine,
		)
	}
	if set := rj.routineSet(); len(set) != 0 {
		t.Fatalf("routineSet holds %v — a cold node is judged by nothing", set)
	}
}

func TestRejectsHysteresisNeedsSamples(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)

	// Two rejects: an absurd ratio, but two concluded jobs judge
	// nothing — the sample floor holds.
	for i := 0; i < rejectMinSamples-1; i++ {
		clk.advance(time.Second)
		if _, concluded, routine := rj.reject("n_a"); routine ||
			concluded != i+1 {
			t.Fatalf(
				"reject #%d read routine=%v concluded=%d — the hysteresis "+
					"floor is %d",
				i+1, routine, concluded, rejectMinSamples,
			)
		}
	}

	// The third reject clears the floor at a ratio of one: the
	// node is a routine rejecter.
	_, concluded, routine := rj.reject("n_a")
	if !routine || concluded != rejectMinSamples {
		t.Fatalf(
			"three rejects of three did not read routine (%v, %d concluded)",
			routine, concluded,
		)
	}
	if set := rj.routineSet(); !set["n_a"] {
		t.Fatalf("routineSet lost the routine node: %v", set)
	}
}

func TestRejectsHalfIsRoutine(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)

	// Three rejects, three serves, interleaved: history at the
	// boundary — half the concluded jobs are rejects.
	for i := 0; i < 3; i++ {
		clk.advance(time.Second)
		rj.reject("n_a")
		clk.advance(time.Second)
		rj.served("n_a")
	}
	// A fourth reject: 4 of 7 — over half, routine.
	ratio, concluded, routine := rj.reject("n_a")
	if !routine || ratio != 4.0/7.0 || concluded != 7 {
		t.Fatalf(
			"4 rejects of 7 read %v/%d routine=%v — over half is routine",
			ratio, concluded, routine,
		)
	}
	// A serve dilutes to exactly half: still routine — half is
	// routine.
	ratio, concluded, routine = rj.served("n_a")
	if !routine || ratio != 0.5 || concluded != 8 {
		t.Fatalf(
			"4 rejects of 8 read %v/%d routine=%v — half is routine",
			ratio, concluded, routine,
		)
	}
	// Serves keep diluting: two more take the node under half, and
	// a fifth reject does not lift it back over.
	clk.advance(time.Second)
	rj.served("n_a")
	clk.advance(time.Second)
	rj.served("n_a")
	ratio, concluded, routine = rj.reject("n_a")
	if routine || ratio != 5.0/11.0 || concluded != 11 {
		t.Fatalf(
			"5 rejects of 11 read %v/%d routine=%v — the node served its "+
				"way under half",
			ratio, concluded, routine,
		)
	}
	if set := rj.routineSet(); set["n_a"] {
		t.Fatalf("routineSet kept the recovered node: %v", set)
	}
}

func TestRejectsFadesWithTheWindow(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)
	for i := 0; i < rejectMinSamples; i++ {
		clk.advance(time.Second)
		rj.reject("n_a")
	}
	if _, _, routine := rj.reject("n_a"); !routine {
		t.Fatal("the rejecting node was not routine before the window passed")
	}
	// The window passed with the node idle: nothing is recent, so
	// nothing is judged — the confessions aged out, and the node
	// may earn its place back.
	clk.advance(rejectWindow + time.Minute)
	if ratio, concluded, routine := rj.reject("n_a"); routine ||
		ratio != 0 || concluded != 1 {
		t.Fatalf(
			"an aged-out node read %v/%d routine=%v — stale confessions "+
				"must fade",
			ratio, concluded, routine,
		)
	}
	if set := rj.routineSet(); len(set) != 0 {
		t.Fatalf("routineSet kept the faded node: %v", set)
	}
}

func TestRejectsRingKeepsTheMostRecent(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)
	// Twenty-one rejects, one second apart — all inside the window,
	// so only the ring bound prunes: the ring keeps the most
	// recent rejectMaxSamples verdicts.
	for i := 0; i < rejectMaxSamples+5; i++ {
		clk.advance(time.Second)
		rj.reject("n_a")
	}
	ratio, concluded, routine := rj.reject("n_a")
	if !routine || concluded != rejectMaxSamples || ratio != 1 {
		t.Fatalf(
			"the ring read %v/%d routine=%v — want %d rejects at ratio 1",
			ratio, concluded, routine, rejectMaxSamples,
		)
	}
	// Sixteen serves flush the ring: every reject ages out of the
	// bound, and one fresh reject reads as a single verdict among
	// the receipts.
	for i := 0; i < rejectMaxSamples; i++ {
		clk.advance(time.Second)
		rj.served("n_a")
	}
	ratio, concluded, routine = rj.reject("n_a")
	if routine || ratio != 1.0/float64(rejectMaxSamples) ||
		concluded != rejectMaxSamples {
		t.Fatalf(
			"the flushed ring read %v/%d routine=%v — want the old rejects "+
				"gone, one fresh reject among %d verdicts",
			ratio, concluded, routine, rejectMaxSamples,
		)
	}
}

func TestRejectsPerNode(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	rj := newRejects(clk.Now)
	for i := 0; i < rejectMinSamples; i++ {
		clk.advance(time.Second)
		rj.reject("n_a")
	}
	if set := rj.routineSet(); !set["n_a"] || set["n_b"] {
		t.Fatalf("routineSet = %v — the ratio is per node", set)
	}
	// n_b's receipts are its own: a serve on n_b changes nothing
	// for n_a.
	clk.advance(time.Second)
	rj.served("n_b")
	if set := rj.routineSet(); !set["n_a"] {
		t.Fatalf("n_b's serve disturbed n_a's verdict: %v", set)
	}
}

func TestRejectsFreshVerdictSurvivesItsOwnFeed(t *testing.T) {
	// Every clock reading jumps a day. file takes one reading and
	// uses it to stamp the verdict and cut the prune: a second,
	// later reading would sit past the fresh verdict's stamp and
	// prune it away the instant it was filed. The verdict must
	// survive its own feed whatever the clock does between calls.
	tick := 0
	clock := func() time.Time {
		tick++
		return time.Unix(1000, 0).Add(time.Duration(tick) * 24 * time.Hour)
	}
	rj := newRejects(clock)
	ratio, concluded, routine := rj.reject("n_a")
	if concluded != 1 || routine || ratio != 0 {
		t.Fatalf(
			"the fresh verdict did not survive its own feed: %v/%d routine=%v",
			ratio, concluded, routine,
		)
	}
	// routineSet reads a day later on this clock: the single
	// verdict has aged out of the window, and nothing is judged
	// routine.
	if set := rj.routineSet(); len(set) != 0 {
		t.Fatalf("routineSet judged the fed node: %v", set)
	}
}
