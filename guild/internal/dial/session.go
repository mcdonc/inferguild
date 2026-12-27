package dial

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

// session is one guildhall connection from dial to close. The
// handshake's outcome decides Run's backoff bookkeeping (connect
// reports whether steady state was reached), and the loops after it
// — capacity, ping, read, drain watch — all stop on the session
// context, which cleanup cancels exactly once per session.
type session struct {
	d    *Dialer
	conn *websocket.Conn
	// capacity cadence: welcome.heartbeat_s, or Config's override
	heartbeat time.Duration
	nodeID    string // hello's node_id
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once

	// Job state. draining flips on Drain (§1.5): every advertisement
	// after it says draining, every job.start is rejected. jobs maps a
	// job id to its claim — the cancel and the endpoint pool its
	// permit was claimed from; inflight counts running handlers, which
	// Drain waits on (bounded by Config.DrainWait). jobsMu makes the
	// flip and the reject-check-then-Add pair atomic: a job either
	// completes its critical section before the flip (counted before
	// drainWatch's Wait) or sees draining and is rejected — no Add
	// can land after a Wait began (Go's WaitGroup rule), and §1.5's
	// "finishes in-flight jobs" holds. Both held by one lock.
	draining atomic.Bool
	// rejectWarned tracks the advertisement validator's log level:
	// one Error when a bad streak starts, Debug while it continues
	// (a callback stuck returning garbage must not fill the log
	// every heartbeat), false again once a frame passes. Atomic
	// because drainWatch and the capacity loop can advertise
	// concurrently.
	rejectWarned atomic.Bool
	jobsMu       sync.Mutex
	jobs         map[string]jobClaim
	inflight     sync.WaitGroup

	// The capacity semaphore (§7's overloaded path, #381, pooled
	// per endpoint #403): slotPools holds one pool per endpoint key,
	// slotModels resolves a model to its endpoint. Both come from
	// Config.Slots and are refreshed at every advertisement — an
	// engine restarted with a different slot count re-sizes its pool
	// within a heartbeat. A shrink below a pool's used count
	// rejects new jobs until the running ones finish; nothing is
	// cancelled. jobsMu guards the pools, the resolution, and the
	// claims: the claim rides the critical section that registers
	// the job, the release the deferred cleanup that retires it. A
	// cancelled job holds its permit until its handler returns, so
	// the count a pool sees is engine work in flight, not tracked
	// jobs. An unwired Config.Slots (nil) claims nothing — the
	// pre-#381 shape a config without Slots keeps.
	slotPools  map[string]*slotPool
	slotModels map[string]string
}

// rejectedError is a session-level error frame the guildhall sent in
// the handshake (§7): unsupported_version or auth_failed. The dialer
// retries on the backoff schedule either way — the operator's fix
// lives in config (protocol version, token minting), not in retry
// speed — but the code deserves its own log line on the way out.
type rejectedError struct {
	code    string
	message string
}

func (e *rejectedError) Error() string {
	return "guildhall rejected hello: " + e.code + ": " + e.message
}

func (d *Dialer) connect(ctx context.Context) (ran bool, err error) {
	// Dial's ctx bounds the HTTP handshake; the connection itself is
	// torn down by the session's own machinery — Read(s.ctx) aborts
	// when the run is cancelled, and cleanup's CloseNow unblocks
	// anything wedged — so a cancelled run tears the session down
	// wherever it is, dial included.
	dctx, dcancel := context.WithCancel(ctx)
	defer dcancel()

	conn, _, err := websocket.Dial(dctx, d.cfg.URL, nil)
	if err != nil {
		return false, err
	}
	// The inbound frame budget is the guild's, not coder/websocket's
	// 32 KiB default: a §9-legal challenge dispatch (prompts are only
	// frame-bounded) or a full catalog snapshot rides a bigger frame,
	// and a read past the default closes the connection with
	// message-too-big — session death, redial, and the same dispatch
	// killing the next session too. The hub reads at the same limit,
	// so the two directions share the one budget.
	conn.SetReadLimit(protocol.MaxFrameBytes)
	s := &session{d: d, conn: conn, jobs: make(map[string]jobClaim)}
	s.ctx, s.cancel = context.WithCancel(dctx)
	defer s.cleanup()
	ran, err = s.run() // both are this function's named returns
	var re *rejectedError
	if errors.As(err, &re) && re.code == protocol.CodeAuthFailed &&
		d.cfg.Credentials != nil {
		// A stored token the guildhall rejects is a spent identity:
		// discard it (the row is gone or replaced on the hall's side;
		// re-helloing with it is an auth-fail retry loop), and say
		// what mends it — attach mints a fresh one (#242).
		if cerr := d.creds.Clear(); cerr != nil {
			d.log.Error("discarding rejected node token failed", "err", cerr)
		} else {
			d.log.Info(
				"stored node token rejected; discarded — run " +
					"`guild attach` to mint a new one")
		}
	}
	return ran, err
}

