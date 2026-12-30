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
// Slots supplies the admission capacity (#381, per endpoint #403):
// one report, two halves. The pools half maps an endpoint key to
// how many jobs that endpoint runs at once — the engine's /slots
// answer when it speaks one, the configured parallel otherwise
// (#82). The models half maps model id to the endpoint key that
// model's jobs resolve to. The session pools its gate by endpoint
// key, so ids sharing an endpoint share one budget: counting per
// model would give every id behind one port the endpoint's whole
// count and over-admit together — the swap-on-demand shape. A
// burst for one model can spend only its own endpoint's count; the
// over-drive #381 exists to prevent stops at the endpoint.
//
// Three rulings inside that. The count is the /slots total, never
// the free count the advertisement carries: free already subtracts
// the node's own running jobs (the engine counts them busy), and a
// free-sized gate would settle at half capacity on an engine
// serving only guild traffic. A job whose model the report does not
// name claims from the largest pool — the old single-gate ruling,
// kept as the conservative floor — and a report with no pools
// closes the gate until the first healthy probe answers. The
// member's own local traffic is not admitted by this gate: it
// counts guild work only, and the engine's own queueing applies to
// everything else.
//
// startJob claims one permit from its model's endpoint's pool, and
// a challenge dispatch claims one from its dispatch's model's pool
// for its probe set; exhaustion answers §7's
// job.reject {"reason": "overloaded"} for the job (the gateway
// reroutes, and the reject is the node's confession for #276's
// ratio) and a silent skip for the challenge, which the scheduler
// re-dispatches. A claim's pool key travels with the job — the
// release returns the permit where it came from, never to whatever
// the mapping says by the time the job retires. Called once at
// session start (before the loops) and then from the capacity
// loop's goroutine at every advertisement, the same cadence as
// Capacity, so an engine restarted with a different slot count
// re-sizes its pool within a heartbeat. Both maps are consumed
// as immutable snapshots: the source builds fresh maps per call
// and never mutates one it has returned — the session stores them
// and reads them under its lock, on goroutines the source never
// sees. Daemon main wires the
// engine supervisor's Slots. Nil = no gate: every job.start runs,
// the pre-#381 shape. A negative count reads as zero — a broken
// source closes that pool, never opens it.
//
// Heartbeat overrides welcome.heartbeat_s when positive. The wire
// value is whole seconds — right for production, useless for tests,
// which inject a sub-second override here. Zero honors the wire.
//
// Credentials is the node identity — required. The dialer owns
// its identity: it hellos with what is stored, and it discards a
// stored token the guildhall rejects instead of retrying a dead
// secret — the mending act is `guild attach` (#242). With nothing
// stored yet (ok=false) the dialer warns and retries: the identity
// is pending attach, not a misconfiguration.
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
	Credentials Credentials           // node identity; required
	Daemon      protocol.DaemonReport // hello's inventory
	// advertisement content; required — Run errors without it
	Capacity func() *protocol.Capacity
	// admission capacity (#403): endpoint pools and each model's
	// endpoint; nil = no gate (the pre-#381 shape)
	Slots func() (pools map[string]int, models map[string]string)
	Jobs  func(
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

	// DropModel answers one model.drop (#473): a member delisted
	// the model, so the daemon drops it from its engine config and a
	// restart does not re-propose it. The callback runs on the
	// session's read goroutine and owns the config rewrite. It reports
	// whether the model actually left, and when it did not, why — the
	// config holds no such model, or the model was the config's last
	// and the config must stay bootable. An error is logged, never
	// fatal — the catalog update has already stopped the node
	// advertising and serving the model. The session logs exactly one
	// outcome line from this triple, so a kept model never also reads
	// as dropped. Nil = no config wired: directives are ignored (the
	// unwired honesty of the other optional callbacks).
	DropModel func(model string) (dropped bool, reason string, err error)

	// Challenges answers one challenge.dispatch (#91, §9): the
	// guildhall's behavioral probe set for one model — logprob
	// captures and canary completions through the engine's OpenAI
	// surface, one challenge.result frame back. It runs on its own
	// goroutine with a context canceled by session death, and claims
	// the same pause gate and capacity permit a job claims: a
	// paused, draining, or at-capacity daemon skips the set and the
	// guildhall re-dispatches — local-first covers challenge traffic
	// too. A skipped set answers nothing;
	// silence is the refusal, and no rung is judged from it. Nil =
	// no runner wired: dispatches are ignored (the pre-challenge
	// daemon's shape, and the unwired honesty of jobs.Config).
	Challenges func(
		ctx context.Context,
		d *protocol.ChallengeDispatch,
		emit func(protocol.Message),
	)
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
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
}

