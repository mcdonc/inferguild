package engine

import (
	"context"
	"time"
)

// The supervisor's pause lifecycle (issue #22): the authority in
// beadle/internal/pause decides; these methods execute. Pause stops
// serving, Resume reloads and re-proves, and the park gate is how
// the children's restart loops (child.go) stay down while paused
// instead of respawning into the member's GPU.

// Pause is the pause authority's effects half (issue #22): the
// node stops serving — the advertisement says paused, the
// benchmark is retired, the spawn-mode children are killed (VRAM
// freed; their restart loops park instead of respawning), and the
// health probe goes quiet while they are parked, so a parked beadle
// logs nothing. auto marks the probe's pause — the probe keeps
// measuring through whatever serves and ends it on recovery; a
// manual pause parks the probe too (stickiness). Called from the
// authority's transition goroutine.
//
// A second call while paused is an UPGRADE, not a no-op: the
// member's `beadle pause` landing on top of a probe pause turns the
// stop manual — the kind and reason move (the probe parks, and a
// spawn-mode reload attempt the auto pause left running dies with
// the rest). Without this the engine half would keep cycling
// children into the member's GPU while the node says paused.
func (s *Supervisor) Pause(reason string, auto bool) {
	s.mu.Lock()
	if s.paused {
		// The kind moves even when the pause already holds: from
		// auto to manual (the member's upgrade) it parks the probe
		// and any running attempt; the reverse cannot arrive through
		// main's wiring — the authority refuses AutoPause unless
		// active, so a manual pause never silently downgrades.
		s.pauseAuto = auto
		s.pauseReason = reason
		s.probeEpoch++
		// An auto pause may have a reload attempt's children up; a
		// manual one frees their VRAM too.
		park := !auto && !s.cfg.attach() && s.childrenWanted
		if park {
			s.childrenWanted = false
			if s.wake == nil {
				s.wake = make(chan struct{})
			}
			s.models = nil
		}
		s.mu.Unlock()
		if park {
			s.stopChildren()
			s.recompute(true)
			s.log.Info(
				"pause upgraded to manual; reload attempt's children stopped",
				"reason",
				reason,
			)
		}
		return
	}
	s.paused = true
	s.pauseAuto = auto
	s.pauseReason = reason
	s.childrenWanted = false
	if s.wake == nil {
		s.wake = make(chan struct{})
	}
	// The advertisement keeps only facts: spawn mode's children are
	// dying, so their models go; URL mode's engine is not ours to
	// stop, so its models stay (the probe keeps them current). The
	// benchmark is retired either way — the next one re-earns active.
	if !s.cfg.attach() {
		s.models = nil
	}
	s.bench, s.benchOK, s.benchErr = nil, false, ""
	s.healthProblems = nil
	// the first reload attempt waits the interval, not a tick
	s.reloadTried = time.Now()
	s.probeEpoch++
	s.mu.Unlock()

	s.stopChildren()
	s.recompute(true)
	if !s.cfg.attach() {
		s.log.Info("engine children stopped; VRAM freed", "reason", reason)
	}
}

// Resume is the authority's other effect: unpark the children (a
// spawn-mode restart — the 30–120s reload shape), run a health
// probe at once, and let the startup path return the node to
// active — health green, then the self-benchmark, then the
// advertisement flips. Idempotent.
func (s *Supervisor) Resume() {
	s.mu.Lock()
	if !s.paused {
		s.mu.Unlock()
		return
	}
	s.paused = false
	s.pauseAuto = false
	s.pauseReason = ""
	// the next probes judge a freshly reloaded engine: warm up first
	s.probeEpoch++
	s.mu.Unlock()
	s.unparkChildren()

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

// probesSuppressed is the health probe's pause gate: with the
// children parked (spawn mode) there is no engine to ask, and
// asking would only log refused connections. URL mode still
// probes while paused — the external engine is not ours to stop,
// and the advertisement keeps telling the truth about it.
func (s *Supervisor) probesSuppressed() bool {
	if s.cfg.attach() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.probesSuppressedLocked()
}

// probesSuppressedLocked is probesSuppressed for a caller already
// holding s.mu — probe's results-apply section re-checks there, so
// a pause that lands while the probe's HTTP is in flight still
// empties the advertisement (the probe's stale findings are
// dropped instead of repopulating it).
func (s *Supervisor) probesSuppressedLocked() bool {
	return !s.cfg.attach() && s.paused && !s.childrenWanted
}

// childWanted is the park gate's read side (child.run).
func (s *Supervisor) childWanted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.childrenWanted
}

// awaitChildrenWanted parks one child's restart loop until an
// unpark (Resume, or a reload attempt) closes the wake channel, or
// ctx ends. True means spawn again; false means the run is over.
func (s *Supervisor) awaitChildrenWanted(ctx context.Context) bool {
	s.mu.Lock()
	ch := s.wake
	s.mu.Unlock()
	if ch == nil {
		return true // unparked between the check and here
	}
	select {
	case <-ctx.Done():
		return false
	case <-ch:
		return true
	}
}

// unparkChildren brings the children back (wanted + broadcast) —
// Resume and the reload attempt's shared half.
func (s *Supervisor) unparkChildren() {
	s.mu.Lock()
	s.childrenWanted = true
	if s.wake != nil {
		close(s.wake)
		s.wake = nil
	}
	s.mu.Unlock()
}
