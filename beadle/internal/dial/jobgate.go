package dial

import (
	"sync"
	"time"
)

// jobGate is the pause path's job book (issue #22): it counts
// running jobs the way the session's WaitGroup counts them, but
// lives on the dialer — the pause authority outlives sessions, and
// the bounded wait for in-flight work (the effects sequence's step
// before the engine children stop) must count jobs across
// reconnects, not inside one session.
//
// The gate has two halves. claim() is the reject-then-count pair
// the session's startJob rides: a claim after the gate was held is
// the job.start that raced the pause flip, and it is rejected with
// reason "paused" — the issue's "reject a job.start that raced the
// flip". wait() is the bounded drain: hold the gate, then wait for
// the count to reach zero. The claim/hold pair shares one mutex, so
// no claim can slip between the flip and the count — the WaitGroup
// Add-after-Wait rule, held by a plain counter and channel instead
// of a WaitGroup, which has no timed wait.
type jobGate struct {
	mu      sync.Mutex
	held    bool          // reject new claims (paused)
	running int           // jobs claimed and not yet released
	idle    chan struct{} // non-nil exactly while running > 0; closed at zero
}

// newJobGate builds an open gate: claims pass, nothing runs.
func newJobGate() *jobGate {
	return &jobGate{}
}

// claim counts one job in, reporting whether it may run. A held
// gate refuses — the pause flipped between the authority's honest
// check (Config.Paused, consulted first in rejectReason) and here —
// and the caller rejects the job. The check-and-count is one
// critical section with hold, so a wait that already began cannot
// miss a claim that lands after it.
func (g *jobGate) claim() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held {
		return false
	}
	g.running++
	if g.running == 1 {
		g.idle = make(chan struct{})
	}
	return true
}

// release counts one job out. The last release closes the idle
// channel, waking every waiter.
func (g *jobGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.running <= 0 {
		return // a double release is a bug; it must not underflow
	}
	g.running--
	if g.running == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

// hold stops accepting claims. Idempotent.
func (g *jobGate) hold() {
	g.mu.Lock()
	g.held = true
	g.mu.Unlock()
}

// open accepts claims again — the resume path's first step, so the
// node serves the moment the engine is back. Idempotent.
func (g *jobGate) open() {
	g.mu.Lock()
	g.held = false
	g.mu.Unlock()
}

// wait blocks until every claimed job is released or timeout
// passes, reporting whether the drain finished clean. Call with the
// gate held (PauseJobs holds it): the held gate means the count can
// only fall, so one snapshot of the idle channel is a correct wait
// — no claim can replace it mid-wait.
func (g *jobGate) wait(timeout time.Duration) bool {
	g.mu.Lock()
	if g.running == 0 {
		g.mu.Unlock()
		return true
	}
	idle := g.idle
	g.mu.Unlock()
	if idle == nil {
		return true // unreachable with the invariant, honest anyway
	}
	select {
	case <-idle:
		return true
	case <-time.After(timeout):
		return false
	}
}
