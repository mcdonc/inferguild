// Package pause is the daemon's pause authority (issue #22): the
// one decision point that says whether this node serves. One way
// in — the member's `guild pause` (sticky until `guild resume`) —
// and one set of effects, wired by main: the advertisement says
// paused, new jobs are rejected, and in-flight work finishes
// bounded. Pausing is a member action: nothing automatic ends or
// begins it. Activity-based auto pause is a phase 1 feature (#310).
//
// The singleton rule (DESIGN, node anatomy) is why the authority is
// per-process and singular: two serving nodes on one box would each
// advertise the same GPU's hours. One daemon, one authority.
package pause

import (
	"log/slog"
	"sync"
	"time"
)

// Kind is the authority's state: serving, or paused by the member.
type Kind int

const (
	// KindActive is serving: jobs run, the advertisement says active.
	KindActive Kind = iota
	// KindManual is paused by the member: sticky — only Resume ends
	// it.
	KindManual
)

// String names the kind for logs and the control socket's replies.
func (k Kind) String() string {
	switch k {
	case KindActive:
		return "active"
	case KindManual:
		return "manual"
	}
	return "unknown"
}

// Authority holds the pause state. Transitions are serialized
// (transMu) so the effects — which pause the engine, drain jobs,
// and flip the advertisement — cannot interleave with each other;
// reads take mu alone, so the job path and the advertiser consult
// the state without queueing behind a drain in progress.
type Authority struct {
	log *slog.Logger

	mu     sync.Mutex // guards kind, reason, since
	kind   Kind
	reason string
	since  time.Time

	transMu sync.Mutex // serializes transitions and their effects
	effects func(to Kind, reason string)

	changes chan struct{} // poked on every accepted transition
}

// New builds an authority in the active state.
func New(log *slog.Logger) *Authority {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Authority{
		log:     log,
		kind:    KindActive,
		changes: make(chan struct{}, 1),
	}
}

// SetEffects installs the transition handler main wires: the
// pause/resume outcome — advertise, hold jobs, stop or restart the
// engine children. Called with the new kind (KindActive for a
// resume) and the reason, on the goroutine that transitioned, under
// the transition lock. Install once, before Run's goroutines exist.
func (a *Authority) SetEffects(f func(to Kind, reason string)) {
	a.transMu.Lock()
	a.effects = f
	a.transMu.Unlock()
}

// Pause enters the member's pause — sticky until Resume. Returns
// whether the state moved.
func (a *Authority) Pause(reason string) bool {
	return a.transition(KindManual, reason, func(from Kind) bool {
		return from == KindActive
	})
}

// Resume ends the pause and returns whether the state moved. The
// CLI verb: the member said serve again.
func (a *Authority) Resume() bool {
	return a.transition(KindActive, "", func(from Kind) bool {
		return from != KindActive
	})
}

// transition applies one state change under the rules: accept (the
// gate sees the current kind), record, poke, then run the effects
// outside mu but inside transMu — the next transition waits for
// them, so pause's drain and resume's restart never interleave. The
// poke lands before the effects start: the advertisement flips
// immediately (§1.3's on-change half), ahead of the bounded drain
// the effects run.
func (a *Authority) transition(
	to Kind,
	reason string,
	gate func(from Kind) bool,
) bool {
	a.transMu.Lock()
	defer a.transMu.Unlock()

	a.mu.Lock()
	from := a.kind
	if !gate(from) {
		a.mu.Unlock()
		return false
	}
	a.kind = to
	a.reason = reason
	a.since = time.Now()
	a.mu.Unlock()

	select {
	case a.changes <- struct{}{}:
	default: // a pending poke coalesces — the next reader sees the state
	}
	if a.effects != nil {
		a.effects(to, reason)
	}
	a.logPause(from, to, reason)
	return true
}

// logPause says the transition where the member reads it: journalctl
// and the service status. The alert pattern's loud local line —
// "the member should know why serving stopped" (#22) — is this one
// plus the reason the caller carried in.
func (a *Authority) logPause(from, to Kind, reason string) {
	switch {
	case to == KindActive:
		a.log.Info("serving resumed", "was", from.String())
	case from == KindActive && to == KindManual:
		a.log.Error(
			"serving paused — member command; sticky until guild resume",
			"reason",
			reason,
		)
	}
}

// Kind reports the current state.
func (a *Authority) Kind() Kind {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kind
}

// Reason reports why the pause happened, "" while active.
func (a *Authority) Reason() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.reason
}

// Paused reports whether serving is suspended — the job path's
// reject gate and the advertiser's state override both consult this
// (as dial.Config.Paused, from the goroutine that flips it).
func (a *Authority) Paused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kind != KindActive
}

// Changes yields a token on every accepted transition — the
// on-change poke the dialer forwards to an out-of-band
// advertisement, so a pause reaches the guildhall within moments
// (§1.3), not at the next heartbeat. One token buffered; pokes
// coalesce, which is the semantics an advertisement wants.
func (a *Authority) Changes() <-chan struct{} { return a.changes }
