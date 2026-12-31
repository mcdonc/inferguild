package relay

import (
	"sync"
	"time"
)

// The reject ratio (#276): job.reject is the node's own
// confession that its capacity ad raced its own capacity — the ad
// invited the job, then the node refused it. §5: "The reroute is
// the protocol. Demoting a routine rejecter would be routing
// policy, and no such policy exists." The protocol half shipped
// (the reject reroutes the job). The routing half went with #537's
// simplified pick: the scan reads the id order and nothing sinks
// anyone. What stays is the measure — a rolling reject ratio per
// node, fed by the JobReject frames the relay already sees, read by
// the log line the job's terminal frame prints.
//
// Distinct from #270's commitment tracker, which measures broken
// promises — capacity advertised that was not offered, jobs the
// node's session end cut. This measures the node volunteering that
// it overstated: job.reject is the honest confession the ad raced
// its own capacity, the cheapest signal in the system. It is an
// operator's signal now, not a routing input: a low-id rejecter
// still leads every fresh pick, the reroute carries each refused
// job, and the ratio's log line is where the pattern shows.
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
// The ratio reports, it never excludes: a node whose concluded
// jobs reject at half or more, with enough of them to judge,
// reads routine in the log line, and its place in the scan is the
// id order like every node's. The signal fades on the window, the
// reliability measure's own posture: a node that fixed its parallel
// or finished loading serves its way back, and a node left idle
// ages its confessions out and returns unjudged.
//
// Hysteresis before the routine flag reads, the admission gate's
// own posture (#62): fewer concluded jobs than the floor, whatever
// the ratio, is not a verdict — a cold node that races its first job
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

	// rejectRoutineRatio is the routine share: a node whose
	// concluded jobs reject at this share or more, with enough of
	// them to judge, reads routine in the log line. Half is
	// routine: a node that refuses half of what it takes is not
	// serving its ad.
	rejectRoutineRatio = 0.5
)

// rejectVerdict is one node's one concluded job: the gateway's
// clock at the verdict, and whether the verdict was a confessing
// reject or a serving receipt.
type rejectVerdict struct {
	at       time.Time
	rejected bool
}

// rejects is the rolling reject record the log line reads (#276):
// per node, a small recent ring of concluded-job verdicts. Record
// and read both happen at the job's terminal frame in onFrame.
type rejects struct {
	mu       sync.Mutex
	now      func() time.Time
	verdicts map[string][]rejectVerdict // oldest first, pruned on touch
}

func newRejects(now func() time.Time) *rejects {
	return &rejects{now: now, verdicts: make(map[string][]rejectVerdict)}
}

func (t *rejects) reject(
	nodeID string,
) (ratio float64, concluded int, routine bool) {
	return t.file(nodeID, true)
}

func (t *rejects) served(
	nodeID string,
) (ratio float64, concluded int, routine bool) {
	return t.file(nodeID, false)
}

// file appends one verdict to the node's ring, prunes the window,
// and reports the node's verdict shape. One clock reading stamps
// the verdict and cuts the prune, so the fresh verdict's own feed
// can never empty the ring — the stamp is never before the cut it
// is judged against. The ring's stale verdicts go away on the
// node's next verdict, the same prune. A node that never verdicts
// again keeps its last ring: the cap bounds it, and a restart
// starts the map over.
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

// shapeAtLocked reports one node's verdict shape against a given
// clock reading: the reject ratio over its recent ring, the
// concluded count, and whether the node is a routine rejecter.
// Under the hysteresis floor the ratio reads zero — not judged is
// not rejecting. The ring always holds the verdict that stamped
// the reading, so it is never empty here. t.mu must be held.
func (t *rejects) shapeAtLocked(
	nodeID string,
	now time.Time,
) (ratio float64, concluded int, routine bool) {
	v := pruneRejects(t.verdicts[nodeID], now)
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
