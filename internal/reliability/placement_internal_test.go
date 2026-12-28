package reliability

import (
	"math"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

func nearly(got, want float64) bool {
	return math.Abs(got-want) < 1e-9
}

func TestPlacementWeightNeutral(t *testing.T) {
	if w := PlacementWeight(Totals{Node: "n1"}); w != 1 {
		t.Fatalf("weight of a node with no history = %v, want 1", w)
	}
}

func TestPlacementWeightUptime(t *testing.T) {
	hour := int64(time.Hour / time.Millisecond)

	if w := PlacementWeight(Totals{
		AdvertisedMs: 24 * hour,
	}); !nearly(w, 0.5) {
		t.Fatalf("weight at one day of overclaim = %v, want 0.5", w)
	}

	if w := PlacementWeight(Totals{
		AdvertisedMs: 720 * hour, OfferedMs: 360 * hour,
	}); !nearly(w, 1-0.5*720/744) {
		t.Fatalf("weight at a month of half-uptime = %v, want %v",
			w, 1-0.5*720/744)
	}

	if w := PlacementWeight(Totals{
		AdvertisedMs: hour / 2,
	}); w < 0.95 {
		t.Fatalf("weight after half an hour of overclaim = %v, want near 1", w)
	}
}

// TestPlacementWeightInterruptions pins the intact factor and the
// small-sample shape the review asked for: one cut job out of one
// is an unlucky session end, not a bench block — the weight stays
// high — while four cut jobs out of four halve it, and a month of
// the same ratio converges on the raw share.
func TestPlacementWeightInterruptions(t *testing.T) {

	if w := PlacementWeight(Totals{Interrupted: 1}); !nearly(w, 0.8) {
		t.Fatalf("weight of one cut job = %v, want 0.8 — one unlucky "+
			"session end is not a verdict", w)
	}

	if w := PlacementWeight(Totals{Interrupted: 4}); !nearly(w, 0.5) {
		t.Fatalf("weight of four cut jobs = %v, want 0.5", w)
	}

	if w := PlacementWeight(Totals{
		Completed: 10, Interrupted: 10,
	}); !nearly(w, 1-0.5*20/24) {
		t.Fatalf("weight of a 10/10 split = %v, want %v", w, 1-0.5*20/24)
	}

	if w := PlacementWeight(Totals{
		Completed: 10000, Interrupted: 10000,
	}); w > 0.51 {
		t.Fatalf("weight at a month of the same ratio = %v, "+
			"want near 0.5", w)
	}
}

func TestPlacementWeightChurnTolerance(t *testing.T) {
	day := int64(msPerDay)
	if w := PlacementWeight(Totals{
		AdvertisedMs: day, OfferedMs: day, Transitions: ChurnTolerancePerDay,
	}); !nearly(w, 1) {
		t.Fatalf("weight at the tolerance = %v, want 1", w)
	}
	if w := PlacementWeight(Totals{
		AdvertisedMs: day, OfferedMs: day, Transitions: 2 * ChurnTolerancePerDay,
	}); !nearly(w, 0.5) {
		t.Fatalf("weight at twice the tolerance = %v, want 0.5", w)
	}
}

func TestPlacementWeightChurnFloor(t *testing.T) {
	if w := PlacementWeight(Totals{
		AdvertisedMs: 3600_000, OfferedMs: 3600_000, Transitions: 2,
	}); !nearly(w, 1) {
		t.Fatalf("weight = %v, want 1 — two flips in a first hour "+
			"are within the tolerance", w)
	}
	if w := PlacementWeight(Totals{
		AdvertisedMs: 3600_000, OfferedMs: 3600_000, Transitions: 40,
	}); !nearly(w, ChurnTolerancePerDay/40) {
		t.Fatalf("weight = %v, want %v — forty flips in a first hour",
			w, ChurnTolerancePerDay/40)
	}
}

func TestPlacementWeightFactorsMultiply(t *testing.T) {
	hour := int64(time.Hour / time.Millisecond)
	w := PlacementWeight(Totals{
		AdvertisedMs: 24 * hour,
		Interrupted:  4,
	})
	if !nearly(w, 0.25) {
		t.Fatalf("weight = %v, want 0.25", w)
	}
}

func TestPlacementWeightsBeforeStart(t *testing.T) {
	clock := &fakeClock{t: base()}
	tr := New(Config{Now: clock.Now, FlushEvery: -1})
	defer tr.Close()

	tr.Advertised("n1", protocol.NodeStateActive)
	clock.Advance(24 * time.Hour)
	tr.Disconnected("n1")

	w := tr.PlacementWeights()
	if len(w) != 1 || !nearly(w["n1"], 1) {
		t.Fatalf("weights before Start = %v, want n1 at 1", w)
	}
}

func TestPlacementWeightsReadsTheWindow(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	tr.Advertised("n1", protocol.NodeStateActive)
	clock.Advance(24 * time.Hour)
	tr.Disconnected("n1")

	tr.Advertised("n2", protocol.NodeStateActive)
	for i := 0; i < 12; i++ {
		clock.Advance(time.Hour)
		tr.Advertised("n2", protocol.NodeStatePaused)
		clock.Advance(time.Hour)
		tr.Advertised("n2", protocol.NodeStateActive)
	}

	tr.Flush()

	w := tr.PlacementWeights()
	if len(w) != 2 {
		t.Fatalf("weights = %v, want two nodes", w)
	}
	if !nearly(w["n1"], 1) {
		t.Errorf("faithful node weighs %v, want 1", w["n1"])
	}

	if want := 0.75 * (ChurnTolerancePerDay / 24); !nearly(w["n2"], want) {
		t.Errorf("flapping node weighs %v, want %v", w["n2"], want)
	}
	if !(w["n2"] < w["n1"]) {
		t.Errorf("the flapping node is not discounted below the faithful one")
	}
}

func TestClamp01(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{
		{-0.5, 0}, {1.5, 1}, {0.25, 0.25},
	} {
		if got := clamp01(tc.in); got != tc.want {
			t.Errorf("clamp01(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
