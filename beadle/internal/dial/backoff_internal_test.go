package dial

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// TestBackoffSchedule pins the schedule itself: Min doubled per
// consecutive failure, capped at Max.
func TestBackoffSchedule(t *testing.T) {
	d := New(Config{MinBackoff: 10 * time.Millisecond, MaxBackoff: 40 * time.Millisecond})
	want := []time.Duration{10, 20, 40, 40, 40, 40, 40}
	for i, w := range want {
		if got := d.backoff(i + 1); got != w*time.Millisecond {
			t.Errorf("backoff(%d) = %v, want %v", i+1, got, w*time.Millisecond)
		}
	}
	// Zero and negative counts clamp to the first step.
	if got := d.backoff(0); got != 10*time.Millisecond {
		t.Errorf("backoff(0) = %v, want 10ms", got)
	}

	def := New(Config{})
	for i, w := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		if got := def.backoff(i + 1); got != w*time.Second {
			t.Errorf("default backoff(%d) = %v, want %v", i+1, got, w*time.Second)
		}
	}
}

// TestFullJitterBounds pins the default jitter draw: within [0, b)
// and actually spread across the range.
func TestFullJitterBounds(t *testing.T) {
	const b = 10 * time.Millisecond
	low, high := false, false
	for i := 0; i < 1000; i++ {
		j := fullJitter(b)
		if j < 0 || j >= b {
			t.Fatalf("jitter draw %v outside [0, %v)", j, b)
		}
		if j < b/2 {
			low = true
		} else {
			high = true
		}
	}
	if !low || !high {
		t.Error("jitter never drew from both halves of the range")
	}
}

// TestStubCapacity pins the phase-0 advertisement's honesty directly:
// the registry test pins it through the wire; this pins the default
// itself, so a careless edit to the stub fails here with a pointed
// message instead of there with a registry diff.
func TestStubCapacity(t *testing.T) {
	c := stubCapacity()
	if c.State != protocol.NodeStateActive {
		t.Errorf("stub state = %q, want active", c.State)
	}
	if c.GPU.Backend != "cpu" || c.GPU.Name != "unprobed" {
		t.Errorf("stub GPU = %+v, want unprobed/cpu", c.GPU)
	}
	if len(c.Models) != 0 || len(c.Bench) != 0 || c.Queue.Depth != 0 {
		t.Errorf("stub advertises work it cannot do: models=%d bench=%d queue=%d",
			len(c.Models), len(c.Bench), c.Queue.Depth)
	}
	if len(c.Tiers) != 1 || c.Tiers[0] != "open" {
		t.Errorf("stub tiers = %v, want [open] (phase 0)", c.Tiers)
	}
}
