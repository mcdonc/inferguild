package dial

import "context"

// jobClaim is one registered job: its cancel, and the endpoint
// pool its admission permit was claimed from. The pool key travels
// with the job because the release must return the permit where it
// came from — a job can outlive the mapping that admitted it (the
// model's endpoint moved in a refresh), and re-resolving at release
// time could hand the permit to another endpoint's pool and strand
// the first.
type jobClaim struct {
	cancel   context.CancelFunc
	endpoint string
}

// slotPool is one endpoint's admission budget: count is the slot
// count as last reported, used how many permits are held. jobsMu
// guards both, the whole pool table with them.
type slotPool struct {
	count int
	used  int
}

// claimSlotLocked claims one permit from the model's endpoint's
// pool; jobsMu must be held. The first return is the pool's
// endpoint key — the release must return the permit to the pool it
// came from, never re-resolve. False is §7's confession: that
// endpoint is running all the jobs its count says it can, and the
// gateway must reroute this one. The ungated session (Config.Slots
// nil) always claims — its pools are nowhere. A model the report
// does not name claims from the largest pool — the old #381 ruling,
// kept as the honest floor for a job the runner will fail on its
// own, never a lie about capacity — and a report with no pools
// closes the gate: nothing has claimed a capacity yet (the empty
// map until the first healthy probe).
func (s *session) claimSlotLocked(model string) (string, bool) {
	if s.d.cfg.Slots == nil {
		return "", true
	}
	key, ok := s.slotModels[model]
	if !ok {
		key = s.largestSlotLocked()
	}
	p := s.slotPools[key]
	if p == nil || p.used >= p.count {
		return key, false
	}
	p.used++
	return key, true
}

// largestSlotLocked names the endpoint key with the largest slot
// count; jobsMu must be held. It is the fallback pool for a job
// whose model the report does not name — a tie between equal
// counts breaks arbitrarily, which is harmless: the permit returns
// to the same key it claimed, and the runner fails the job on its
// own either way. Empty when the report carries no pools, which
// claimSlotLocked reads as a closed gate.
func (s *session) largestSlotLocked() string {
	var best string
	bestN := -1
	for k, p := range s.slotPools {
		if p.count > bestN {
			best, bestN = k, p.count
		}
	}
	return best
}

// releaseSlotLocked returns one permit to the endpoint pool it was
// claimed from; jobsMu must be held. The deferred cleanup of a job
// that claimed one — cancelled jobs ride the same defer, so an
// aborted job cannot strand its permit. The ungated session never
// claimed, and the guard keeps the pairing honest.
func (s *session) releaseSlotLocked(key string) {
	if s.d.cfg.Slots == nil {
		return
	}
	if p := s.slotPools[key]; p != nil && p.used > 0 {
		p.used--
	}
}

// releaseSlot returns one permit, taking jobsMu itself — the
// challenge goroutine's deferred release (a challenge claims a
// permit from its dispatch's model's pool the way a job claims).
// The job path uses releaseSlotLocked inside its own critical
// section.
func (s *session) releaseSlot(key string) {
	s.jobsMu.Lock()
	s.releaseSlotLocked(key)
	s.jobsMu.Unlock()
}

// refreshSlots re-sizes the pools from Config.Slots. Every
// advertisement is the refresh point: the supervisor's probe moved
// an endpoint's slot count (an engine restarted with another
// --parallel), and the cadence — or a change poke, the probe's
// slot answer being advertisement content — carries the new
// numbers here within moments. A shrink below a pool's used count
// over-commits nothing: claims are refused until the running jobs
// hand their permits back. A negative count is clamped to zero — a
// broken source closes that pool, never opens it. A pool the
// report no longer names closes too: its key's permits still
// return at release — pools are never deleted — and the keys are
// stable for the process's life, so the case is a producer change,
// not a probe event. The model→endpoint mapping is replaced whole:
// in-flight jobs hold their own key, and new claims resolve under
// the new mapping.
func (s *session) refreshSlots() {
	if s.d.cfg.Slots == nil {
		return
	}
	pools, models := s.d.cfg.Slots()
	s.jobsMu.Lock()
	if s.slotPools == nil {
		s.slotPools = make(map[string]*slotPool)
	}
	for key, n := range pools {
		if n < 0 {
			n = 0
		}
		p := s.slotPools[key]
		if p == nil {
			p = &slotPool{}
			s.slotPools[key] = p
		}
		p.count = n
	}
	for key, p := range s.slotPools {
		if _, ok := pools[key]; !ok {
			p.count = 0
		}
	}
	s.slotModels = models
	s.jobsMu.Unlock()
}
