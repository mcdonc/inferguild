package dial

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

func baseCapacity() *protocol.Capacity {
	return &protocol.Capacity{
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "cpu", Backend: "cpu"},
	}
}

// validateCapacity's refusals: a mode outside §3, and a NaN rate
// that fails the marshal before the frame reaches the wire.
func TestValidateCapacityFaults(t *testing.T) {
	c := baseCapacity()
	c.Engine.Mode = "detached"
	if err := validateCapacity(c); err == nil ||
		!strings.Contains(err.Error(), "engine.mode") {
		t.Fatalf("engine.mode: %v", err)
	}
	c = baseCapacity()
	c.Bench = map[string]float64{"m_tok_s": math.NaN()}
	if err := validateCapacity(c); err == nil ||
		!strings.Contains(err.Error(), "marshal") {
		t.Fatalf("marshal: %v", err)
	}
}

// A dialer with no credentials reports the unidentified placeholder.
func TestNodeIDUnidentified(t *testing.T) {
	d := New(Config{})
	if got := d.nodeID(); got != "(unidentified)" {
		t.Fatalf("nodeID = %q", got)
	}
}

// A misordered backoff pair (floor above the cap) reads as "no
// growth": every wait is the floor.
func TestBackoffMisorderedPair(t *testing.T) {
	d := New(Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	})
	if d.cfg.MaxBackoff != 100*time.Millisecond {
		t.Fatalf("MaxBackoff = %v, want the floor", d.cfg.MaxBackoff)
	}
}

// The backoff cap with a misordered pair that never went through
// New's normalization: the cap still wins.
func TestBackoffMisorderedDirect(t *testing.T) {
	d := &Dialer{cfg: Config{
		MinBackoff: 100 * time.Millisecond,
		MaxBackoff: 10 * time.Millisecond,
	}}
	if got := d.backoff(1); got != 10*time.Millisecond {
		t.Fatalf("backoff(1) = %v, want the cap", got)
	}
}

// fullJitter of a non-positive bound is zero, not a negative wait.
func TestFullJitterNonPositive(t *testing.T) {
	if got := fullJitter(-time.Second); got != 0 {
		t.Fatalf("fullJitter(-1s) = %v", got)
	}
}

// wait on an idle gate reports clean without blocking.
func TestJobGateWaitIdle(t *testing.T) {
	g := newJobGate()
	if !g.wait(time.Second) {
		t.Fatal("wait on an idle gate: false")
	}
}
