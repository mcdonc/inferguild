package relay

import (
	"sync"
	"time"
)

// The admission gate (#62): a node whose measured decode rate sits
// below the model's tier floor is not routed to, and its session
// pins are dropped — the same judge() refusal the build floor and
// the digest gate answer, fed by a measurement the relay was
// already taking. #36 reads the delivery rate at the fast end
// (substitution voids credit above the band); this reads the same
// stream at the slow end (unusable hardware loses its pins below
// it). The floor is the tier table's TokSMin, read live from the
// Book of Rates: no catalog configured, no floor known, no gate —
// the seam the other routing gates keep.
//
// The gate evicts the broken, not the modest, and never the merely
// cold:
//
//   - Decode rate only. The measured rate is the node's arrived
//     output tokens after the first delta over the relay's own
//     first-to-last arrival window — #36's delivery rate minus the
//     prefill-shaped half (meter.decode). Arrived, not delivered:
//     the numerator is the node's production timeline, so a stalled
//     client or a failed body write cannot freeze the count while
//     the window runs on, and a buffered answer that never commits
//     still measures. A huge prompt with a small reply must not
//     read as slow: the prompt's prefill all happens before the
//     first delta arrives, so it never enters the window.
//   - Hysteresis before gating. The verdict is the time-weighted
//     mean of a small recent ring of samples, and it only judges
//     once enough samples carrying enough decode tokens exist —
//     one cold-start job (a model loading, a disk cache missing)
//     does not unpin everyone.
//   - No recent samples, no gate. Samples age out of the window,
//     so a node left idle (or gated and therefore idle) returns to
//     unjudged: the first job after idle must be allowed to
//     measure. The void is for the impossible (#36's ceiling); the
//     gate is for the measurably unusable.
//
// Residuals, named: a node whose whole reply fits in the first
// delta never produces a measurement (never gated — it also cannot
// stream a real session), and a node can pad its arrived bytes with
// junk to look faster than it decodes, keeping its pins while every
// buffered answer burns its timeout. Streaming, that junk is billed
// and lands in #36's plausibility check; on a buffered answer that
// never commits it is priced nowhere. Accepted for phase 0: the
// gate's target is honest-but-broken hardware, a padding node earns
// nothing (credit pays only delivered output), and the operator
// sees the 502s (#22, #55).
//
// Constants, not config — the same posture as the tier table the
// floor comes from. The numbers are generous on purpose: the floor
// bands must come from measured worst cases (#61), and a table that
// unpins honest hardware is worse than no table.
const (
	// decodeWindow is how far back a sample stays recent. Past it a
	// sample stops counting — and a node with nothing recent is
	// never gated.
	decodeWindow = 10 * time.Minute

	// decodeMaxSamples caps one node+model's ring: the most recent
	// samples win, and the tracker's state stays bounded.
	decodeMaxSamples = 8

	// decodeMinSamples is the hysteresis floor: fewer recent
	// samples than this, whatever their rate, is not a verdict.
	decodeMinSamples = 3

	// decodeMinTokens is the hysteresis' other half: fewer recent
	// decode tokens than this is not a verdict either — three tiny
	// replies must not gate a node the way three long ones would.
	decodeMinTokens = 32
)

// admitKey is one tracker cell: the node and model a measurement
// belongs to. The model is part of the key because the floor is
// per-model — the same node can be fast enough for an 8B and too
// slow for a 32B.
type admitKey struct{ node, model string }

// decodeSample is one finished job's decode measurement.
type decodeSample struct {
	at   time.Time // the gateway's clock at the job's terminal
	toks int64     // delivered output tokens after the first delta
	secs float64   // the first-to-last delta window, seconds
}

// admission is the measured decode rates the gate reads: per
// node+model, a small recent ring of samples. Record happens at
// every job's terminal; gated is read inside judge(), where the
// router's other gates answer.
type admission struct {
	mu      sync.Mutex
	now     func() time.Time
	samples map[admitKey][]decodeSample // oldest first, pruned on touch
}

// newAdmission builds the tracker on the relay's clock.
func newAdmission(now func() time.Time) *admission {
	return &admission{now: now, samples: make(map[admitKey][]decodeSample)}
}

// record files one job's decode measurement. Invalid measurements
// (a zero window, no tokens after the first delta) never reach
// here — meter.decode already refused them — but a defensive
// refusal here too keeps the ring honest whatever calls.
func (a *admission) record(nodeID, model string, toks int64, secs float64) {
	if toks <= 0 || secs <= 0 {
		return
	}
	now := a.now()
	k := admitKey{nodeID, model}
	a.mu.Lock()
	defer a.mu.Unlock()
	// The fresh sample is stamped now, so pruning here can never
	// empty the ring — one reading stamps and cuts, and only
	// gated's touch can; the map's dead cells go away on the next
	// verdict read.
	a.samples[k] = pruneDecode(append(a.samples[k],
		decodeSample{at: now, toks: toks, secs: secs}), now)
}

// gated answers the admission gate for one node+model against the
// model's floor: the recent samples' time-weighted mean rate, and
// whether it sits strictly below the floor with enough evidence to
// say so. A rate exactly at the floor is inside it, the same
// inside-ness #36's ceiling keeps. The returned rate, sample count,
// and token count feed the refusal's log line — the operator's clue
// lives in the guildhall's log, because the client sees only the
// honest model_not_found.
func (a *admission) gated(
	nodeID, model string,
	floor float64,
) (rate float64, samples int, toks int64, slow bool) {
	if floor <= 0 {
		// A floor at or below zero judges nothing, the defensive
		// zero — the ceiling's own posture on the other end of the
		// band.
		return 0, 0, 0, false
	}
	k := admitKey{nodeID, model}
	a.mu.Lock()
	defer a.mu.Unlock()
	s := pruneDecode(a.samples[k], a.now())
	if len(s) == 0 {
		delete(a.samples, k)
	} else {
		a.samples[k] = s
	}
	if len(s) < decodeMinSamples {
		return 0, len(s), 0, false
	}
	var sumToks int64
	var sumSecs float64
	for i := range s {
		sumToks += s[i].toks
		sumSecs += s[i].secs
	}
	if sumToks < decodeMinTokens {
		return 0, len(s), sumToks, false
	}
	rate = float64(sumToks) / sumSecs
	return rate, len(s), sumToks, rate < floor
}

// pruneDecode drops a ring's stale samples (older than the recent
// window) and caps its length at the ring bound, oldest first.
func pruneDecode(s []decodeSample, now time.Time) []decodeSample {
	cut := now.Add(-decodeWindow)
	stale := 0
	for stale < len(s) && s[stale].at.Before(cut) {
		stale++
	}
	if stale > 0 {
		s = append(s[:0], s[stale:]...)
	}
	if len(s) > decodeMaxSamples {
		s = append(s[:0], s[len(s)-decodeMaxSamples:]...)
	}
	return s
}

// recordDecode files one finished job's decode-rate measurement
// (#62). meterTerminal is the funnel every terminal path lands in;
// the sample is taken before the ledger's early return, because the
// measurement is the gateway's own and is kept whether or not a
// store is configured. A job with no decode measurement — a
// one-delta answer, a reply that never got past the first chunk, a
// zero-length window — files nothing.
func (r *Relay) recordDecode(j *job) {
	toks, secs, ok := j.meter.decode()
	if !ok {
		return
	}
	r.adm.record(j.nodeID, j.model, toks, secs.Seconds())
}
