package relay

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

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

func TestSharpenedArithmetic(t *testing.T) {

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
		{"above the ceiling flags", 11, true},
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

func TestSharpenedNeedsAWindow(t *testing.T) {
	b := &Billing{
		BandDefault: 1e-6,
	}

	one := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	one.saw(delta("abcd"))
	one.deliver(delta("abcd"))
	if b.sharpened("m-q4", one) {
		t.Error("a one-delta answer is not judged")
	}

	staged := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	staged.saw(delta("abcd"))
	staged.stage(delta("abcd"))
	staged.saw(delta("abcd"))
	staged.stage(delta("abcd"))
	if b.sharpened("m-q4", staged) {
		t.Error("undelivered-only deltas have no count to judge")
	}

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

func TestSharpenedBandPerModel(t *testing.T) {
	m := clockAt(time.Unix(1000, 0), 100*time.Millisecond)
	m.saw(delta("abcd"))
	m.deliver(delta("abcd"))
	m.saw(delta("abcd"))
	m.deliver(delta("abcd"))
	b := &Billing{
		BandDefault: 1e-6,
		Bands:       map[string]float64{"m-loose": 1e9, "m-off": 0},
	}
	if !b.sharpened("m-q4", m) {
		t.Error("the default band flags the unlisted model")
	}
	if b.sharpened("m-loose", m) {
		t.Error("the per-model loose band admits it")
	}
	if b.sharpened("m-off", m) {
		t.Error("a zero per-model band judges nothing")
	}
}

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
