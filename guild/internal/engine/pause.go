package engine

import "time"

// The supervisor's pause lifecycle (issue #22): the authority in
// daemon/internal/pause decides; these methods execute. Pause stops
// serving, Resume re-proves, and the engine — the member's own, not
// ours to stop — keeps running the whole time.

// Pause is the pause authority's effects half (issue #22): the
// node stops serving — the advertisement says paused, the
// benchmark is retired — while the engine itself keeps running and
// the probe keeps its facts current. auto marks the probe's pause —
// the probe keeps measuring through whatever serves and ends it on
// recovery; a manual pause is the member's, and only the member
// lifts it. Called from the authority's transition goroutine.
//
// A second call while paused is an UPGRADE, not a no-op: the
// member's `guild pause` landing on top of a probe pause turns the
// stop manual — the kind and reason move. Without this the node's
// stated kind would lag the authority's.
func (s *Supervisor) Pause(reason string, auto bool) {
	s.mu.Lock()
	// Every pause era starts with a spent cooldown clock (#268):
	// whatever quiet streak a prior era left must not be inherited.
	// (A mid-era re-collapse is zeroed by the probe's own busy
	// evidence — the authority does not re-pause an auto pause.)
	s.idleSince = time.Time{}
	if s.paused {
		// The kind moves even when the pause already holds: from
		// auto to manual (the member's upgrade); the reverse cannot
		// arrive through main's wiring — the authority refuses
		// AutoPause unless active, so a manual pause never silently
		// downgrades.
		s.pauseAuto = auto
		s.pauseReason = reason
		s.probeEpoch++
		s.mu.Unlock()
		return
	}
	s.paused = true
	s.pauseAuto = auto
	s.pauseReason = reason
	// The advertisement keeps only facts: the engine is not ours to
	// stop, so its models stay (the probe keeps them current). The
	// benchmark is retired — the next one re-earns active.
	s.bench, s.benchOK, s.benchErr = nil, false, ""
	s.healthProblems = nil
	s.probeEpoch++
	s.mu.Unlock()

	s.recompute(true)
}

// Resume is the authority's other effect: run a health probe at
// once, and let the startup path return the node to active — health
// green, then the self-benchmark, then the advertisement flips.
// Idempotent.
func (s *Supervisor) Resume() {
	s.mu.Lock()
	if !s.paused {
		s.mu.Unlock()
		return
	}
	s.paused = false
	s.pauseAuto = false
	s.pauseReason = ""
	// the next probes judge the engine fresh: warm up first
	s.probeEpoch++
	// and the era ends with a spent clock (#268): an active node
	// never carries a quiet streak into its next pause.
	s.idleSince = time.Time{}
	s.mu.Unlock()

	if s.runCtx != nil {
		go s.probe(s.runCtx)
	}
}

// pausedNow reports whether the supervisor is paused.
func (s *Supervisor) pausedNow() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused
}

// pausedState reports the pause and its kind — the probe's gating
// read: a manual pause parks it, an auto pause keeps it measuring.
func (s *Supervisor) pausedState() (paused, auto bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.paused, s.pauseAuto
}

// probeEpochNow reports the current engine-lifetime epoch — the
// contention probe's warm-up trigger (contention.go).
func (s *Supervisor) probeEpochNow() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probeEpoch
}

// probesSuppressed is the health probe's pause gate. The engine is
// not ours to stop, so the probe never goes quiet — a paused
// daemon's advertisement keeps telling the truth about the engine
// it shares.
func (s *Supervisor) probesSuppressed() bool {
	return false
}

// probesSuppressedLocked is probesSuppressed for a caller already
// holding s.mu — probe's results-apply section re-checks there. The
// engine is not ours to stop, so nothing suppresses the probe: a
// pause that lands while the probe's HTTP is in flight changes the
// node's state, not its facts.
func (s *Supervisor) probesSuppressedLocked() bool {
	return false
}
