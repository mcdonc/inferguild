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
	nodeID    string // hello's node_id ("" while linking)
	// set by a §2 linkHandshake; poll loop runs instead of capacity
	linking bool
	// the current pending code — changes when the hub re-mints
	linkCode string
	// set when link.granted is stored: run returns errLinked
	linked    bool
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once

	// Job state. draining flips on Drain (§1.5): every advertisement
	// after it says draining, every job.start is rejected. jobs maps a
	// job id to its cancel; inflight counts running handlers, which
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
	jobs         map[string]context.CancelFunc
	inflight     sync.WaitGroup
}

// errLinked marks a session that ended because the §2 device flow
// granted this node an identity. Run treats it as success — no Warn,
// backoff at the floor — and the next connection authenticates with
// hello.
var errLinked = errors.New("node linked; reconnecting to authenticate")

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

// connect dials, runs the session to its end, and reports whether
// the handshake completed — the success signal for Run's backoff
// reset. Dial and handshake failures return ran=false, so the
// backoff compounds (a rejected hello is retried on the same
// schedule, not faster); a session that welcomed and then died
// returns ran=true with the death's error.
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
	s := &session{d: d, conn: conn, jobs: make(map[string]context.CancelFunc)}
	s.ctx, s.cancel = context.WithCancel(dctx)
	defer s.cleanup()
	ran, err = s.run() // both are this function's named returns
	var re *rejectedError
	if errors.As(err, &re) && re.code == protocol.CodeAuthFailed &&
		d.cfg.Credentials != nil {
		// A stored token the guildhall rejects is a spent identity:
		// discard it and link again (§2 — "a node that has never
		// been linked — or whose token was revoked"), not an
		// auth-fail retry loop. The manual pair is exempt: the
		// operator owns that fix, and Static.Clear would be a lie.
		if cerr := d.creds.Clear(); cerr != nil {
			d.log.Error("discarding rejected node token failed", "err", cerr)
		} else {
			d.log.Info("stored node token rejected; re-entering linking")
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
	if s.linking {
		// §2: poll until a member approves. The hub closes the
		// session after link.granted; readLoop's end is the signal
		// to reconnect and hello. linked beats the read error: a
		// session that stored its grant ended by design, whatever
		// the close code said.
		go s.linkPollLoop()
		go s.pingLoop()
		err := s.readLoop()
		if s.linked {
			return true, errLinked
		}
		return true, err
	}
	// The handshake's frames are out and the guildhall has this node
	// registered: the session is the dialer's live one — Serving
	// reads its job book for the status CLI (#55). connect runs one
	// session at a time, so the swap cannot race a successor.
	s.d.cur.Store(s)
	s.d.log.Info("guildhall connected",
		"node_id", s.nodeID, "url", s.d.cfg.URL,
		"heartbeat_s", s.heartbeat)
	go s.capacityLoop()
	go s.pingLoop()
	go s.drainWatch()
	return true, s.readLoop()
}

// handshake performs PROTOCOL.md §1 from the beadle's side: send
// hello, read welcome. The guildhall's rejection — error{
// unsupported_version | auth_failed} then close — is returned as a
// rejectedError so Run can log the code; a welcome at a version the
// beadle cannot speak is the mirror of the guildhall's own N−1
// check (a v2 welcome to a v1 beadle is a protocol violation on the
// guildhall's side, but the beadle's remedy is the same: refuse,
// close, retry).
func (s *session) handshake() error {
	nodeID, token, ok := s.d.creds.Current()
	if !ok {
		// Nothing stored: the §2 device flow, not hello (a first-time
		// node, or one whose token was discarded after auth_failed).
		return s.linkHandshake()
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

// linkHandshake is the beadle's half of §2: send link.request, read
// link.pending (the code and URL a member approves), and mark the
// session linking — the poll loop and the granted handling in
// handle take it from there.
func (s *session) linkHandshake() error {
	if err := s.send(&protocol.LinkRequest{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeLinkRequest,
			MID:  s.d.nextMID(),
			TS:   s.d.cfg.Now().UTC(),
		},
	}); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(s.ctx, s.d.cfg.WelcomeWait)
	defer cancel()
	typ, b, err := s.conn.Read(ctx)
	if err != nil {
		return err
	}
	return s.decodeLinkPending(typ, b)
}

// decodeLinkPending validates the guildhall's reply to
// link.request: text, decodable, link.pending, at an acceptable
// version, with a code and URL to show. The code is recorded for
// re-mint detection (a later link.pending with a different code
// re-displays); an error frame decodes to its code like a rejected
// hello.
func (s *session) decodeLinkPending(typ websocket.MessageType, b []byte) error {
	if typ != websocket.MessageText {
		return errors.New("guildhall's reply is not a text frame")
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		return errors.New("guildhall's reply is not a valid message")
	}
	switch m := msg.(type) {
	case *protocol.LinkPending:
		if !protocol.AcceptsVersion(m.V) {
			return errors.New("guildhall speaks a protocol version this beadle cannot")
		}
		if m.Code == "" || m.URL == "" {
			return errors.New("link.pending without a code or URL")
		}
		s.linking = true
		s.linkCode = m.Code
		s.notifyLink(m.Code, m.URL)
		return nil
	case *protocol.Error:
		return &rejectedError{code: m.Code, message: m.Message}
	default:
		return errors.New("guildhall's reply to link.request is not link.pending")
	}
}

// notifyLink shows the approval code and URL — the member's action
// item. Codes and URLs are human-facing, not secrets; OnLinkPending
// installs a custom display (beadle main prints it plainly).
func (s *session) notifyLink(code, url string) {
	if s.d.cfg.OnLinkPending != nil {
		s.d.cfg.OnLinkPending(code, url)
		return
	}
	s.d.log.Info("link this node; a member approves at",
		"code", code, "url", url)
}

// linkPollLoop is §2's cadence: one link.poll every
// LinkPollInterval while the session links. Replies arrive in
// readLoop and dispatch from handle; this loop only sends.
func (s *session) linkPollLoop() {
	ticker := time.NewTicker(s.d.cfg.LinkPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			if err := s.send(&protocol.LinkPoll{
				Envelope: protocol.Envelope{
					V:    protocol.Version,
					Type: protocol.TypeLinkPoll,
					MID:  s.d.nextMID(),
					TS:   s.d.cfg.Now().UTC(),
				},
			}); err != nil {
				s.d.log.Debug("link.poll send failed", "err", err)
				return
			}
		}
	}
}

// decodeWelcome validates the welcome: text, decodable, type
// welcome, at an acceptable version, with a usable heartbeat_s.
// error frames decode to their code (a rejection, not a decode
// failure); anything else — a well-formed frame of another type,
// garbage — ends the handshake: there is no session to keep.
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
			return errors.New("guildhall speaks a protocol version this beadle cannot")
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

// readLoop receives every guildhall frame. coder/websocket answers
// the guildhall's pings underneath this loop (§1.4's node side of
// liveness, by construction: a beadle that reads is a beadle that
// pongs). Bad frames and unknown types are logged, not fatal — the
// ignore rule (Conventions: Forward compatibility). The loop
// returns when the connection dies, which is Run's signal to
// redial.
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

// handle dispatches one decoded guildhall frame. job.start and
// job.cancel are the job path (§5). The linking session's frames
// are the §2 half: a re-minted pending (the old code expired)
// re-displays, and link.granted stores the identity and ends the
// session. catalog.update is the Book of Rates arriving (#43): it
// goes to Config.Catalog — signature checked first, then every
// configured model gated on the manifest — and a refused catalog
// is logged, not applied: the last accepted one stays in force.
// Everything else — unknown types per the forward-compatibility
// rule — is logged at most: a session-level error frame precedes
// the close that follows it, and the code is the operator's clue.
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
	case *protocol.LinkPending:
		if !s.linking {
			return
		}
		if m.Code != s.linkCode {
			// The old code expired; the guildhall re-minted, and the
			// member's URL changed with it.
			s.linkCode = m.Code
			s.notifyLink(m.Code, m.URL)
			s.d.log.Info("link code expired; guildhall re-minted", "code", m.Code)
		}
	case *protocol.LinkGranted:
		if !s.linking {
			return
		}
		s.linkGranted(m)
	default:
	}
}