// run drives one session: handshake, then the steady-state loops.
// The handshake's outcome is the return's first value (see
// connect). readLoop blocks; the capacity and ping loops run beside
// it and exit through the session context, which readLoop's return
// cancels via cleanup — or they kill the connection themselves
// (missed pings), which unblocks readLoop. Whatever ends first,
// cleanup runs once.
func (s *session) run() (handshakeOK bool, err error) {
	if err := s.handshake(); err != nil {
		s.d.log.Debug("guildhall handshake failed",
			"node_id", s.d.nodeID(), "err", err)
		return false, err
	}
	// The handshake's frames are out and the guildhall has this node
	// registered: the session is the dialer's live one — Serving
	// reads its job book for the status CLI (#55). connect runs one
	// session at a time, so the swap cannot race a successor.
	s.d.cur.Store(s)
	s.d.log.Info("guildhall connected",
		"node_id", s.nodeID, "url", s.d.cfg.URL,
		"heartbeat_s", s.heartbeat)
	// Size the gate before any frame can carry a job. The guildhall
	// can hold a prior session's advertisement and dispatch on it
	// the moment welcome lands, so a job.start that beats the
	// capacity loop's first refresh would meet a closed (zero) gate
	// and confess an overload the node does not have.
	s.refreshSlots()
	go s.capacityLoop()
	go s.pingLoop()
	go s.drainWatch()
	return true, s.readLoop()
}

func (s *session) handshake() error {
	nodeID, token, ok := s.d.creds.Current()
	if !ok {
		// Nothing stored: there is no identity to hello with. The
		// device flow that once mended this (§2, #158) is retired
		// (#242) — a node is minted by `guild attach`, never by the
		// dialer. Refuse here, loudly, instead of dialing forever.
		return errors.New(
			"no node identity stored — run `guild attach` to mint one " +
				"(the device flow is retired, #242)",
		)
	}
	s.nodeID = nodeID
	hello := &protocol.Hello{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeHello,
			MID:  s.d.nextMID(),
			TS:   s.d.cfg.Now().UTC(),
		},
		NodeID: nodeID,
		Token:  token,
		Daemon: s.d.cfg.Daemon,
	}
	if err := s.send(hello); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(s.ctx, s.d.cfg.WelcomeWait)
	defer cancel()
	typ, b, err := s.conn.Read(ctx)
	if err != nil {
		return err
	}
	return s.decodeWelcome(typ, b)
}

func (s *session) decodeWelcome(typ websocket.MessageType, b []byte) error {
	if typ != websocket.MessageText {
		return errors.New("guildhall's reply is not a text frame")
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		return errors.New("guildhall's reply is not a valid message")
	}
	switch m := msg.(type) {
	case *protocol.Welcome:
		if !protocol.AcceptsVersion(m.V) {
			return errors.New("guildhall speaks a protocol version this daemon cannot")
		}
		if m.HeartbeatS <= 0 {
			return errors.New("welcome without a heartbeat_s; cannot advertise capacity")
		}
		if m.HeartbeatS > maxHeartbeatS {
			// The bound runs before the multiplication: a heartbeat near
			// math.MaxInt seconds wraps the time.Duration arithmetic
			// negative, and NewTicker panics on non-positive intervals —
			// in this session's goroutine, killing the whole process. A
			// day is already nonsense for a heartbeat; past it the
			// welcome is broken, and a broken guildhall gets a retry,
			// not a crash.
			return fmt.Errorf("welcome heartbeat_s=%d is not sane (max %d)",
				m.HeartbeatS, maxHeartbeatS)
		}
		s.heartbeat = time.Duration(m.HeartbeatS) * time.Second
		if h := s.d.cfg.Heartbeat; h > 0 {
			s.heartbeat = h // test override: sub-second cadence
		}
		return nil
	case *protocol.Error:
		return &rejectedError{code: m.Code, message: m.Message}
	default:
		return errors.New("guildhall's first frame is not welcome")
	}
}

