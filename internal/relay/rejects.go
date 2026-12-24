package relay

import (
	"sync"
	"time"
)

// The reject deprioritizer (#276): job.reject is the node's own
// confession that its capacity ad raced its own capacity — the ad
// invited the job, then the node refused it. §5: "A node that
// routinely rejects is deprioritized — routing policy, not
// protocol." The protocol half shipped (the reject reroutes the
// job); this is the routing half: a rolling reject ratio per node,
// fed by the JobReject frames the relay already sees, weighed into
// the fresh-pick scan's candidate order.
//
// Distinct from #270's commitment tracker, which measures broken
// promises — capacity advertised that was not offered, jobs the
// node's session end cut. This measures the node volunteering that
// it overstated: job.reject is the honest confession the ad raced
// its own capacity, the cheapest signal in the system, and the
// router used to ignore it — a reject rerouted the request once,
// and the rejecting node kept its place at the front of the scan,
// so the next request raced it again.
//
// The measure, per node, over a rolling window:
//
//   - Concluded jobs: the jobs the node ended with a verdict —
//     job.reject (the confession) or stream.done (the receipt).
//     Jobs that died another way — a timeout, a client gone, a
//     relay-side kill — are neither here: #270's interruptions
//     measure those, and a confession stays a confession.
//   - The reject ratio: the share of the concluded jobs that were
//     rejects.
//
// The ratio orders, it never excludes (§5's deprioritize): a node
// whose concluded jobs reject at half or more, with enough of them
// to judge, sinks behind the steady ones in the fresh-pick scan —
// the bench still orders within each group — and never leaves the
// registry. The signal fades on the window, the reliability
// measure's own posture: a node that fixed its parallel or
// finished loading serves its way back, and a node left idle ages
// its confessions out and returns unjudged.
//
// Hysteresis before deprioritizing, the admission gate's own
// posture (#62): fewer concluded jobs than the floor, whatever the
// ratio, is not a verdict — a cold node that races its first job
// is not a routine rejecter yet.
//
// Constants, not config — the same posture as the admission
// gate's. The window is short on purpose: a reject burst is
// minutes-shaped (an engine still loading, a parallel miscount),
// and recovery should be minutes-shaped too.
const (
	// rejectWindow is how far back a concluded job stays recent.
	// Past it a verdict stops counting — and a node with nothing
	// recent is never judged.
	rejectWindow = 10 * time.Minute

	// rejectMaxSamples caps one node's ring: the most recent
	// concluded jobs win, and the tracker's state stays bounded.
	rejectMaxSamples = 16

	// rejectMinSamples is the hysteresis floor: fewer concluded
	// jobs than this, whatever the ratio, is not a verdict.
	rejectMinSamples = 3

	// rejectRoutineRatio is the deprioritizing share: a node whose
	// concluded jobs reject at this share or more, with enough of
	// them to judge, is a routine rejecter and sinks behind the
	// steady ones. Half is routine: a node that refuses half of
	// what it takes is not serving its ad.
	rejectRoutineRatio = 0.5
)

// rejectVerdict is one node's one concluded job: the gateway's
// clock at the verdict, and whether the verdict was a confessing
// reject or a serving receipt.
type rejectVerdict struct {
	at       time.Time
	rejected bool
}

// rejects is the rolling reject record the scan reads (#276): per
// node, a small recent ring of concluded-job verdicts. Record
// happens at the job's terminal frame in onFrame; routineSet is
// read inside pickNode, where the scan orders its candidates.
type rejects struct {
	mu       sync.Mutex
	now      func() time.Time
	verdicts map[string][]rejectVerdict // oldest first, pruned on touch
}

// newRejects builds the tracker on the relay's clock.
func newRejects(now func() time.Time) *rejects {
	return &rejects{now: now, verdicts: make(map[string][]rejectVerdict)}
}

// reject files one JobReject the node sent for a job the relay
// tracked, and reports the node's post-feed verdict shape: the
// reject ratio, the concluded count, and whether the node is now
// a routine rejecter. The shape feeds the refusal's log line — the
// operator's clue lives in the guildhall's log, because the client
// sees only the reroute or the honest failure.
func (t *rejects) reject(
	nodeID string,
) (ratio float64, concluded int, routine bool) {
	return t.file(nodeID, true)
}

// served files one stream.done the node sent for a job the relay
// tracked: the receipt beside the confession in the ring. A node
// that serves its way back dilutes its own ratio, and recovery
// needs no outside help. The return is the node's post-feed
// verdict shape, as reject's is.
func (t *rejects) served(
	nodeID string,
) (ratio float64, concluded int, routine bool) {
	return t.file(nodeID, false)
}

// file appends one verdict to the node's ring, prunes the window,
// and reports the node's verdict shape. One clock reading stamps
// the verdict and cuts the prune, so the fresh verdict's own feed
// can never empty the ring — the stamp is never before the cut it
// is judged against. The map's dead cells go away on the next
// routineSet.
func (t *rejects) file(
	nodeID string,
	rejected bool,
) (ratio float64, concluded int, routine bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.verdicts[nodeID] = pruneRejects(
		append(t.verdicts[nodeID],
			rejectVerdict{at: now, rejected: rejected}),
		now,
	)
	return t.shapeAtLocked(nodeID, now)
}

// routineSet returns every node currently judged a routine
// rejecter — the scan reads it once per pick, and the comparator
// sinks them behind the steady. A node with nothing recent, or
// too few concluded jobs to judge, is absent: the benefit of the
// doubt is the steady side.
func (t *rejects) routineSet() map[string]bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]bool)
	for id := range t.verdicts {
		if _, _, routine := t.shapeLocked(id); routine {
			out[id] = true
		}
	}
	return out
}

// shapeLocked reports one node's verdict shape, taking its own
// clock reading — the fade's cut. routineSet's path; file judges
// against the reading it stamped with, via shapeAtLocked.
func (t *rejects) shapeLocked(
	nodeID string,
) (ratio float64, concluded int, routine bool) {
	return t.shapeAtLocked(nodeID, t.now())
}

// shapeAtLocked reports one node's verdict shape against a given
// clock reading: the reject ratio over its recent ring, the
// concluded count, and whether the node is a routine rejecter.
// Under the hysteresis floor the ratio reads zero — not judged is
// not rejecting. t.mu must be held.
func (t *rejects) shapeAtLocked(
	nodeID string,
	now time.Time,
) (ratio float64, concluded int, routine bool) {
	v := pruneRejects(t.verdicts[nodeID], now)
	if len(v) == 0 {
		delete(t.verdicts, nodeID)
		return 0, 0, false
	}
	t.verdicts[nodeID] = v
	if len(v) < rejectMinSamples {
		return 0, len(v), false
	}
	rej := 0
	for _, vd := range v {
		if vd.rejected {
			rej++
		}
	}
	ratio = float64(rej) / float64(len(v))
	return ratio, len(v), ratio >= rejectRoutineRatio
}

// pruneRejects drops a ring's stale verdicts (older than the
// recent window) and caps its length at the ring bound, oldest
// first.
func pruneRejects(v []rejectVerdict, now time.Time) []rejectVerdict {
	cut := now.Add(-rejectWindow)
	stale := 0
	for stale < len(v) && v[stale].at.Before(cut) {
		stale++
	}
	if stale > 0 {
		v = append(v[:0], v[stale:]...)
	}
	if len(v) > rejectMaxSamples {
		v = append(v[:0], v[len(v)-rejectMaxSamples:]...)
	}
	return v
}