// Dialer maintains one guildhall connection: dial, hello, capacity
// on the heartbeat and on change (Notify), jobs as the guildhall
// routes them, and reconnect with backoff until the context is
// cancelled or Drain is called. Create with New; run with Run;
// drain with Drain; notify with Notify; read the node's own serving
// state with Serving (#55's status CLI).
type Dialer struct {
	cfg Config
	log *slog.Logger
	// resolved in New: always the configured Credentials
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
// PROTOCOL.md-derived defaults. Credentials is required to run; nil
// is accepted only while building — Run refuses to dial without it,
// and the status/log helpers report the unidentified shape instead
// of panicking. An identity "pending attach" is not nil: it is the
// state dir's File reporting ok=false.
func New(cfg Config) *Dialer {
	cfg.setDefaults()
	return &Dialer{cfg: cfg, log: cfg.Log, creds: cfg.Credentials,
		poke: make(
			chan struct{},
			1,
		), drainCh: make(chan struct{}), gate: newJobGate()}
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
// One extra frame at worst, never a lost flip.
func (d *Dialer) Notify() {
	select {
	case d.poke <- struct{}{}:
	default:
	}
}

// Propose sends one model.propose (§11, #119) on the live session:
// the member's draft catalog entry, measured on this machine. No
// live hello'd session drops the frame — the dialer proposes after
// every accepted catalog, so the next one carries the draft.
func (d *Dialer) Propose(p *protocol.ModelPropose) error {
	s := d.cur.Load()
	if s == nil {
		return errNodeGone
	}
	return s.sendStamped(p)
}

// errNodeGone is Propose's answer when no live hello'd session
// carries frames right now — between dials, or while redialing. The
// proposer drops the draft and waits for the next accepted catalog.
var errNodeGone = errors.New("no live guildhall session")

func (d *Dialer) nodeID() string {
	if d.creds == nil {
		return "(unidentified)"
	}
	if id, _, ok := d.creds.Current(); ok {
		return id
	}
	return "(unidentified)"
}

// Serving is the node's own serving state (#55): what the next
// capacity frame would carry, derived from the same sources
// advertise() reads in the same override order — the capacity
// callback's snapshot (state, loaded models), the session's live
// job count (the queue depth), draining, and the pause authority.
// One derivation, two skins: what `guild status` prints is what
// the guildhall's registry holds, never a second opinion about the
// node. Connected reports whether a hello'd session is up to carry
// it right now; a redialing node reports its state with
// Connected false, which is the honest shape — the engine snapshot
// exists even when the guildhall cannot hear it. Unlike advertise,
// the answer is not §3-validated — a broken capacity callback's
// state is printed as the node's own word, not skipped.
type Serving struct {
	NodeID string
	State  string
	Models []string
	// Rungs is each model's assurance rung, parallel to Models:
	// the same word the capacity frame carries, read through
	// EffectiveAssurance (a slot that claims no rung is
	// hash-verified, §3's consumer rule). #481: the declared lane
	// stays visible — `guild status` prints the rung, never a
	// silent lane change.
	Rungs     []string
	Depth     int
	Connected bool
}

// Serving reads the current state; see the type's doc. Safe from
// any goroutine — every source it reads is already goroutine-safe.
func (d *Dialer) Serving() Serving {
	sv := Serving{}
	if d.creds != nil {
		if id, _, ok := d.creds.Current(); ok {
			sv.NodeID = id
		}
	}
	// The callback is required at Run, but Serving is reachable
	// before Run validates it (a wired-but-not-run dialer) — and a
	// panic here would kill the daemon answering `guild status`.
	if d.cfg.Capacity != nil {
		if c := d.cfg.Capacity(); c != nil {
			sv.State = c.State
			sv.Models = make([]string, 0, len(c.Models))
			sv.Rungs = make([]string, 0, len(c.Models))
			for _, m := range c.Models {
				sv.Models = append(sv.Models, m.ID)
				sv.Rungs = append(sv.Rungs, m.EffectiveAssurance())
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
// without retrying: an empty URL, a missing capacity source, or
// nil Credentials can never succeed, so retrying it would only
// hide the misconfiguration. Credentials set but reporting no
// stored identity (ok=false) is not an error: the identity is
// pending attach, and the dialer retries with a warning until
// `guild attach` mints one.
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
		return fmt.Errorf(
			"dial: no credentials configured (the state dir's node.json)")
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
		failures = d.nextFailureCount(failures, ran)
		wait := d.cfg.Jitter(d.backoff(failures))
		d.logRetry(failures, err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-d.drainCh:
			return nil
		case <-time.After(wait):
		}
	}
}

func (d *Dialer) nextFailureCount(failures int, ran bool) int {
	if ran {
		return 1
	}
	return failures + 1
}

func (d *Dialer) logRetry(
	failures int,
	err error,
	wait time.Duration,
) {
	switch failures {
	case 1:
		if _, _, ok := d.creds.Current(); !ok {
			d.log.Warn("no node identity stored; run `guild attach`",
				"backoff", wait)
			return
		}
		d.log.Warn("guildhall connection lost; retrying",
			"node_id", d.nodeID(), "err", err, "backoff", wait)
	default:
		d.log.Debug("guildhall connection attempt failed",
			"node_id", d.nodeID(), "failures", failures, "err", err)
	}
}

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

func (d *Dialer) nextMID() string {
	return "bd_" + strconv.FormatInt(d.seq.Add(1), 10)
}