// catalog hands one catalog.update to the verifier (#43). No
// callback wired is the fail-closed shape: the catalog is refused
// by absence — nothing verifies, so nothing loads, advertises, or
// serves. A refused catalog (bad signature, wrong key) is an error
// return, not a session error: the connection is fine, the payload
// is not to be trusted.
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

// linkGranted stores the handed-over identity and ends the linking
// session by design: the granted identity authenticates on a fresh
// connection, never mid-link. The hub closes its side after
// granting; cancelling here ends the read loop either way. A Save
// failure is honest failure — without a stored token there is
// nothing to hello with, so the session ends and Run's retry
// relinks. The token exists on the wire and in the store, never in
// a log.
func (s *session) linkGranted(m *protocol.LinkGranted) {
	if m.NodeID == "" || m.Token == "" {
		s.d.log.Error("link.granted without an identity; relinking")
		s.cancel()
		return
	}
	if err := s.d.creds.Save(m.NodeID, m.Token); err != nil {
		s.d.log.Error("storing granted node identity failed",
			"node_id", m.NodeID, "err", err)
		s.cancel()
		return
	}
	s.nodeID = m.NodeID
	s.linked = true
	s.d.log.Info(
		"node linked; reconnecting to authenticate",
		"node_id",
		m.NodeID,
	)
	s.cancel()
}

