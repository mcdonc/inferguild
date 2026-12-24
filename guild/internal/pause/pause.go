// Package pause is the daemon's pause authority (issue #22): the
// one decision point that says whether this node serves. Two ways
// in — the member's `guild pause` (manual, sticky until
// `guild resume`) and the contention probe (automatic, auto-resume
// when the coast clears) — and one set of effects, wired by main:
// the advertisement says paused, new jobs are rejected, in-flight
// work finishes bounded, the engine children stop.
//
// The singleton rule (DESIGN, node anatomy) is why the authority is
// per-process and singular: two serving nodes on one box would each read
// the other's work as foreign load. One daemon, one authority.
//
// Stickiness is the wire-level half of PROTOCOL §3's MUST: a manual
// pause out-ranks the probe, and no probe reading lifts it — only
// `guild resume` does. An auto pause lifts itself when the probe
// recovers and the machine has been idle for the cooldown (#268),
// and `guild resume` lifts it too.
package pause

import (
	"log/slog"
	"sync"
	"time"
)

// Kind is the authority's state. The distinction the effects and the
// stickiness rule turn on is manual versus automatic: a manual pause
// parks the contention probe (nothing automatic may end it), an auto
// pause keeps measuring and ends itself on recovery.
type Kind int

const (
	// KindActive is serving: jobs run, the advertisement says active.
	KindActive Kind = iota
	// KindManual is paused by the member: sticky — AutoResume
	// refuses it, the probe parks, only Resume ends it.
	KindManual
	// KindAuto is paused by the contention probe: AutoResume ends it
	// when the probe recovers, and Resume ends it on command.
	KindAuto
)

// String names the kind for logs and the control socket's replies.
func (k Kind) String() string {
	switch k {
	case KindActive:
		return "active"
	case KindManual:
		return "manual"
	case KindAuto:
		return "auto"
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

// Pause enters the manual pause — sticky. From active it is the
// member's command; from an auto pause it upgrades the stop to
// sticky (the probe stops measuring; recovery cannot lift it).
// Returns whether the state moved.
func (a *Authority) Pause(reason string) bool {
	return a.transition(KindManual, reason, func(from Kind) bool {
		return from != KindManual
	})
}

// Resume ends any pause — manual or auto — and returns whether the
// state moved. The CLI verb: the member said serve again, so the
// probe's opinion is settled by its next reading, not by this call.
func (a *Authority) Resume() bool {
	return a.transition(KindActive, "", func(from Kind) bool {
		return from != KindActive
	})
}

// AutoPause enters the probe's pause — foreign load — but only from
// active: a node already paused (either kind) stays paused, and the
// reading that arrives while paused is the recovery signal, not a
// second trigger. Returns whether the state moved.
func (a *Authority) AutoPause(reason string) bool {
	return a.transition(KindAuto, reason, func(from Kind) bool {
		return from == KindActive
	})
}

// AutoResume ends an auto pause — the probe recovered — and returns
// whether the state moved. The stickiness rule: a manual pause is
// refused. No probe reading lifts what the member set by hand.
func (a *Authority) AutoResume() bool {
	return a.transition(KindActive, "", func(from Kind) bool {
		return from == KindAuto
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
	case from == KindActive && to == KindAuto:
		a.log.Error("serving paused — local load has the GPU",
			"reason", reason)
	case from == KindAuto && to == KindManual:
		a.log.Warn("pause upgraded to manual — probe recovery will not lift it",
			"reason", reason)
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
