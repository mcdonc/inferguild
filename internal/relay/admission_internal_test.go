package relay

import (
	"testing"
	"time"
)

// clockSeq builds a meter clock that reads t0 first, then t0 plus
// the cumulative sum of steps — call n reads t0 + steps[0..n-1].
// Decode measurements need a long first gap (a prefill) and a
// short steady cadence after, which one fixed step cannot spell.
func clockSeq(t0 time.Time, steps ...time.Duration) func() time.Time {
	i := 0
	return func() time.Time {
		t := t0
		for j := 0; j < i && j < len(steps); j++ {
			t = t.Add(steps[j])
		}
		i++
		return t
	}
}

// TestDecodeRateExcludesTheFirstDelta pins #62's numerator: the
// decode measurement counts arrived output tokens after the first
// delta, over the first-to-last window. Nine deltas of four
// bytes 100ms apart: nine arrived tokens, one of them the first
// delta's — eight decode tokens over 800ms.
func TestDecodeRateExcludesTheFirstDelta(t *testing.T) {
	m := newMeter(ApproxCounter{}, 0, clockSeq(time.Unix(1000, 0),
		100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond,
		100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond,
		100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond))
	for i := 0; i < 9; i++ {
		d := delta("abcd")
		m.saw(d)
		m.deliver(d)
	}
	toks, w, ok := m.decode()
	if !ok {
		t.Fatal("a nine-delta answer has a decode measurement")
	}
	if toks != 8 {
		t.Fatalf(
			"decode tokens = %d, want 8 — the first delta's token is not decode",
			toks,
		)
	}
	if w != 800*time.Millisecond {
		t.Fatalf("window = %v, want 800ms", w)
	}
}

// TestDecodePrefillDoesNotMoveTheRate pins the big-prompt rule: the
// window starts at the first delta's arrival, so however long the
// prefill ran — the clock's head start before it — the measured
// decode rate is the same stream's.
func TestDecodePrefillDoesNotMoveTheRate(t *testing.T) {
	steps := []time.Duration{
		100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond,
		100 * time.Millisecond, 100 * time.Millisecond, 100 * time.Millisecond,
	}
	stream := func(prefill time.Duration) *meter {
		m := newMeter(
			ApproxCounter{},
			0,
			clockSeq(time.Unix(1000, 0).Add(prefill), steps...),
		)
		for i := 0; i <= len(steps); i++ {
			d := delta("abcd")
			m.saw(d)
			m.deliver(d)
		}
		return m
	}
	fast, slow := stream(0), stream(2*time.Minute)
	toks1, w1, ok1 := fast.decode()
	toks2, w2, ok2 := slow.decode()
	if !ok1 || !ok2 {
		t.Fatalf("ok = %v/%v, want both measured", ok1, ok2)
	}
	if toks1 != toks2 || w1 != w2 {
		t.Fatalf("the prefill moved the measurement: %d/%v vs %d/%v",
			toks1, w1, toks2, w2)
	}
}