// challenge runs one challenge.dispatch (#91, §9): the handler runs
// on its own goroutine, claims the pause gate a job claims and
// counts toward the same in-flight set a job counts toward — a
// dispatch that raced a pause flip is skipped, and one that raced a
// drain finishes within DrainWait's bound like any job — and its one
// emitted frame, challenge.result, is stamped and sent by the
// session. A beadle that is draining, or paused (issue #22, the
// local-first rule: challenge load is guild load), or racing a
// pause flip skips the set: nothing is emitted, and the guildhall's
// scheduler re-dispatches into a window where the node can answer.
// No runner wired reads the same way, minus the gate.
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
		s.d.cfg.Challenges(cctx, d, func(m protocol.Message) {
			if err := s.sendStamped(m); err != nil {
				s.d.log.Debug("challenge result send failed",
					"challenge", d.Challenge, "err", err)
			}
		})
	}()
}

// challengeRefused is why a challenge.dispatch cannot run here —
// the same reasons a job.start is refused (issue #22, §1.5).
// Empty means run it.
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
// stream.* frames the session stamps and sends. A beadle that is
// draining — or paused (issue #22), or was never wired with a Jobs
// handler — rejects the job instead; job-level, never
// session-level (§7).
//
// The reject-check and the WaitGroup Add ride one jobsMu critical
// section with drainWatch's flip-and-Wait: the Add must not land
// after a Wait already returned (Go's WaitGroup rule — violation
// panics and kills the beadle), and a job that slips past a drain
// in progress would be cancelled out from under §1.5's
// "finishes in-flight jobs". One lock, both sides — hub.track's
// done.Add pattern, replicated. The pause gate's claim is the
// same pair against PauseJobs: a job that raced the authority's
// flip is rejected here, and one that claimed before the hold is
// counted for the bounded wait.
func (s *session) startJob(job *protocol.JobStart) {
	s.jobsMu.Lock()
	if reason := s.rejectReason(); reason != "" {
		s.jobsMu.Unlock()
		s.sendStamped(&protocol.JobReject{Job: job.Job, Reason: reason})
		return
	}
	if !s.d.gate.claim() {
		s.jobsMu.Unlock()
		s.sendStamped(&protocol.JobReject{Job: job.Job, Reason: "paused"})
		return
	}
	jctx, cancel := context.WithCancel(s.ctx)
	s.jobs[job.Job] = cancel
	s.inflight.Add(1)
	// §1.3's on-change half, generalized to the queue (#21): a
	// node crossing idle→busy is new advertisement content — the
	// registry's queue.depth moves — and it must not wait out the
	// heartbeat to reach the guildhall.
	busy := len(s.jobs) == 1
	s.jobsMu.Unlock()
	if busy {
		s.d.Notify()
	}
	go func() {
		defer s.d.gate.release()
		defer s.inflight.Done()
		defer func() {
			s.jobsMu.Lock()
			delete(s.jobs, job.Job)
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

// rejectReason is why a job.start cannot run here: "paused"
// (issue #22 — the local-first authority says this node's GPU is
// the member's right now), "draining" (§1.5, the shutdown path),
// or "unwired" (no Jobs handler configured — the same honesty as
// daemon.engine's "unwired"). Empty means run it.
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

// cancelJob aborts one job: the handler's context ends, the engine
// request aborts, and nothing further is emitted (§5).
func (s *session) cancelJob(jobID string) {
	s.jobsMu.Lock()
	cancel, ok := s.jobs[jobID]
	if ok {
		delete(s.jobs, jobID)
	}
	s.jobsMu.Unlock()
	if ok {
		cancel()
	}
}

// sendStamped stamps one emitted frame with its envelope (mid,
// ts — the session's, per sender) and sends it. The handler builds
// the message and its fields; only the envelope is the session's to
// fill (the advertise pattern). The type switch is the whole set a
// Jobs or Challenges handler may emit.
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

// drainWatch watches for Drain (§1.5). On the signal: flip to
// draining, advertise it once immediately (§1.3's on-change half —
// the cadence loop alone can wait a full heartbeat to say it), wait
// (bounded) for in-flight jobs, then end the session. Run sees the
// drained dialer and returns instead of redialing.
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
			"node_id", s.d.cfg.NodeID)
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

// advertise builds and sends one capacity frame. MID and TS are
// per-send facts, so the session stamps them on a copy of whatever
// Config.Capacity returned — a caller's cached value is never
// mutated, and two ticks never share a mid. A nil return is skipped
// with a log line: the callback is pluggable, and a crash in the
// capacity goroutine would kill the process — the same reason
// decodeWelcome bounds the wire's heartbeat_s. Draining and paused
// both override the advertised state (§1.5 and issue #22's §3
// guarantee): a node that is shutting down says draining, a node
// whose GPU the member took says paused, whatever the underlying
// callback claims.
func (s *session) advertise() {
	c := s.d.cfg.Capacity()
	if c == nil {
		s.d.log.Warn("capacity callback returned nil; advertisement skipped",
			"node_id", s.d.cfg.NodeID)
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
	// state, a memory model outside §3, a tier phase 0 does not
	// serve, a body the hub would drop at its read limit — is
	// skipped, never sent. One Error per fresh bad streak, Debug
	// for the repeats (a callback stuck returning garbage must not
	// fill the log every heartbeat), reset when a frame passes.
	if err := validateCapacity(&frame); err != nil {
		if s.rejectWarned.CompareAndSwap(false, true) {
			s.d.log.Error("capacity frame rejected; advertisement skipped",
				"node_id", s.d.cfg.NodeID, "err", err)
		} else {
			s.d.log.Debug("capacity frame rejected; advertisement skipped",
				"node_id", s.d.cfg.NodeID, "err", err)
		}
		return
	}
	s.rejectWarned.Store(false)
	if err := s.send(&frame); err != nil {
		s.d.log.Debug(
			"capacity send failed",
			"node_id",
			s.d.cfg.NodeID,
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

// validateCapacity holds §3's shape at the wire — the same checks
// the hub applies on arrival, so a bad frame is caught before it
// costs the connection: the state is one of the four, the memory
// model is one of §3's (or absent), the tiers are phase 0's
// ["open"], and the frame fits the guild's frame limit.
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
	if len(c.Tiers) != 1 || c.Tiers[0] != "open" {
		return fmt.Errorf("tiers %v — phase 0 serves [open] only (§3)", c.Tiers)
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
					"node_id", s.d.cfg.NodeID, "misses", misses)
				// CloseNow: a guildhall that has not ponged in three
				// intervals will not finish a close handshake either.
				s.conn.CloseNow()
				return
			}
		}
	}
}

// send marshals and writes one frame. A write error means the
// connection is gone — coder/websocket closes it on any method
// error, so the read loop exits and the session ends.
func (s *session) send(msg protocol.Message) error {
	b, err := protocol.Marshal(msg)
	if err != nil {
		return err
	}
	return s.conn.Write(s.ctx, websocket.MessageText, b)
}

// cleanup is the single session exit path: cancel the loops, close
// the connection, and clear the dialer's live-session pointer
// unless a successor session already took the slot. Run's connect
// defers this.
func (s *session) cleanup() {
	s.d.cur.CompareAndSwap(s, nil)
	s.closeOnce.Do(func() {
		s.cancel()
		s.conn.CloseNow()
	})
}
