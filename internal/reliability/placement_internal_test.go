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

// TestPlacementWeightUptime pins the overclaim factor and its
// shrinkage: at a day of advertised history (the smoothing
// constant) the raw deviation is halved, and a month of history
// weighs the raw ratio nearly whole. A half hour of paused
// advertising barely discounts — evidence, not a verdict.
func TestPlacementWeightUptime(t *testing.T) {
	hour := int64(time.Hour / time.Millisecond)
	// One day advertised, none offered: deviation 1, n = k, so the
	// factor is halved.
	if w := PlacementWeight(Totals{
		AdvertisedMs: 24 * hour,
	}); !nearly(w, 0.5) {
		t.Fatalf("weight at one day of overclaim = %v, want 0.5", w)
	}
	// A month advertised, half offered: deviation 0.5, n = 720,
	// k = 24, so the factor is 1 - 0.5 × 720/744 ≈ 0.516.
	if w := PlacementWeight(Totals{
		AdvertisedMs: 720 * hour, OfferedMs: 360 * hour,
	}); !nearly(w, 1-0.5*720/744) {
		t.Fatalf("weight at a month of half-uptime = %v, want %v",
			w, 1-0.5*720/744)
	}
	// Half an hour advertised, none offered: the deviation shrinks
	// to almost nothing — a first half hour is not a verdict.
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
	// One cut job, nothing else: deviation 1, n = 1, k = 4, so the
	// deviation shrinks to a fifth and the weight stays 0.8.
	if w := PlacementWeight(Totals{Interrupted: 1}); !nearly(w, 0.8) {
		t.Fatalf("weight of one cut job = %v, want 0.8 — one unlucky "+
			"session end is not a verdict", w)
	}
	// Four cut jobs out of four: n = k, the deviation is halved.
	if w := PlacementWeight(Totals{Interrupted: 4}); !nearly(w, 0.5) {
		t.Fatalf("weight of four cut jobs = %v, want 0.5", w)
	}
	// Ten completed, ten interrupted: deviation 0.5, n = 20,
	// k = 4, so the factor is 1 - 0.5 × 20/24.
	if w := PlacementWeight(Totals{
		Completed: 10, Interrupted: 10,
	}); !nearly(w, 1-0.5*20/24) {
		t.Fatalf("weight of a 10/10 split = %v, want %v", w, 1-0.5*20/24)
	}
	// A month of the same 10/10 ratio: n = 20000, the deviation
	// weighs nearly raw.
	if w := PlacementWeight(Totals{
		Completed: 10000, Interrupted: 10000,
	}); w > 0.51 {
		t.Fatalf("weight at a month of the same ratio = %v, "+
			"want near 0.5", w)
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
// stack. A day of pure overclaim weighs half; four cut jobs weigh
// half; together a quarter.
func TestPlacementWeightFactorsMultiply(t *testing.T) {
	hour := int64(time.Hour / time.Millisecond)
	w := PlacementWeight(Totals{
		AdvertisedMs: 24 * hour, // offered: none
		Interrupted:  4,         // completed: none
	})
	if !nearly(w, 0.25) {
		t.Fatalf("weight = %v, want 0.25", w)
	}
}

// TestPlacementWeightsBeforeStart pins the pre-caching shape: a
// tracker that has not run Start has nothing published, and the
// read computes from the live window instead of returning an empty
// map.
func TestPlacementWeightsBeforeStart(t *testing.T) {
	clock := &fakeClock{t: base()}
	tr := New(Config{Now: clock.Now, FlushEvery: -1}) // no Start
	defer tr.Close()

	tr.Advertised("n1", protocol.NodeStateActive)
	clock.Advance(24 * time.Hour)
	tr.Disconnected("n1")

	w := tr.PlacementWeights()
	if len(w) != 1 || !nearly(w["n1"], 1) {
		t.Fatalf("weights before Start = %v, want n1 at 1", w)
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

	// The flush loop would publish on its cadence; the hand-driven
	// test drives it by hand, and the read takes the publication.
	tr.Flush()

	w := tr.PlacementWeights()
	if len(w) != 2 {
		t.Fatalf("weights = %v, want two nodes", w)
	}
	if !nearly(w["n1"], 1) {
		t.Errorf("faithful node weighs %v, want 1", w["n1"])
	}
	// uptime: deviation 0.5 shrunk by n = 24, k = 24 → 0.75.
	// churn: 24 per day against the tolerance of 4 → 4/24 = 1/6.
	// 0.75 × 1/6 = 1/8.
	if want := 0.75 * (ChurnTolerancePerDay / 24); !nearly(w["n2"], want) {
		t.Errorf("flapping node weighs %v, want %v", w["n2"], want)
	}
	if !(w["n2"] < w["n1"]) {
		t.Errorf("the flapping node is not discounted below the faithful one")
	}
}