func (s *session) readLoop() error {
	for {
		typ, b, err := s.conn.Read(s.ctx)
		if err != nil {
			if s.ctx.Err() != nil {
				// Shutdown, not the guildhall's failure: the run is
				// ending and Run returns without logging this.
				return s.ctx.Err()
			}
			return err
		}
		if typ != websocket.MessageText {
			s.d.log.Debug("guildhall sent a binary frame; ignoring")
			continue
		}
		msg, err := protocol.Decode(b)
		if err != nil {
			// Logged, not fatal (issue #12): the hub keeps its side
			// alive through a bad frame; this side survives one too.
			s.d.log.Warn("guildhall sent a bad frame; ignoring", "err", err)
			continue
		}
		s.handle(msg)
	}
}

func (s *session) handle(msg protocol.Message) {
	switch m := msg.(type) {
	case *protocol.Error:
		s.d.log.Warn("guildhall error", "code", m.Code, "message", m.Message)
	case *protocol.JobStart:
		s.startJob(m)
	case *protocol.JobCancel:
		s.cancelJob(m.Job)
	case *protocol.ChallengeDispatch:
		s.challenge(m)
	case *protocol.CatalogUpdate:
		s.catalog(m)
	default:
	}
}

func (s *session) catalog(m *protocol.CatalogUpdate) {
	if s.d.cfg.Catalog == nil {
		s.d.log.Warn(
			"catalog update refused; no verifier wired — no model may load",
			"catalog_version",
			m.CatalogVersion,
			"models",
			len(m.Catalog.Models),
		)
		return
	}
	if err := s.d.cfg.Catalog(
		m.CatalogVersion,
		m.Catalog,
		m.Signature,
	); err != nil {
		s.d.log.Warn(
			"catalog update refused",
			"catalog_version",
			m.CatalogVersion,
			"models",
			len(m.Catalog.Models),
			"err",
			err,
		)
	}
}

func (s *session) challenge(d *protocol.ChallengeDispatch) {
	if s.d.cfg.Challenges == nil {
		s.d.log.Debug("challenge dispatch ignored; no runner wired",
			"challenge", d.Challenge, "model", d.Model)
		return
	}
	s.jobsMu.Lock()
	reason := s.challengeRefused()
	if reason == "" && !s.d.gate.claim() {
		// the flip landed between Paused() and here (issue #22's gate)
		reason = "paused"
	}
	var pool string
	if reason == "" {
		var ok bool
		if pool, ok = s.claimSlotLocked(d.Model); !ok {
			// The same admission a job claims (#381, per endpoint
			// #403): a probe set is engine work too, and an
			// endpoint at its advertised slots sends no request past
			// the gate. The pause gate's claim goes back — the set
			// never ran.
			s.d.gate.release()
			reason = protocol.CodeOverloaded
		}
	}
	if reason == "" {
		s.inflight.Add(1) // the drain wait counts this set, as it counts a job
	}
	s.jobsMu.Unlock()
	if reason != "" {
		s.d.log.Info(
			"challenge skipped",
			"challenge",
			d.Challenge,
			"model",
			d.Model,
			"reason",
			reason,
		)
		return
	}
	cctx, cancel := context.WithCancel(s.ctx)
	go func() {
		defer s.d.gate.release()
		defer s.inflight.Done()
		defer cancel()
		defer s.releaseSlot(pool)
		s.d.cfg.Challenges(cctx, d, func(m protocol.Message) {
			if err := s.sendStamped(m); err != nil {
				s.d.log.Debug("challenge result send failed",
					"challenge", d.Challenge, "err", err)
			}
		})
	}()
}

func (s *session) challengeRefused() string {
	if s.draining.Load() {
		return "draining"
	}
	if s.d.cfg.Paused != nil && s.d.cfg.Paused() {
		return "paused"
	}
	return ""
}

