package engine

// The supervisor's pause lifecycle (issue #22): the authority in
// daemon/internal/pause decides; these methods execute. Pause stops
// serving, Resume re-proves, and the engine — the member's own, not
// ours to stop — keeps running the whole time. The pause is the
// member's own: `guild pause` sets it, `guild resume` lifts it, and
// nothing automatic touches it (#310).

// Pause is the pause authority's effects half (issue #22): the
// node stops serving — the advertisement says paused, the
// benchmark is retired — while the engine itself keeps running and
// the health probe keeps its facts current. Called from the
// authority's transition goroutine.
func (s *Supervisor) Pause(reason string) {
	s.mu.Lock()
	if s.paused {
		s.pauseReason = reason
		s.mu.Unlock()
		return
	}
	s.paused = true
	s.pauseReason = reason
	// The advertisement keeps only facts: the engine is not ours to
	// stop, so its models stay (the probe keeps them current). The
	// benchmark is retired — the next one re-earns active.
	s.bench, s.benchOK, s.benchErr = nil, false, ""
	s.healthProblems = nil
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
	s.pauseReason = ""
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
