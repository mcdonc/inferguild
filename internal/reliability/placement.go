package reliability

import (
	"time"
)

// msPerDay is one day in the buckets' millisecond unit — the churn
// denominator's scale.
const msPerDay = float64(24 * time.Hour / time.Millisecond)

// msPerHour is one hour in the buckets' millisecond unit — the
// uptime evidence's scale.
const msPerHour = float64(time.Hour / time.Millisecond)

// ChurnTolerancePerDay is the churn the placement weight forgives
// (#269): advertisement state flips and session ends per advertised
// day before the churn discount starts biting. A node that ends its
// session once a night, or takes the GPU back a few times a day, is
// living a life, not flapping. #268's debounce holds a preempted
// node's re-advertise until the machine has been idle for the
// cooldown, so take-back cycling does not flood the count; what
// remains in the window is the node's own doing — the session ends
// and state flips its machine actually made. Beyond the tolerance
// the discount is linear: twice the tolerance weighs half, ten
// times weighs a tenth.
const ChurnTolerancePerDay = 4.0

// UptimeSmoothing is the advertised time — in hours — at which the
// uptime factor's overclaim deviation is halved (#269). A day of
// advertised history weighs the raw overclaim half as hard as the
// raw ratio says; a month of it weighs the ratio nearly whole. A
// half hour of paused advertising is evidence, not a verdict: the
// window accumulates, and the factor converges on the raw ratio as
// the evidence does.
const UptimeSmoothing = 24.0

// WorkSmoothing is the job count at which the intact factor's
// interruption deviation is halved (#269). One cut job out of one
// is an unlucky session end, not a verdict on a node — the feed's
// own taxonomy counts a drain that ran out of grace, a death
// mid-stream, and a reconnect's abandoned session alike — while
// four cut jobs out of four are a pattern. Same philosophy as the
// churn floor: a small sample is measured, not extrapolated across
// a month.
const WorkSmoothing = 4.0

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
//   - Uptime while advertised: the overclaim — offered time over
//     advertised time — shrunk toward neutral by the advertised
//     time that supports it. No advertised time reads 1: there is
//     no denominator, and the board's side column prints the same
//     absence (#267).
//   - Intact work: the share of finished jobs the node's own
//     session ends cut, shrunk toward neutral by the job count
//     that supports it. No work reads 1.
//   - Churn: advertisement flips and session ends per advertised
//     day, discounted beyond ChurnTolerancePerDay.
//
// The two ratios shrink by the same rule (shrink): at n = the
// smoothing constant the deviation is halved, and as the window
// accumulates the raw deviation weighs in. One session end that
// cuts a job informs two factors — the churn count and the intact
// share — because they ask different questions: how often the
// node's ad moved, and how much work the moves cut. The overlap is
// the measure's shape, not a double penalty: a node that ends
// sessions often without cutting work weighs on churn alone, and
// one that cuts little work weighs on intact alone.
//
// A node with no evidence at all weighs 1: unproven is neutral,
// not untrustworthy — a new node earns traffic like any other. A
// flappy month fades with the window; no permanent marks.
func PlacementWeight(t Totals) float64 {
	// Uptime while advertised: the overclaim, measured, shrunk by
	// the advertised time that supports it.
	uptime := 1.0
	if t.AdvertisedMs > 0 {
		overclaim := clamp01(
			1 - float64(t.OfferedMs)/float64(t.AdvertisedMs),
		)
		hours := float64(t.AdvertisedMs) / msPerHour
		uptime = 1 - shrink(overclaim, hours, UptimeSmoothing)
	}
	// Intact work: the share of finished jobs the node's own
	// session ends cut, shrunk by the job count that supports it.
	intact := 1.0
	if work := t.Completed + t.Interrupted; work > 0 {
		cut := clamp01(float64(t.Interrupted) / float64(work))
		intact = 1 - shrink(cut, float64(work), WorkSmoothing)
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

// shrink pulls a deviation d toward neutral by the sample size n
// that supports it: d × n/(n+k). At n = k the deviation is halved;
// as n grows the raw deviation weighs in; at n = 0 it does not
// weigh at all. The small-sample shape every ratio in the weight
// shares: evidence accumulates, and the verdict follows the
// evidence.
func shrink(d, n, k float64) float64 {
	return d * n / (n + k)
}

// PlacementWeights returns the published placement weights (#269):
// PlacementWeight applied to each node's window totals. Start
// publishes once after the window load, and Flush republishes at
// its cadence (FlushEvery, a minute by default), so the dispatch
// path reads the published map lock-free: a pick never scans the
// window under the tracker mutex, and the measure never waits on a
// pick. A node missing from the map weighs neutral at the relay's
// end. The weights lag the live measure by at most one flush —
// placement reads a slow signal, and a minute of staleness on a
// thirty-day window is nothing. Start has not run yet: the weights
// compute from the live window, the pre-caching shape. A tracker
// with no flush loop (FlushEvery zero or negative — the test shape)
// publishes at Start and at each hand-driven Flush; drive Flush to
// keep the weights current.
//
// The weights inherit whatever the window holds, noise included:
// the hub forwards a replaced session's stale frames, and the
// relay's successor-session race lets a late cleanup close the
// successor's era and bank the dead session's churn. A reconnect's
// noise therefore rides into the window until the window fades it.
// The fix would be a session-generation guard on the feed
// pipeline (#270's plumbing); no such guard exists yet. This read
// records the hazard — it does not claim the fix.
func (t *Tracker) PlacementWeights() map[string]float64 {
	if p := t.weights.Load(); p != nil {
		return *p
	}
	return t.computeWeights()
}

// publishWeights recomputes the published weights from the current
// window and stores them. Start calls it once after the load, so
// the map exists before the first dispatch; the flush loop refreshes
// it through Flush's own in-memory phase, which stores the same map
// directly.
func (t *Tracker) publishWeights() {
	weights := weightsFrom(t.windowTotals())
	t.weights.Store(&weights)
}

// computeWeights builds the weight map from the live window without
// publishing — the pre-caching shape, for a tracker that has not
// published yet.
func (t *Tracker) computeWeights() map[string]float64 {
	return weightsFrom(t.windowTotals())
}

// windowTotals snapshots the window's per-node totals under the
// tracker mutex — the totals scan, kept off the formula's path.
func (t *Tracker) windowTotals() map[string]Totals {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.totalsLocked()
}

// weightsFrom builds the weight map from per-node totals: the
// formula, outside any lock.
func weightsFrom(totals map[string]Totals) map[string]float64 {
	weights := make(map[string]float64, len(totals))
	for id, tot := range totals {
		weights[id] = PlacementWeight(tot)
	}
	return weights
}

// clamp01 bounds a factor or deviation to [0,1]: the totals are
// non-negative by construction, and the bound keeps a defensive
// read (a corrupted bucket, a future feed with inverted semantics)
// from ever weighing above a promise-keeping node.
func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}
