package relay

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// --- #36: the plausibility verdict's arithmetic, on constructed
// --- meters — the integration pins live in plausibility_test.go.

// clockAt builds a meter whose clock returns t0 then advances d per
// read — the window's stamps are exactly controllable.
func clockAt(t0 time.Time, d time.Duration) *meter {
	m := newMeter(ApproxCounter{}, 0, func() time.Time {
		t := t0
		t0 = t0.Add(d)
		return t
	})
	return m
}

func delta(text string) *protocol.StreamDelta {
	return &protocol.StreamDelta{Job: "j", Text: text}
}

// TestSharpenedArithmetic pins the verdict's exact rule: the
// measured rate — delivered output tokens over the relay's own
// first-to-last window — voids only strictly above the ceiling.
func TestSharpenedArithmetic(t *testing.T) {
	// 8 deltas of 4 bytes, 100ms apart: 32 bytes → 8 tokens over
	// 700ms — 8/0.7 ≈ 11.43 tok/s.
	m := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	for i := 0; i < 8; i++ {
		m.saw(delta("abcd"))
		m.deliver(delta("abcd"))
	}
	b := &Billing{}
	cases := []struct {
		name    string
		ceiling float64
		want    bool
	}{
		{"above the ceiling voids", 11, true},
		{"exactly at the ceiling is inside", 11.428571428571429, false},
		{"far inside passes", 1e9, false},
	}
	for _, c := range cases {
		b.BandDefault = c.ceiling
		if got := b.sharpened("m-q4", m); got != c.want {
			t.Errorf("%s: sharpened = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestSharpenedNeedsAWindow pins the not-judged rules: one delta,
// no delivered output, or no band posts normally.
func TestSharpenedNeedsAWindow(t *testing.T) {
	b := &Billing{
		BandDefault: 1e-6,
	} // absurdly tight: only the rules can save these

	// One delta: no window, no verdict.
	one := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	one.saw(delta("abcd"))
	one.deliver(delta("abcd"))
	if b.sharpened("m-q4", one) {
		t.Error("a one-delta answer is not judged")
	}

	// Deltas but nothing delivered: no count, no verdict.
	staged := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	staged.saw(delta("abcd"))
	staged.stage(delta("abcd"))
	staged.saw(delta("abcd"))
	staged.stage(delta("abcd"))
	if b.sharpened("m-q4", staged) {
		t.Error("undelivered-only deltas have no count to judge")
	}

	// No band at all: unjudged.
	multi := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	multi.saw(delta("abcd"))
	multi.deliver(delta("abcd"))
	multi.saw(delta("abcd"))
	multi.deliver(delta("abcd"))
	nob := &Billing{}
	if nob.sharpened("m-q4", multi) {
		t.Error("no band means no verdict")
	}
}

// TestSharpenedBandPerModel pins the seam's precedence: an explicit
// per-model band wins over the default, and a 0 entry judges
// nothing.
func TestSharpenedBandPerModel(t *testing.T) {
	m := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	m.saw(delta("abcd"))
	m.deliver(delta("abcd"))
	m.saw(delta("abcd"))
	m.deliver(delta("abcd"))
	b := &Billing{
		BandDefault: 1e-6, // voids everything multi-delta
		Bands:       map[string]float64{"m-loose": 1e9, "m-off": 0},
	}
	if !b.sharpened("m-q4", m) {
		t.Error("the default band voids the unlisted model")
	}
	if b.sharpened("m-loose", m) {
		t.Error("the per-model loose band admits it")
	}
	if b.sharpened("m-off", m) {
		t.Error("a zero per-model band judges nothing")
	}
}

// TestMeterWindow pins the window's own rule: two stamps at the
// same instant are no window; two apart are.
func TestMeterWindow(t *testing.T) {
	same := clockAt(time.Unix(1000, 0), 0)
	same.saw(delta("abcd"))
	same.saw(delta("abcd"))
	if w, ok := same.window(); ok {
		t.Errorf("window = %v, want none — zero elapsed is not a rate", w)
	}
	apart := clockAt(time.Unix(1000, 0), 50*time.Millisecond)
	apart.saw(delta("abcd"))
	if _, ok := apart.window(); ok {
		t.Error("one delta is no window")
	}
	apart.saw(delta("abcd"))
	w, ok := apart.window()
	if !ok || w != 50*time.Millisecond {
		t.Errorf("window = %v (ok %v), want 50ms", w, ok)
	}
}