// startJob runs one job on its own goroutine (§5): the handler gets
// a context canceled by job.cancel and by session death, and emits
// stream.* frames the session stamps and sends. A daemon that is
// draining — or paused (issue #22), or was never wired with a Jobs
// handler — rejects the job instead; so does an endpoint whose
// admission pool is spent, with §7's overloaded (#381, per endpoint
// #403): the claim lands on the pool the job's model resolves to,
// job-level, never session-level (§7).
//
// The reject-check, the permit claim, and the WaitGroup Add ride
// one jobsMu critical section with drainWatch's flip-and-Wait: the
// Add must not land after a Wait already returned (Go's WaitGroup
// rule — violation panics and kills the daemon), and a job that
// slips past a drain in progress would be cancelled out from under
// §1.5's "finishes in-flight jobs". One lock, both sides —
// hub.track's done.Add pattern, replicated. The pause gate's claim
// is the same pair against PauseJobs: a job that raced the
// authority's flip is rejected here, and one that claimed before
// the hold is counted for the bounded wait. The permit claim joins
// the same section for its own pairing — claimed at registration,
// released at the handler's return, its pool key traveling with the
// job — and a burst beyond the endpoint's slots is refused here,
// not fired at the engine to become its 429 (#379). A job rejected
// for capacity returns the pause gate's claim: the job never ran,
// and the pause drain must not wait on it.
func (s *session) startJob(job *protocol.JobStart) {
	s.jobsMu.Lock()
	reason := s.rejectReason()
	if reason == "" && !s.d.gate.claim() {
		// the flip landed between Paused() and here (issue #22's gate)
		reason = "paused"
	}
	var pool string
	if reason == "" {
		var ok bool
		if pool, ok = s.claimSlotLocked(job.Model); !ok {
			// §7's overloaded (#381, per endpoint #403): the endpoint
			// is at its advertised capacity, and the gateway reroutes
			// this job.
			s.d.gate.release()
			reason = protocol.CodeOverloaded
		}
	}
	if reason != "" {
		s.jobsMu.Unlock()
		s.d.log.Warn("job rejected",
			"job", job.Job, "model", job.Model, "reason", reason)
		if err := s.sendStamped(
			&protocol.JobReject{Job: job.Job, Reason: reason},
		); err != nil {
			s.d.log.Debug("job reject send failed",
				"job", job.Job, "err", err)
		}
		return
	}
	jctx, cancel := context.WithCancel(s.ctx)
	claim := jobClaim{cancel: cancel, endpoint: pool}
	s.jobs[job.Job] = claim
	s.inflight.Add(1)
	// §1.3's on-change half, generalized to the queue (#21): a
	// node crossing idle→busy is new advertisement content — the
	// registry's queue.depth moves — and it must not wait out the
	// heartbeat to reach the guildhall.
	busy := len(s.jobs) == 1
	s.jobsMu.Unlock()
	// The claimed pool is the session's own knowledge; the runner's
	// "job started" line cannot carry it. Unwired Slots leaves the
	// endpoint empty and the line without the attribute.
	admit := []any{"job", job.Job, "model", job.Model}
	if claim.endpoint != "" {
		admit = append(admit, "endpoint", claim.endpoint)
	}
	s.d.log.Info("job admitted", admit...)
	if busy {
		s.d.Notify()
	}
	go func() {
		defer s.d.gate.release()
		defer s.inflight.Done()
		defer func() {
			s.jobsMu.Lock()
			delete(s.jobs, job.Job)
			s.releaseSlotLocked(claim.endpoint)
			idle := len(s.jobs) == 0
			s.jobsMu.Unlock()
			if idle {
				s.d.Notify()
			}
		}()
		s.d.cfg.Jobs(jctx, job, func(m protocol.Message) {
			if err := s.sendStamped(m); err != nil {
				s.d.log.Debug("job event send failed",
					"job", job.Job, "err", err)
			}
		})
	}()
}

func (s *session) rejectReason() string {
	if s.draining.Load() {
		return "draining"
	}
	if s.d.cfg.Paused != nil && s.d.cfg.Paused() {
		return "paused"
	}
	if s.d.cfg.Jobs == nil {
		return "unwired"
	}
	return ""
}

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

