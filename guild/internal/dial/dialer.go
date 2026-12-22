package dial

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

// Defaults from PROTOCOL.md: reconnect backoff 1s → 30s, forever
// (Conventions: Transport), welcome within 10s of hello (§1 — the
// guildhall's own handshake timeout mirrored back at it), pings
// every 20s (§1.4's cadence, applied outbound — see doc.go). The
// drain wait bounds §1.5's "finishes in-flight jobs": a job that
// cannot finish in 10s is abandoned, not waited out forever.
const (
	DefaultMinBackoff   = 1 * time.Second
	DefaultMaxBackoff   = 30 * time.Second
	DefaultWelcomeWait  = 10 * time.Second
	DefaultPingInterval = 20 * time.Second

	// DefaultLinkPollInterval is the §2 poll cadence: how often a
	// linking daemon asks "approved yet?" — often enough that an
	// approval shows up promptly, rarely enough that a slow human
	// does not generate traffic. Inject LinkPollInterval for tests.
	DefaultLinkPollInterval = 2 * time.Second

	// DefaultDrainWait bounds §1.5's "finishes in-flight jobs": a job
	// that cannot finish in 10s is abandoned, not waited out forever.
	DefaultDrainWait = 10 * time.Second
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
// every Notify poke, from the session's capacity goroutine (plus
// one immediate call from drainWatch's flip, §1.5). Required —
// §1.3 sends capacity on every heartbeat and on change, so a
// dialer with nothing to advertise is a misconfiguration, and Run
// says so instead of inventing content. Daemon main wires the
// engine supervisor's snapshot, which composes the supervisor's
// own facts with the GPU probe (#21). The frame it returns is
// §3-validated before it goes on the wire; a nil return skips
// that one advertisement with a log line. The session stamps
// queue.depth itself — the live job count lives where the session
// can read it under one lock.
//
// Heartbeat overrides welcome.heartbeat_s when positive. The wire
// value is whole seconds — right for production, useless for tests,
// which inject a sub-second override here. Zero honors the wire.
//
// Credentials is the node identity (§2). Set it and the dialer owns
// its identity: it links when nothing is stored (link.request →
// poll → link.granted → Save), and it discards a stored token the
// guildhall rejects, re-entering the flow instead of retrying a
// dead secret. Leave it nil and NodeID/Token are the manual pair —
// the phase-0 paste, kept exactly as it was.
//
// OnLinkPending displays the code a member approves from the CLI
// under their member token (called from the session goroutine; a nil
// callback logs the code at Info — it is human-facing, not a
// secret).
//
// Jobs executes one job.start: it runs on its own goroutine with a
// context canceled by job.cancel and by session death — a
// generation whose guildhall link is gone is abandoned (§1.4) and
// the engine request aborted with it. It emits stream.* messages
// minus their envelope; the session stamps mid/ts on send (the
// Capacity pattern). Nil rejects every job with reason "unwired" —
// the phase-0 honesty of a node without an engine.
//
// DrainWait bounds §1.5's draining shutdown: how long Drain lets
// in-flight jobs finish before the session closes anyway.
type Config struct {
	URL         string                // ws://<guildhall>/node
	NodeID      string                // hello's node_id (manual mode)
	Token       string                // phase-0 manual token (§2)
	Credentials Credentials           // node identity; nil = NodeID/Token pair
	Daemon      protocol.DaemonReport // hello's inventory
	// advertisement content; required — Run errors without it
	Capacity func() *protocol.Capacity
	Jobs     func(
		ctx context.Context,
		job *protocol.JobStart,
		emit func(protocol.Message),
	)
	// Paused reports whether the local-first pause authority has
	// paused this node (issue #22). Consulted twice, both on the
	// session's goroutines: every advertisement while it holds
	// carries state paused — §3's "the guildhall must not route
	// here", flipped within moments through the on-change poke —
	// and every job.start is rejected with reason "paused".
	// Between the authority's flip and the effects' bounded drain
	// the jobGate backstops the racing start. Nil = never paused.
	Paused func() bool

	// Catalog receives the guildhall's Book of Rates (#43, §4): every
	// catalog.update passes through it, signature check first — a
	// refused catalog returns an error and the previously accepted
	// one stays in force. The callback owns what acceptance means
	// downstream (main hands it verify.Store.SetCatalog, whose
	// verified set drives the engine gates). Nil = no verifier: the
	// catalog is refused by absence, and no model may verify — the
	// fail-closed shape (nothing loaded from an unverifiable
	// catalog, ever).
	Catalog func(version int, cat protocol.Catalog, signature string) error

	// Challenges answers one challenge.dispatch (#91, §9): the
	// guildhall's behavioral probe set for one model — logprob
	// captures and canary completions through the engine's OpenAI
	// surface, one challenge.result frame back. It runs on its own
	// goroutine with a context canceled by session death, and claims
	// the same pause gate a job claims: a paused or draining daemon
	// skips the set and the guildhall re-dispatches — local-first
	// covers challenge traffic too. A skipped set answers nothing;
	// silence is the refusal, and no rung is judged from it. Nil =
	// no runner wired: dispatches are ignored (the pre-challenge
	// daemon's shape, and the unwired honesty of jobs.Config).
	Challenges func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	)
	OnLinkPending func(code string) // display the §2 approval code
	// §2 poll cadence; default 2s
	LinkPollInterval time.Duration
	// Drain's in-flight bound; default 10s
	DrainWait time.Duration
	// first retry delay; default 1s
	MinBackoff time.Duration
	MaxBackoff time.Duration                     // retry cap; default 30s
	Jitter     func(time.Duration) time.Duration // full jitter by default
	// hello→welcome deadline; default 10s
	WelcomeWait time.Duration
	// overrides welcome.heartbeat_s (tests); 0 = wire value
	Heartbeat time.Duration
	// between outbound pings; default 20s
	PingInterval time.Duration
	// per-ping pong deadline; default PingInterval
	PingTimeout time.Duration
	// consecutive missed pings before redial; default 3
	MaxMisses int
	Now       func() time.Time // clock; default time.Now
	// default: discard (main installs one)
	Log *slog.Logger
}

