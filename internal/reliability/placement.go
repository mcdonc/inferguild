package reliability

import "time"

// msPerDay is one day in the buckets' millisecond unit — the churn
// denominator's scale.
const msPerDay = float64(24 * time.Hour / time.Millisecond)

// ChurnTolerancePerDay is the churn the placement weight forgives
// (#269): advertisement state flips and session ends per advertised
// day before the churn discount starts biting. A node that ends its
// session once a night, or takes the GPU back a few times a day, is
// living a life, not flapping. #268's debounce keeps the flapping
// the router caused out of the count, so what remains in the window
// is the node's own doing. Beyond the tolerance the discount is
// linear: twice the tolerance weighs half, ten times weighs a
// tenth.
const ChurnTolerancePerDay = 4.0

// PlacementWeight is #269's weighing: one node's window totals as
// the weight interactive placement applies to the node's claimed
// capacity. The fresh pick orders candidates by the ad's bench for
// the model (#277); the weight discounts that claim, so a flappy
// node's advertised capacity counts at a discount and the
// interactive queue favors the node that keeps its promises. The
// daemon behaves identically either way — owner sovereignty is
// untouched — and the discount is a placement input, not a
// punishment the member sees as a rule.
//
// The weight is in [0,1] and is a product of three factors, one per
// observed behavior (#270's measure):
//
//   - Uptime while advertised: offered time over advertised time,
//     the overclaim itself. No advertised time reads 1 — there is
//     no denominator, and the board's side column prints the same
//     absence (#267).
//   - Intact work: the share of finished jobs the node's own
//     session ends did not cut. No work reads 1.
//   - Churn: advertisement flips and session ends per advertised
//     day, discounted beyond ChurnTolerancePerDay.
//
// A node with no evidence at all weighs 1: unproven is neutral,
// not untrustworthy — a new node earns traffic like any other. A
// flappy month fades with the window; no permanent marks.
func PlacementWeight(t Totals) float64 {
	// Uptime while advertised: the overclaim, measured.
	uptime := 1.0
	if t.AdvertisedMs > 0 {
		uptime = clamp01(float64(t.OfferedMs) / float64(t.AdvertisedMs))
	}
	// Intact work: the share of finished jobs the node's own
	// session ends did not cut.
	intact := 1.0
	if work := t.Completed + t.Interrupted; work > 0 {
		intact = clamp01(
			1 - float64(t.Interrupted)/float64(work),
		)
	}
	// Churn: transitions per advertised day, discounted beyond the
	// tolerance. A node up for less than a day is weighed on a day,
	// so a first hour of churn is measured, not extrapolated across
	// a month it never advertised.
	churn := 1.0
	advDays := float64(t.AdvertisedMs) / msPerDay
	if advDays < 1 {
		advDays = 1
	}
	if perDay := float64(t.Transitions) / advDays; perDay > ChurnTolerancePerDay {
		churn = ChurnTolerancePerDay / perDay
	}
	return uptime * intact * churn
}

// PlacementWeights returns the placement weight (#269) for every
// node with a bucket inside the window: PlacementWeight applied to
// each node's Snapshot totals. The relay's fresh-pick scan reads it
// once per pick; a node missing from the map weighs neutral at the
// relay's end. The read is the Snapshot's own — one lock, no store
// traffic — so a slow database never stalls a dispatch.
func (t *Tracker) PlacementWeights() map[string]float64 {
	snap := t.Snapshot()
	out := make(map[string]float64, len(snap))
	for id, tot := range snap {
		out[id] = PlacementWeight(tot)
	}
	return out
}

// clamp01 bounds a factor to [0,1]: the totals are non-negative by
// construction, and the bound keeps a defensive read (a corrupted
// bucket, a future feed with inverted semantics) from ever weighing
// above a promise-keeping node.
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