// TestDecodeNoMeasurement pins the not-measured rules: one delta,
// a reply that fit entirely in the first delta, or nothing
// delivered is no measurement — too short to judge is not judged.
func TestDecodeNoMeasurement(t *testing.T) {
	// One delta: no window.
	one := newMeter(
		ApproxCounter{},
		0,
		clockSeq(time.Unix(1000, 0), 100*time.Millisecond),
	)
	d := delta("abcd")
	one.saw(d)
	one.deliver(d)
	if _, _, ok := one.decode(); ok {
		t.Error("a one-delta answer is not measured")
	}

	// The whole reply in the first delta (a buffering node's
	// shape): zero tokens after the first, nothing to measure.
	buffered := newMeter(ApproxCounter{}, 0, clockSeq(time.Unix(1000, 0),
		100*time.Millisecond, 100*time.Millisecond))
	buffered.saw(delta("the whole reply"))
	buffered.deliver(delta("the whole reply"))
	empty := delta("")
	buffered.saw(empty)
	buffered.deliver(empty)
	if _, _, ok := buffered.decode(); ok {
		t.Error("a reply with nothing after the first delta is not measured")
	}

	// Never delivered (staged, never committed — a buffered answer
	// that times out or fails its body write): the node's production
	// timeline exists whether or not the client stayed, and the
	// always-times-out node is exactly who this gate must measure.
	// Arrived 8 bytes, first 4: one decode token over 100ms.
	undelivered := newMeter(ApproxCounter{}, 0, clockSeq(time.Unix(1000, 0),
		100*time.Millisecond, 100*time.Millisecond))
	undelivered.saw(delta("abcd"))
	undelivered.stage(delta("abcd"))
	undelivered.saw(delta("abcd"))
	undelivered.stage(delta("abcd"))
	toks, w, ok := undelivered.decode()
	if !ok || toks != 1 || w != 100*time.Millisecond {
		t.Errorf(
			"never-delivered output measured %d/%v (ok %v), want 1 token/100ms — "+
				"production, not delivery, is the node's speed",
			toks,
			w,
			ok,
		)
	}

	// A stalled client: only the first delta delivered, the rest
	// queued behind it. The arrived bytes still measure the node —
	// the window may not extend over time the numerator forgot.
	queued := newMeter(ApproxCounter{}, 0, clockSeq(time.Unix(1000, 0),
		100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond))
	queued.saw(delta("abcd"))
	queued.deliver(delta("abcd"))
	queued.saw(delta("abcd"))
	queued.saw(delta("abcd"))
	toks, w, ok = queued.decode()
	if !ok || toks != 2 || w != 200*time.Millisecond {
		t.Errorf(
			"queued-behind-a-slow-client measured %d/%v (ok %v), want 2 tokens/200ms",
			toks,
			w,
			ok,
		)
	}
}

// --- #62: the admission tracker's discipline — hysteresis, cold
// --- start, recovery, per-model floors — on a controlled clock.

// admitClock is a tracker clock the test advances by hand.
type admitClock struct{ t time.Time }

func (c *admitClock) Now() time.Time          { return c.t }
func (c *admitClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// slow measures a 2 tok/s sample (16 tokens over 8 seconds): far
// below every floor the tests use.
const slowToks = int64(16)
const slowSecs = 8.0

func TestAdmissionColdStartIsNeverGated(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	// An absurd floor stands in for a broken table: whatever the
	// floor says, a node with no samples is not judged.
	if _, n, _, slow := a.gated("n_a", "m-q4", 1e9); slow || n != 0 {
		t.Fatalf(
			"a cold node gated (%v, %d samples) — the first job after idle must be "+
				"allowed to measure",
			slow,
			n,
		)
	}
}

func TestAdmissionHysteresisNeedsSamples(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)

	// Two slow samples: the tokens already clear the token floor,
	// but two samples judge nothing — the sample floor holds.
	a.record("n_a", "m-q4", slowToks, slowSecs)
	clk.advance(time.Second)
	a.record("n_a", "m-q4", slowToks, slowSecs)
	clk.advance(time.Second)
	if _, n, _, slow := a.gated("n_a", "m-q4", 10); slow {
		t.Fatalf(
			"two samples gated — the hysteresis floor is %d",
			decodeMinSamples,
		)
	} else if n != 2 {
		t.Fatalf("samples = %d, want 2", n)
	}

	// The third slow sample clears both floors: the gate fires.
	a.record("n_a", "m-q4", slowToks, slowSecs)
	rate, n, toks, slow := a.gated("n_a", "m-q4", 10)
	if !slow {
		t.Fatal("a consistently slow node was not gated")
	}
	if n != decodeMinSamples || toks < decodeMinTokens || rate <= 0 {
		t.Fatalf("verdict shape: rate %v, %d samples, %d tokens", rate, n, toks)
	}
}