// setDefaults completes the zero fields.
func (c *Config) setDefaults() {
	if c.DrainWait <= 0 {
		c.DrainWait = DefaultDrainWait
	}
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
	if c.LinkPollInterval <= 0 {
		c.LinkPollInterval = DefaultLinkPollInterval
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// Dialer maintains one guildhall connection: dial, hello (or the §2
// linking flow when no identity is stored), capacity on the
// heartbeat and on change (Notify), jobs as the guildhall routes
// them, and reconnect with backoff until the context is cancelled
// or Drain is called. Create with New; run with Run; drain with
// Drain; notify with Notify; read the node's own serving state with
// Serving (#55's status CLI).
type Dialer struct {
	cfg Config
	log *slog.Logger
	// resolved in New: Config.Credentials, or Static over NodeID/Token
	creds Credentials

	seq  atomic.Int64  // message ids for frames this dialer sends
	poke chan struct{} // Notify's handoff to the live session's capacity loop
	// Drain's handoff: closed once, watched by every session
	drainCh   chan struct{}
	drainOnce sync.Once
	gate      *jobGate // the pause path's job book (issue #22): hold, claim, drain

	cur atomic.Pointer[session] // the live hello'd session, nil between dials
}

// New builds a Dialer, completing cfg's zero values with the
// PROTOCOL.md-derived defaults.
func New(cfg Config) *Dialer {
	cfg.setDefaults()
	d := &Dialer{cfg: cfg, log: cfg.Log,
		poke: make(
			chan struct{},
			1,
		), drainCh: make(chan struct{}), gate: newJobGate()}
	if cfg.Credentials != nil {
		d.creds = cfg.Credentials
	} else {
		d.creds = Static{NodeID: cfg.NodeID, Token: cfg.Token}
	}
	return d
}

// Notify asks for an out-of-band advertisement. PROTOCOL.md §1.3
// sends capacity "every heartbeat_s and on change"; the heartbeat
// loop covers the first half, and this covers the second — the
// engine supervisor calls it when its snapshot flips (an unhealthy
// node reaches the guildhall within milliseconds instead of
// waiting out the heartbeat), and the session itself calls it when
// the queue crosses idle↔busy (#21: the depth is advertisement
// content). Non-blocking with a one-token buffer: notifies with no
// live session park one token that the next session's first
// advertisement drains, and notifies while one is pending coalesce.
// One extra frame at worst, never a lost flip. A linking session
// has no capacity loop to poke — the supervisor's flips wait for
// the authenticated session, which advertises its first capacity
// immediately.
func (d *Dialer) Notify() {
	select {
	case d.poke <- struct{}{}:
	default:
	}
}

// Propose sends one model.propose (§11, #119) on the live session:
// the member's draft catalog entry, measured on this machine. No
// live hello'd session drops the frame — the dialer proposes after
// every accepted catalog, so the next one carries the draft. A
// linking session is not the live session (cur only stores hello'd
// ones), so a draft never rides an unauthenticated link either.
func (d *Dialer) Propose(p *protocol.ModelPropose) error {
	s := d.cur.Load()
	if s == nil {
		return errNodeGone
	}
	return s.sendStamped(p)
}

// errNodeGone is Propose's answer when no live hello'd session
// carries frames right now — between dials, or while linking. The
// proposer drops the draft and waits for the next accepted catalog.
var errNodeGone = errors.New("no live guildhall session")

// nodeID names this dialer's identity for logs — "(linking)" while
// the §2 flow runs. Tokens never appear here.
func (d *Dialer) nodeID() string {
	if id, _, ok := d.creds.Current(); ok {
		return id
	}
	return "(linking)"
}

// Serving is the node's own serving state (#55): what the next
// capacity frame would carry, derived from the same sources
// advertise() reads in the same override order — the capacity
// callback's snapshot (state, loaded models), the session's live
// job count (the queue depth), draining, and the pause authority.
// One derivation, two skins: what `guild status` prints is what
// the guildhall's registry holds, never a second opinion about the
// node. Connected reports whether a hello'd session is up to carry
// it right now; a linking or redialing node reports its state with
// Connected false, which is the honest shape — the engine snapshot
// exists even when the guildhall cannot hear it. Unlike advertise,
// the answer is not §3-validated — a broken capacity callback's
// state is printed as the node's own word, not skipped.
type Serving struct {
	NodeID    string
	State     string
	Models    []string
	Depth     int
	Connected bool
}

// Serving reads the current state; see the type's doc. Safe from
// any goroutine — every source it reads is already goroutine-safe.
func (d *Dialer) Serving() Serving {
	sv := Serving{}
	if id, _, ok := d.creds.Current(); ok {
		sv.NodeID = id
	}
	// The callback is required at Run, but Serving is reachable
	// before Run validates it (a wired-but-not-run dialer) — and a
	// panic here would kill the daemon answering `guild status`.
	if d.cfg.Capacity != nil {
		if c := d.cfg.Capacity(); c != nil {
			sv.State = c.State
			sv.Models = make([]string, 0, len(c.Models))
			for _, m := range c.Models {
				sv.Models = append(sv.Models, m.ID)
			}
		}
	}
	s := d.cur.Load()
	sv.Connected = s != nil
	switch {
	case s != nil && s.draining.Load():
		sv.State = protocol.NodeStateDraining
	case d.cfg.Paused != nil && d.cfg.Paused():
		sv.State = protocol.NodeStatePaused
	}
	if s != nil {
		sv.Depth = s.jobDepth()
	}
	return sv
}

// Drain asks for a draining shutdown (§1.5): the live session
// advertises state draining — one immediate advertisement (§1.3's
// on-change half) and every cadence tick after — rejects new
// job.start frames, waits up to Config.DrainWait for in-flight jobs
// to finish, then closes. Run returns nil after the session ends
// instead of redialing; called between sessions, it just stops the
// redial loop. Idempotent.
func (d *Dialer) Drain() {
	d.drainOnce.Do(func() { close(d.drainCh) })
}

// drained reports whether Drain has been called.
func (d *Dialer) drained() bool {
	select {
	case <-d.drainCh:
		return true
	default:
		return false
	}
}

// PauseJobs is the pause authority's grip on the job path
// (issue #22): it holds the gate — every job.start that arrives
// after it is rejected with reason "paused" — and waits, bounded
// by timeout, for the in-flight jobs to finish. Clean means true;
// a drain that timed out leaves the jobs running and reports
// false (the pause effects continue — the bound exists so a
// wedged job cannot hold VRAM hostage). Safe from any goroutine;
// sessions come and go under reconnect, the gate does not.
func (d *Dialer) PauseJobs(timeout time.Duration) bool {
	d.gate.hold()
	ok := d.gate.wait(timeout)
	if !ok {
		d.log.Warn("pause drain timed out with jobs in flight",
			"node_id", d.nodeID())
	}
	return ok
}

// ResumeJobs opens the gate the pause held: job.start frames run
// again. The resume effects' first step — the node serves the
// moment its engine is back, not a heartbeat later.
func (d *Dialer) ResumeJobs() {
	d.gate.open()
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
// holds the daemon at the floor, which is bounded: with full jitter
// over [0, floor) the mean reconnect rate is twice the floor rate,
// and the floor is PROTOCOL.md's chosen minimum, jittered.
//
// Run returns ctx.Err() once cancelled, or a configuration error
// without retrying: an empty URL, a missing capacity source, or (in
// manual mode — no Credentials) an empty node id or token, can
// never succeed, so retrying it would only hide the misconfiguration.
// With Credentials set an absent identity is not an error: the
// dialer links (§2).
func (d *Dialer) Run(ctx context.Context) error {
	if d.cfg.URL == "" {
		return fmt.Errorf("dial: no guildhall URL configured")
	}
	// The advertisement content is as required as the URL: §1.3
	// sends capacity every heartbeat and on change, and the stub
	// that once stood here is gone (#21) — a dialer with no source
	// has nothing honest to advertise, so it says so instead of
	// inventing content or staying silent.
	if d.cfg.Capacity == nil {
		return fmt.Errorf(
			"dial: no capacity source configured (§1.3: every node advertises)",
		)
	}
	if d.cfg.Credentials == nil {
		if d.cfg.NodeID == "" {
			return fmt.Errorf("dial: no node id configured")
		}
		if d.cfg.Token == "" {
			return fmt.Errorf(
				"dial: no node token configured (phase-0 manual minting, PROTOCOL.md §2)",
			)
		}
	}

	failures := 0
	for {
		if d.drained() {
			// Drain while disconnected (or mid-backoff): nothing to
			// drain, nothing to advertise — just stop.
			return nil
		}
		ran, err := d.connect(ctx)
		if d.drained() {
			// The session drained itself out on Drain's signal — the
			// clean §1.5 exit, not an outage.
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures = d.nextFailureCount(failures, ran, err)
		wait := d.cfg.Jitter(d.backoff(failures))
		d.logRetry(failures, ran, err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.drainCh:
			return nil
		case <-time.After(wait):
		}
	}
}

// nextFailureCount folds one connect outcome into the backoff
// counter: a linking session that ended by design (§2 granted an
// identity — the next connection authenticates with it) resets to
// the floor as success; a connection that reached steady state
// resets to 1 (the guildhall proved itself reachable — a later drop
// is a fresh outage); anything else compounds.
func (d *Dialer) nextFailureCount(failures int, ran bool, err error) int {
	switch {
	case errors.Is(err, errLinked):
		return 0
	case ran:
		return 1
	default:
		return failures + 1
	}
}

// logRetry reports one retry decision: one Warn per fresh outage
// cycle (the operator-facing signal), Debug for the rest — a long
// outage must not spam the log. A linking session that ended by
// design is a Debug note, not an outage.
func (d *Dialer) logRetry(
	failures int,
	ran bool,
	err error,
	wait time.Duration,
) {
	switch {
	case errors.Is(err, errLinked):
		d.log.Debug("linking session complete; reconnecting to authenticate")
	case failures == 1:
		d.log.Warn("guildhall connection lost; retrying",
			"node_id", d.nodeID(), "err", err, "backoff", wait)
	default:
		d.log.Debug("guildhall connection attempt failed",
			"node_id", d.nodeID(), "failures", failures, "err", err)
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
// jitter" that decorrelates a cohort of serving nodes reconnecting after
// the same guildhall restart: without it, N serving nodes in lockstep
// exponential backoff stampede the listener at the same instants.
// Tests that need the deterministic schedule inject an identity
// function instead.
func fullJitter(b time.Duration) time.Duration {
	if b <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(b)))
}

// nextMID returns a message id for a frame this dialer sends: opaque
// and unique per sender is the envelope's whole requirement.
func (d *Dialer) nextMID() string {
	return "bd_" + strconv.FormatInt(d.seq.Add(1), 10)
}