func (s *session) cancelJob(jobID string) {
	s.jobsMu.Lock()
	claim, ok := s.jobs[jobID]
	if ok {
		delete(s.jobs, jobID)
	}
	s.jobsMu.Unlock()
	if ok {
		claim.cancel()
	}
}

func (s *session) sendStamped(m protocol.Message) error {
	env := protocol.Envelope{
		V:   protocol.Version,
		MID: s.d.nextMID(),
		TS:  s.d.cfg.Now().UTC(),
	}
	switch v := m.(type) {
	case *protocol.StreamDelta:
		env.Type = protocol.TypeStreamDelta
		v.Envelope = env
	case *protocol.StreamDone:
		env.Type = protocol.TypeStreamDone
		v.Envelope = env
	case *protocol.StreamError:
		env.Type = protocol.TypeStreamError
		v.Envelope = env
	case *protocol.JobReject:
		env.Type = protocol.TypeJobReject
		v.Envelope = env
	case *protocol.ChallengeResult:
		env.Type = protocol.TypeChallengeResult
		v.Envelope = env
	case *protocol.ModelPropose:
		env.Type = protocol.TypeModelPropose
		v.Envelope = env
	default:
		return fmt.Errorf(
			"dial: handler emitted %T; want stream.*, job.reject, "+
				"challenge.result, or model.propose",
			m,
		)
	}
	return s.send(m)
}

func (s *session) drainWatch() {
	select {
	case <-s.ctx.Done():
		return
	case <-s.d.drainCh:
	}
	s.jobsMu.Lock()
	s.draining.Store(true)
	s.jobsMu.Unlock()
	s.advertise()
	finished := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(finished)
	}()
	timer := time.NewTimer(s.d.cfg.DrainWait)
	defer timer.Stop()
	select {
	case <-finished:
	case <-timer.C:
		s.d.log.Warn("drain timed out with jobs in flight; closing",
			"node_id", s.d.nodeID())
	}
	s.cancel()
}

// capacityLoop is §3's cadence: one advertisement immediately after
// welcome — the registry's state and last-seen start with it — then
// one every heartbeat_s, plus one per Notify poke (§1.3's "and on
// change" half). The content comes from Config.Capacity, called on
// this goroutine alone; the envelope (mid, ts) is stamped per send.
// A write failure means the connection is gone; the read loop
// observes it too, and cleanup cancels this loop.
func (s *session) capacityLoop() {
	ticker := time.NewTicker(s.heartbeat)
	defer ticker.Stop()
	for {
		s.refreshSlots()
		s.advertise()
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		case <-s.d.poke:
			// An out-of-band advertisement the supervisor asked for
			// (Dialer.Notify); the loop's next iteration sends it.
		}
	}
}

func (s *session) advertise() {
	c := s.d.cfg.Capacity()
	if c == nil {
		s.d.log.Warn("capacity callback returned nil; advertisement skipped",
			"node_id", s.d.nodeID())
		return
	}
	frame := *c
	switch {
	case s.draining.Load():
		// Draining overrides the advertised state (§1.5): a node
		// that is shutting down says so, whatever the underlying
		// callback claims.
		frame.State = protocol.NodeStateDraining
	case s.d.cfg.Paused != nil && s.d.cfg.Paused():
		// Paused overrides it too (issue #22, §3's local-first
		// guarantee): the authority flipped, and the advertisement
		// says paused within moments — before the effects' bounded
		// drain finishes and before the supervisor's snapshot
		// catches up, the callback may still claim active. The
		// guildhall must not route here.
		frame.State = protocol.NodeStatePaused
	}
	// The session owns the queue's depth: its job map is where the
	// count and the crossing detection share one lock, so a
	// crossing-poked frame can never carry the pre-crossing depth
	// (the runner's own counter would — it is incremented on the
	// job's goroutine, after the poke). The callback's Queue is
	// replaced, the way draining replaces State.
	frame.Queue = protocol.QueueReport{Depth: s.jobDepth()}
	frame.Envelope = protocol.Envelope{
		V:    protocol.Version,
		Type: protocol.TypeCapacity,
		MID:  s.d.nextMID(),
		TS:   s.d.cfg.Now().UTC(),
	}
	// The callback is pluggable, so its output is §3-checked at the
	// wire's edge — against the same value policy the hub enforces
	// on arrival: a frame that cannot be routed on — an unknown
	// state, a memory model outside §3, a body the hub would drop at
	// its read limit — is skipped, never sent. One Error per fresh
	// bad streak, Debug for the repeats (a callback stuck returning
	// garbage must not fill the log every heartbeat), reset when a
	// frame passes.
	if err := validateCapacity(&frame); err != nil {
		if s.rejectWarned.CompareAndSwap(false, true) {
			s.d.log.Error("capacity frame rejected; advertisement skipped",
				"node_id", s.d.nodeID(), "err", err)
		} else {
			s.d.log.Debug("capacity frame rejected; advertisement skipped",
				"node_id", s.d.nodeID(), "err", err)
		}
		return
	}
	s.rejectWarned.Store(false)
	if err := s.send(&frame); err != nil {
		s.d.log.Debug(
			"capacity send failed",
			"node_id",
			s.d.nodeID(),
			"err",
			err,
		)
	}
}