func TestAdmissionHysteresisNeedsTokens(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)

	// Three tiny slow samples clear the sample floor but carry 12
	// tokens, under the token floor: tiny replies must not read as
	// a broken node.
	for i := 0; i < 3; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", 4, slowSecs)
	}
	if _, n, toks, slow := a.gated("n_a", "m-q4", 10); slow {
		t.Fatalf(
			"%d samples carrying %d tokens gated — the token floor is %d",
			n,
			toks,
			decodeMinTokens,
		)
	}

	// Enough tiny samples eventually carry enough tokens (the ring
	// caps at 8, so 8×4 is the earliest the gate can fire): the
	// consistent slowness is measured, and the gate answers.
	for i := 0; i < decodeMaxSamples-3; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", 4, slowSecs)
	}
	rate, n, toks, slow := a.gated("n_a", "m-q4", 10)
	if !slow {
		t.Fatal("a consistently slow node was not gated")
	}
	if n != decodeMaxSamples || toks < decodeMinTokens || rate <= 0 {
		t.Fatalf("verdict shape: rate %v, %d samples, %d tokens", rate, n, toks)
	}
}

func TestAdmissionHealthyNodeIsNeverGated(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	for i := 0; i < decodeMaxSamples+2; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", 240, 8) // 30 tok/s, floor 10
	}
	if _, n, _, slow := a.gated("n_a", "m-q4", 10); slow ||
		n != decodeMaxSamples {
		t.Fatalf(
			"a healthy node gated (%v) or the ring miscounted (%d samples, want %d)",
			slow,
			n,
			decodeMaxSamples,
		)
	}
}

func TestAdmissionExactlyAtFloorIsInside(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	for i := 0; i < decodeMinSamples; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", 80, 8) // 10 tok/s, floor 10
	}
	if _, _, _, slow := a.gated("n_a", "m-q4", 10); slow {
		t.Fatal(
			"a rate exactly at the floor gated — at the floor is inside it, #36's " +
				"own rule",
		)
	}
}

func TestAdmissionRecoversWhenSamplesAgeOut(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	for i := 0; i < decodeMinSamples; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", slowToks, slowSecs)
	}
	if _, _, _, slow := a.gated("n_a", "m-q4", 10); !slow {
		t.Fatal("the slow node was not gated before the window passed")
	}
	// The gate kept the node idle, the window passed: nothing is
	// recent, so nothing is judged — the node may measure again.
	clk.advance(decodeWindow + time.Minute)
	if _, n, _, slow := a.gated("n_a", "m-q4", 10); slow || n != 0 {
		t.Fatalf(
			"a gated-then-idle node stayed gated (%v, %d samples) — stale samples "+
				"must age out",
			slow,
			n,
		)
	}
}

func TestAdmissionPerNodeAndModel(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	for i := 0; i < decodeMinSamples; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-big", slowToks, slowSecs)
	}
	if _, _, _, slow := a.gated("n_a", "m-big", 10); !slow {
		t.Fatal("the measured cell did not gate")
	}
	// The same node, another model; another node, the same model:
	// both unjudged — the floor is per model, the samples per cell.
	if _, _, _, slow := a.gated("n_a", "m-small", 10); slow {
		t.Fatal("n_a's m-big samples gated n_a's m-small")
	}
	if _, _, _, slow := a.gated("n_b", "m-big", 10); slow {
		t.Fatal("n_a's samples gated n_b")
	}
}

func TestAdmissionZeroFloorJudgesNothing(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)
	for i := 0; i < decodeMinSamples+1; i++ {
		clk.advance(time.Second)
		a.record("n_a", "m-q4", slowToks, slowSecs)
	}
	if _, _, _, slow := a.gated("n_a", "m-q4", 0); slow {
		t.Fatal("a zero floor gated — the defensive zero judges nothing")
	}
	if _, _, _, slow := a.gated("n_a", "m-q4", -1); slow {
		t.Fatal("a negative floor gated")
	}
}
