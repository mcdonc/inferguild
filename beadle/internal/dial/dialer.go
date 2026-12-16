package dial

import (
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// Defaults from PROTOCOL.md: reconnect backoff 1s → 30s, forever
// (Conventions: Transport), welcome within 10s of hello (§1 — the
// guildhall's own handshake timeout mirrored back at it), pings
// every 20s (§1.4's cadence, applied outbound — see doc.go).
const (
	DefaultMinBackoff   = 1 * time.Second
	DefaultMaxBackoff   = 30 * time.Second
	DefaultWelcomeWait  = 10 * time.Second
	DefaultPingInterval = 20 * time.Second
)

// maxHeartbeatS bounds the wire's heartbeat_s before it reaches the
// time.Duration arithmetic: past it a welcome is rejected instead
// of trusted (see decodeWelcome). A heartbeat of a day is already
// nonsense; the point of the bound is that the failure mode past it
// is a crash, not a bad cadence.
const maxHeartbeatS = 86400

// Config tunes a Dialer. Every timing is injectable so tests run in
// milliseconds instead of PROTOCOL.md's seconds. The zero value is
// completed by defaults in New.
//
// Capacity supplies the advertisement content: called once
// immediately after welcome, then on every heartbeat tick and on
// every Notify poke, from the session's capacity goroutine alone.
// The default is the honest stub (stubCapacity) for a dialer wired
// alone; beadle main wires the engine supervisor's snapshot over
// it (#16), and the capacity umbrella item replaces the GPU/queue
// stubs that snapshot still carries.
//
// Heartbeat overrides welcome.heartbeat_s when positive. The wire
// value is whole seconds — right for production, useless for tests,
// which inject a sub-second override here. Zero honors the wire.
type Config struct {
	URL          string                            // ws://<guildhall>/node
	NodeID       string                            // hello's node_id
	Token        string                            // phase-0 manual token (§2)
	Daemon       protocol.DaemonReport             // hello's inventory
	Capacity     func() *protocol.Capacity         // advertisement content; default stub
	MinBackoff   time.Duration                     // first retry delay; default 1s
	MaxBackoff   time.Duration                     // retry cap; default 30s
	Jitter       func(time.Duration) time.Duration // full jitter by default
	WelcomeWait  time.Duration                     // hello→welcome deadline; default 10s
	Heartbeat    time.Duration                     // overrides welcome.heartbeat_s (tests); 0 = wire value
	PingInterval time.Duration                     // between outbound pings; default 20s
	PingTimeout  time.Duration                     // per-ping pong deadline; default PingInterval
	MaxMisses    int                               // consecutive missed pings before redial; default 3
	Now          func() time.Time                  // clock; default time.Now
	Log          *slog.Logger                      // default: discard (main installs one)
}

// setDefaults completes the zero fields.
func (c *Config) setDefaults() {
	if c.MinBackoff <= 0 {
		c.MinBackoff = DefaultMinBackoff
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = DefaultMaxBackoff
	}
	if c.MaxBackoff < c.MinBackoff {
		// A misordered pair (floor above the cap) reads as "no
		// growth": every wait is the floor.
		c.MaxBackoff = c.MinBackoff
	}
	if c.Jitter == nil {
		c.Jitter = fullJitter
	}
	if c.WelcomeWait <= 0 {
		c.WelcomeWait = DefaultWelcomeWait
	}
	if c.PingInterval <= 0 {
		c.PingInterval = DefaultPingInterval
	}
	if c.PingTimeout <= 0 {
		c.PingTimeout = c.PingInterval
	}
	if c.MaxMisses <= 0 {
		c.MaxMisses = 3
	}
	if c.Capacity == nil {
		c.Capacity = stubCapacity
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// Dialer maintains one guildhall connection: dial, hello, capacity
// on the heartbeat and on change (Notify), and reconnect with
// backoff until the context is cancelled. Create with New; run
// with Run.
type Dialer struct {
	cfg Config
	log *slog.Logger

	seq  atomic.Int64  // message ids for frames this dialer sends
	poke chan struct{} // Notify's handoff to the live session's capacity loop
}

// New builds a Dialer, completing cfg's zero fields with the
// PROTOCOL.md-derived defaults.
func New(cfg Config) *Dialer {
	cfg.setDefaults()
	return &Dialer{cfg: cfg, log: cfg.Log, poke: make(chan struct{}, 1)}
}

// Notify asks for an out-of-band advertisement. PROTOCOL.md §1.3
// sends capacity "every heartbeat_s and on change"; the heartbeat
// loop covers the first half, and this covers the second — the
// engine supervisor calls it when its snapshot flips, so an
// unhealthy node reaches the guildhall within milliseconds instead
// of waiting out the heartbeat. Non-blocking with a one-token
// buffer: notifies with no live session park one token that the
// next session's first advertisement drains, and notifies while one
// is pending coalesce. One extra frame at worst, never a lost flip.
func (d *Dialer) Notify() {
	select {
	case d.poke <- struct{}{}:
	default:
	}
}

// Run connects and stays connected until ctx is done, redialing
// with backoff after every failure: refused dials, session-level
// errors (unsupported_version, auth_failed — the operator's fix for
// auth_failed is minting the right token, not a faster retry, so it
// gets the same schedule), connection loss, and missed pings.
//
// The backoff counts consecutive failures. A connection whose
// handshake completed counts as success and resets the count: the
// guildhall proved itself reachable, so a later drop is a fresh
// outage that starts at the 1s floor. The edge this leaves open —
// a guildhall that completes handshakes but dies immediately —
// holds the beadle at the floor, which is bounded: with full jitter
// over [0, floor) the mean reconnect rate is twice the floor rate,
// and the floor is PROTOCOL.md's chosen minimum, jittered.
//
// Run returns ctx.Err() once cancelled, or a configuration error
// without retrying: an empty URL, node id, or token can never
// succeed, so retrying it would only hide the misconfiguration.
func (d *Dialer) Run(ctx context.Context) error {
	if d.cfg.URL == "" {
		return fmt.Errorf("dial: no guildhall URL configured")
	}
	if d.cfg.NodeID == "" {
		return fmt.Errorf("dial: no node id configured")
	}
	if d.cfg.Token == "" {
		return fmt.Errorf("dial: no node token configured (phase-0 manual minting, PROTOCOL.md §2)")
	}

	failures := 0
	for {
		ran, err := d.connect(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures++
		if ran {
			failures = 1
		}
		wait := d.cfg.Jitter(d.backoff(failures))
		if failures == 1 {
			// One Warn per fresh cycle — the operator-facing signal
			// that the guildhall went away. Later attempts log at
			// Debug: a long outage must not spam the log.
			d.log.Warn("guildhall connection lost; retrying",
				"node_id", d.cfg.NodeID, "err", err, "backoff", wait)
		} else {
			d.log.Debug("guildhall connection attempt failed",
				"node_id", d.cfg.NodeID, "failures", failures, "err", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// backoff returns the sleep after failures consecutive failures:
// MinBackoff doubled per failure, capped at MaxBackoff (PROTOCOL.md,
// Conventions: 1s → 30s).
func (d *Dialer) backoff(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	b := d.cfg.MinBackoff
	for i := 1; i < failures; i++ {
		b *= 2
		if b >= d.cfg.MaxBackoff {
			return d.cfg.MaxBackoff
		}
	}
	if b > d.cfg.MaxBackoff {
		return d.cfg.MaxBackoff
	}
	return b
}

// fullJitter draws uniformly from [0, b) — the AWS-style "full
// jitter" that decorrelates a cohort of beadles reconnecting after
// the same guildhall restart: without it, N beadles in lockstep
// exponential backoff stampede the listener at the same instants.
// Tests that need the deterministic schedule inject an identity
// function instead.
func fullJitter(b time.Duration) time.Duration {
	if b <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(b)))
}

// stubCapacity is the no-engine advertisement: the frame discipline
// is real, and every field is honest about what a dialer wired
// without a supervisor knows — nothing measured, nothing loaded, an
// empty queue, open tier only (§3: "in phase 0 every node serves
// open only"), backend cpu (the weakest tier, never an overclaim).
// State is the one claim that outruns the evidence — active says
// "may take work" and this dialer can take none — kept because
// nothing routes on it yet and the dial tests want a visibly live
// node. It no longer ships in the beadle (main wires the engine
// supervisor's snapshot, #16); it stays the dialer's default so a
// standalone dialer — the library, the dial tests — still
// advertises something true.
func stubCapacity() *protocol.Capacity {
	return &protocol.Capacity{
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "unprobed", Backend: "cpu"},
		Queue: protocol.QueueReport{},
		Tiers: []string{"open"},
	}
}

// nextMID returns a message id for a frame this dialer sends: opaque
// and unique per sender is the envelope's whole requirement.
func (d *Dialer) nextMID() string {
	return "bd_" + strconv.FormatInt(d.seq.Add(1), 10)
}