// jobDepth reports how many jobs this session is running now —
// §3's queue.depth, read under the same lock that guards the map
// the crossing detection watches.
func (s *session) jobDepth() int {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	return len(s.jobs)
}

// maxCapacityFrame is one advertisement's byte budget: the hub's
// default read limit (protocol.MaxFrameBytes — the job events' cap
// carries the same number, so the three cannot drift). A frame over
// it fails the connection at a default-configured guildhall (the
// hub cannot bad_message-reply to bytes it was not given), so the
// dialer never sends one.
const maxCapacityFrame = protocol.MaxFrameBytes

func validateCapacity(c *protocol.Capacity) error {
	switch c.State {
	case protocol.NodeStateActive, protocol.NodeStatePaused,
		protocol.NodeStateDraining, protocol.NodeStateUnhealthy:
	default:
		return fmt.Errorf("state %q is not one of §3's four", c.State)
	}
	switch c.GPU.MemoryModel {
	case "", protocol.MemoryModelDiscrete, protocol.MemoryModelUnified:
	default:
		return fmt.Errorf(
			"gpu.memory_model %q is not one of §3's",
			c.GPU.MemoryModel,
		)
	}
	switch c.Engine.Mode {
	case "", protocol.EngineModeAttached:
	default:
		return fmt.Errorf("engine.mode %q is not one of §3's", c.Engine.Mode)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if len(b) > maxCapacityFrame {
		return fmt.Errorf(
			"frame is %d bytes; the hub reads at most %d",
			len(b),
			maxCapacityFrame,
		)
	}
	return nil
}

// pingLoop is liveness in the outbound direction (doc.go): a native
// WebSocket ping every interval, MaxMisses consecutive failures →
// the connection is half-open, close and let the read loop end the
// session. Ping blocks until the guildhall's pong is read — by this
// session's readLoop, which is always reading — so a pong means the
// whole path is alive in both directions. A ping that fails because
// the session is ending is not a miss.
func (s *session) pingLoop() {
	ticker := time.NewTicker(s.d.cfg.PingInterval)
	defer ticker.Stop()
	misses := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(s.ctx, s.d.cfg.PingTimeout)
			err := s.conn.Ping(pctx)
			cancel()
			if err == nil {
				misses = 0
				continue
			}
			if s.ctx.Err() != nil {
				return
			}
			misses++
			if misses >= s.d.cfg.MaxMisses {
				s.d.log.Warn("guildhall unreachable: missed pings",
					"node_id", s.d.nodeID(), "misses", misses)
				// CloseNow: a guildhall that has not ponged in three
				// intervals will not finish a close handshake either.
				s.conn.CloseNow()
				return
			}
		}
	}
}

func (s *session) send(msg protocol.Message) error {
	b, err := protocol.Marshal(msg)
	if err != nil {
		return err
	}
	return s.conn.Write(s.ctx, websocket.MessageText, b)
}

func (s *session) cleanup() {
	s.d.cur.CompareAndSwap(s, nil)
	s.closeOnce.Do(func() {
		s.cancel()
		s.conn.CloseNow()
	})
}
