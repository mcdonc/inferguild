package reliability

import (
	"math"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// nearly reports whether got and want agree within the formula's
// float tolerance — the factors are divisions of millisecond
// totals, so a one-ulp difference is not a finding.
func nearly(got, want float64) bool {
	return math.Abs(got-want) < 1e-9
}

// TestPlacementWeightNeutral pins the unproven shape: a node with
// no buckets in the window has no evidence either way, and weighs
// neutral — unproven is not untrustworthy, and a new node earns
// traffic like any other.
func TestPlacementWeightNeutral(t *testing.T) {
	if w := PlacementWeight(Totals{Node: "n1"}); w != 1 {
		t.Fatalf("weight of a node with no history = %v, want 1", w)
	}
}

// TestPlacementWeightUptime pins the overclaim factor: of the
// advertised time, the fraction really on offer. Half offered
// weighs half.
func TestPlacementWeightUptime(t *testing.T) {
	w := PlacementWeight(Totals{
		AdvertisedMs: 2 * 3600_000,
		OfferedMs:    3600_000,
	})
	if !nearly(w, 0.5) {
		t.Fatalf("weight = %v, want 0.5 — half the ad was an overclaim", w)
	}
}

// TestPlacementWeightInterruptions pins the intact-work factor:
// the share of finished jobs the node's own session ends cut.
// Half the work cut weighs half.
func TestPlacementWeightInterruptions(t *testing.T) {
	w := PlacementWeight(Totals{
		Completed:   10,
		Interrupted: 10,
	})
	if !nearly(w, 0.5) {
		t.Fatalf("weight = %v, want 0.5 — half the work was cut", w)
	}
}

// TestPlacementWeightChurnTolerance pins the churn factor's shape:
// transitions up to the daily tolerance weigh full; beyond it the
// discount is linear. Eight per day is twice the tolerance, and
// weighs half.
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

// TestPlacementWeightChurnFloor pins the small-sample shape: a node
// up for less than a day is weighed on a day, so a first hour of
// churn cannot read as a month of it. Two flips inside the first
// hour stay within the tolerance; forty weigh a fifth.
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

// TestPlacementWeightFactorsMultiply pins the product: the factors
// stack. Half the ad offered, half the work cut, churn within the
// tolerance: half of half.
func TestPlacementWeightFactorsMultiply(t *testing.T) {
	w := PlacementWeight(Totals{
		AdvertisedMs: 7200_000, OfferedMs: 3600_000,
		Completed: 10, Interrupted: 10,
	})
	if !nearly(w, 0.25) {
		t.Fatalf("weight = %v, want 0.25", w)
	}
}

// TestPlacementWeightsReadsTheWindow drives the tracker through
// the feeds and reads the weights back: a node that advertises
// faithfully all day weighs 1; a node flapping its state every
// hour, half the day paused, weighs far less.
func TestPlacementWeightsReadsTheWindow(t *testing.T) {
	tr, clock := newTestTracker(t, nil)
	defer tr.Close()

	// n1: active for a full day, then one session end — the
	// nightly shape. One transition a day, all offered.
	tr.Advertised("n1", protocol.NodeStateActive)
	clock.Advance(24 * time.Hour)
	tr.Disconnected("n1")

	// n2: up for a day, flipping its ad every hour — 24 flips in
	// 24 advertised hours, and half the time paused, so only half
	// the ad was really on offer.
	tr.Advertised("n2", protocol.NodeStateActive)
	for i := 0; i < 12; i++ {
		clock.Advance(time.Hour)
		tr.Advertised("n2", protocol.NodeStatePaused)
		clock.Advance(time.Hour)
		tr.Advertised("n2", protocol.NodeStateActive)
	}

	w := tr.PlacementWeights()
	if len(w) != 2 {
		t.Fatalf("weights = %v, want two nodes", w)
	}
	if !nearly(w["n1"], 1) {
		t.Errorf("faithful node weighs %v, want 1", w["n1"])
	}
	// uptime 0.5 × churn 4/24 = 1/12.
	if want := 0.5 * (ChurnTolerancePerDay / 24); !nearly(w["n2"], want) {
		t.Errorf("flapping node weighs %v, want %v", w["n2"], want)
	}
	if !(w["n2"] < w["n1"]) {
		t.Errorf("the flapping node is not discounted below the faithful one")
	}
}
