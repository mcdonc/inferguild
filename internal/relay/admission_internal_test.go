package relay

import (
	"testing"
	"time"
)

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

func TestDecodeNoMeasurement(t *testing.T) {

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

type admitClock struct{ t time.Time }

func (c *admitClock) Now() time.Time          { return c.t }
func (c *admitClock) advance(d time.Duration) { c.t = c.t.Add(d) }

const slowToks = int64(16)
const slowSecs = 8.0

func TestAdmissionColdStartIsNeverGated(t *testing.T) {
	clk := &admitClock{t: time.Unix(1000, 0)}
	a := newAdmission(clk.Now)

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
		a.record("n_a", "m-q4", 240, 8)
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
		a.record("n_a", "m-q4", 80, 8)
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
