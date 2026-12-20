package hub

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

// session is one daemon dial: the WebSocket connection plus its
// node_id once hello is accepted — or its pending link while the §2
// device flow runs (link is nil except while linking). run owns the
// goroutine lifecycle — the read loop in the session goroutine, the
// ping loop beside it — and cleanup runs exactly once for every
// exit path.
type session struct {
	hub         *Hub
	conn        *websocket.Conn
	remote      string     // r.RemoteAddr at upgrade, for pre-hello logs
	nodeID      string     // set by hello
	engineBuild int        // daemon.engine's build number, set by hello (§4)
	link        *linkState // set by link.request; nil except while linking
	// closed when the handshake's frames are out — publishes may target the
	// session from then on
	readyCh   chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

// newSession builds a session with its lifecycle context.
func newSession(h *Hub, conn *websocket.Conn, remote string) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{
		hub:     h,
		conn:    conn,
		remote:  remote,
		readyCh: make(chan struct{}),
		ctx:     ctx,
		cancel:  cancel,
	}
}

// ready reports whether the handshake's frames are out — welcome
// sent, the on-connect catalog.update after it. A publish that
// targets a mid-handshake session could interleave ahead of those
// frames: catalog.update before the welcome that names its
// version, or a new version ahead of the session's own older
// snapshot. Ready is the gate that keeps a node's first catalog
// experience in order.
func (s *session) ready() bool {
	select {
	case <-s.readyCh:
		return true
	default:
		return false
	}
}

// run drives a session to its end: handshake, then the steady-state
// loops. When the read loop returns — peer closed, write failed, or
// the ping loop gave up and closed the connection — cleanup runs once.
func (s *session) run() {
	defer s.cleanup()
	s.conn.SetReadLimit(s.hub.cfg.ReadLimit)
	if err := s.handshake(); err != nil {
		s.hub.log.Debug("node session ended in handshake",
			"remote", s.remote, "node_id", s.nodeID, "err", err)
		return
	}
	go s.pingLoop()
	s.readLoop()
}

// handshake performs PROTOCOL.md §1 setup: hello within the
// timeout, then the version rule (AcceptsVersion — N and N−1) and
// token auth. Failure is a session-level error: reply the error
// frame and close. A first frame that is neither a valid hello nor
// a link.request (the §2 device flow's opener) ends the dial —
// there is no session to keep alive yet.
func (s *session) handshake() error {
	ctx, cancel := context.WithTimeout(s.ctx, s.hub.cfg.HandshakeTimeout)
	defer cancel()

	typ, b, err := s.conn.Read(ctx)
	if err != nil {
		return err
	}
	msg, err := s.decodeHandshake(typ, b)
	if err != nil {
		s.replyClose(protocol.CodeBadMessage, err.Error())
		return err
	}
	if req, ok := msg.(*protocol.LinkRequest); ok {
		return s.linkHandshake(req)
	}
	return s.helloHandshake(msg.(*protocol.Hello))
}

// linkHandshake is the §2 opener: a node with no token asks to
// link. The hub mints a code and answers link.pending; the session
// then polls (link.poll, dispatched from handle) until a member
// approves or the code expires and re-mints. This session never
// registers a node — the granted identity authenticates on a fresh
// connection.
func (s *session) linkHandshake(req *protocol.LinkRequest) error {
	if !protocol.AcceptsVersion(req.V) {
		s.replyClose(
			protocol.CodeUnsupportedVersion,
			unsupportedVersionMessage(req.V),
		)
		return errors.New("unsupported version")
	}
	code, deprecatedURL := s.hub.startLink(s)
	s.hub.log.Info("node linking; waiting for approval",
		"remote", s.remote, "code", code)
	return s.sendLinkPending(code, deprecatedURL)
}

// helloHandshake is the §1 path: version rule, token auth,
// registration, welcome.
func (s *session) helloHandshake(hello *protocol.Hello) error {
	s.nodeID = hello.NodeID
	s.engineBuild = protocol.ParseEngineBuild(hello.Daemon.Engine)

	if !protocol.AcceptsVersion(hello.V) {
		s.replyClose(
			protocol.CodeUnsupportedVersion,
			unsupportedVersionMessage(hello.V),
		)
		return errors.New("unsupported version")
	}
	if !s.authOK(hello) {
		// No token in the reply or the log — bearer secrets are
		// never echoed (pinned by tests).
		s.replyClose(protocol.CodeAuthFailed, "unknown node or bad token")
		return errors.New("auth failed")
	}

	if replaced := s.hub.register(s); replaced != nil {
		s.hub.log.Info("node reconnected; replaced session",
			"node_id", s.nodeID, "remote", s.remote)
		replaced.halt()
	}
	s.hub.log.Info("node connected",
		"node_id", s.nodeID, "remote", s.remote, "v", hello.V,
		"daemon", hello.Daemon.Name, "daemon_version", hello.Daemon.Version,
		"engine", hello.Daemon.Engine, "os", hello.Daemon.OS)

	// The catalog (§4): welcome names the version, then the full
	// signed snapshot follows — catalogs are small, so connect
	// carries the whole Book of Rates, not a delta. Snapshot is one
	// atomic read: the welcome's version and the update that
	// follows it describe the same instant even if the founder's
	// edit lands between them. No catalog configured (nil, or
	// version 0): the placeholder 0, nothing published.
	var catalogVer int
	var catalogBody protocol.Catalog
	var catalogSig string
	if c := s.hub.cfg.Catalog; c != nil {
		catalogVer, catalogBody, catalogSig = c.Snapshot()
	}

	welcome := &protocol.Welcome{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeWelcome,
			MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
		},
		HeartbeatS:     s.hub.cfg.HeartbeatS,
		CatalogVersion: catalogVer,
		ServerTime:     s.hub.cfg.Now().UTC(),
	}
	// welcome.v is the common version (PROTOCOL.md, Conventions:
	// Versioning). At protocol v1 the only accepted hello version is
	// 1, so the common version is always protocol.Version; when v2
	// ships, accepting a v1 hello means replying at v1 — a change
	// protocol.Marshal's v==Version check will gate deliberately.
	if err := s.send(welcome); err != nil {
		return err
	}
	if catalogVer > 0 {
		if err := s.send(&protocol.CatalogUpdate{
			Envelope: protocol.Envelope{
				V: protocol.Version, Type: protocol.TypeCatalogUpdate,
				MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
			},
			CatalogVersion: catalogVer,
			Signature:      catalogSig,
			Catalog:        catalogBody,
		}); err != nil {
			return err
		}
	}
	// The handshake's frames are out, in order: welcome first, the
	// on-connect catalog.update after it. From here publishes may
	// target this session — anything they add lands after what the
	// node has already read.
	close(s.readyCh)
	return nil
}

// decodeHandshake validates the first frame as a hello or a
// link.request (§2's opener). All failure paths are bad_message: a
// non-text frame, malformed JSON, or a well-formed frame of another
// type.
func (s *session) decodeHandshake(
	typ websocket.MessageType,
	b []byte,
) (protocol.Message, error) {
	if typ != websocket.MessageText {
		return nil, errors.New("first frame must be a text message")
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		return nil, errors.New("first frame is not a valid message")
	}
	switch msg.(type) {
	case *protocol.Hello, *protocol.LinkRequest:
		return msg, nil
	default:
		return nil, errors.New("first frame must be hello or link.request")
	}
}

// unsupportedVersionMessage names the version pair without echoing
// anything secret — versions are wire metadata, safe to state. At v1
// the accepted set is "1" alone (v0 never existed); the message
// shape is version-agnostic so it stays correct at v2.
func unsupportedVersionMessage(v int) string {
	return "protocol v" + strconv.Itoa(
		v,
	) + " not supported (this guildhall speaks v" +
		strconv.Itoa(
			protocol.Version,
		) + ")"
}

// readLoop receives every steady-state frame. Pings, pongs, and close
// frames are handled underneath by the read path — this loop only
// sees data messages. It returns when the connection dies or the
// session is cancelled.
func (s *session) readLoop() {
	for {
		typ, b, err := s.conn.Read(s.ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			// The protocol's frames are JSON text (PROTOCOL.md,
			// Conventions); binary is a bad frame, not a fatal one.
			s.sendError(protocol.CodeBadMessage, "frames must be text")
			continue
		}
		msg, err := protocol.Decode(b)
		if err != nil {
			// Bad frame: say so and keep the session — the peer
			// recovers, the connection need not die.
			s.sendError(protocol.CodeBadMessage, "malformed frame")
			continue
		}
		s.handle(msg)
	}
}

// handle dispatches one decoded frame. Capacity is the hub's own
// (the registry stores it); challenge.result is validated for
// addressing and forwarded to the challenge scheduler's callback
// (§9, #90); model.propose is member-authenticated, wire-validated,
// and forwarded to the hall's proposal queue (§11, #119). Everything
// else — unknown types by the
// forward-compatibility rule, and known-but-unhandled types (link.*,
// job.*, stream.*) until their subissues — is ignored without reply.
// A repeat hello is ignored like the rest: the negotiation already
// happened, and re-running it mid-session would re-kick sessions.
func (s *session) handle(msg protocol.Message) {
	switch m := msg.(type) {
	case *protocol.Capacity:
		if !validState(m.State) {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity state must be active, paused, draining, or unhealthy",
			)
			return
		}
		if !validMemoryModel(m.GPU.MemoryModel) {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity gpu.memory_model must be discrete or unified",
			)
			return
		}
		if !validEngineMode(m.Engine.Mode) {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity engine.mode must be guild-built or attached",
			)
			return
		}
		if err := duplicateModelSlots(m); err != nil {
			s.sendError(protocol.CodeBadMessage, err.Error())
			return
		}
		if !s.capacityRungsValid(m) {
			return
		}
		s.hub.updateCapacity(s, m)
		s.hub.touch(s)
	case *protocol.ChallengeResult:
		// §9's answer half (#90): the capture for one dispatched set.
		// The hub validates the frame's addressing — set id and model
		// named — and hands it to the scheduler's callback; the
		// verdict is the scheduler's word, never this frame's.
		if m.Challenge == "" || m.Model == "" {
			s.sendError(
				protocol.CodeBadMessage,
				"challenge.result must name its set and model",
			)
			return
		}
		s.hub.touch(s)
		s.hub.onChallenge(s.nodeID, m)
	case *protocol.ModelPropose:
		// §11's answer half (#119): the member's draft catalog entry.
		// The frame is member-authenticated — it names who proposes,
		// and the queue keys on the member — so a linking session
		// (no hello, no node identity) is refused, not stored. The
		// shape is the catalog entry's own manifest discipline; a
		// bad frame is a bad_message, and the session stays.
		if s.nodeID == "" {
			s.sendError(
				protocol.CodeBadMessage,
				"model.propose is member-authenticated — link first (§1), "+
					"then propose (§11)",
			)
			return
		}
		if err := protocol.ValidateModelPropose(m); err != nil {
			s.sendError(protocol.CodeBadMessage, err.Error())
			return
		}
		s.hub.touch(s)
		s.hub.onProposal(s.nodeID, m)
	case *protocol.LinkPoll:
		// The §2 exception: a linking session's poll is answered
		// (approve → grant, expired → re-mint, else pending again);
		// a poll from an authenticated session has no link and is
		// ignored like any other unhandled type.
		s.hub.pollLink(s)
	default:
		// *protocol.Unknown lands here too — the ignore rule. Frames
		// the hub does not act on go to the relay's OnFrame (nil =
		// the plain ignore). The callback runs on this read
		// goroutine; handlers that block stall the node's frames.
		s.hub.touch(s)
		if onFrame := s.hub.handlers.Load().onFrame; onFrame != nil {
			onFrame(s.nodeID, msg)
		}
	}
}

// duplicateModelSlots refuses an advertisement naming one model
// twice (#92): the relay routes to the first free slot and bills
// the rung it judged there, while the guild serves on whatever
// slot frees — a declared slot beside a hash-verified twin would
// make the billed rung ambiguous, and the money path does not run
// on an ad shape nobody validates. One slot per model is the
// honest shape: the daemon resolves a model to one engine
// endpoint.
func duplicateModelSlots(c *protocol.Capacity) error {
	seen := make(map[string]bool, len(c.Models))
	for _, ms := range c.Models {
		if ms.ID == "" {
			continue
		}
		if seen[ms.ID] {
			return fmt.Errorf(
				"capacity models[] names %s twice — one slot per model, or the billed "+
					"rung is ambiguous",
				ms.ID,
			)
		}
		seen[ms.ID] = true
	}
	return nil
}

// capacityRungsValid validates §3's per-slot rung rules (#84, #90),
// the cross-checks that need the whole frame in scope. An unknown
// word refuses per slot; challenge-verified refuses whole — the
// rung is the guildhall's mint, earned through §9's verdicts (#90's
// scheduler), never a node's claim (a self-claimed rung that
// skips the digest gate is the exact fraud the ladder exists to
// close); and every engine MUST state its rung explicitly — the
// absent field reads hash-verified for the pre-field serving nodes, so
// silence would claim the byte guarantee by omission (the same
// shape as gpu.memory_model's MUST on unified nodes). Attach-only
// (#110): there is no guild-built special case left — every frame
// is attached, and the ladder is the container hash (#89), the
// guildhall's challenge (#9), or the declared word. Each refusal
// replies bad_message and returns false; a clean frame returns
// true.
func (s *session) capacityRungsValid(m *protocol.Capacity) bool {
	for _, ms := range m.Models {
		if !validAssurance(ms.Assurance) {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity models[].assurance must be hash-verified, challenge-verified,"+
					" or declared",
			)
			return false
		}
		if ms.Assurance == protocol.AssuranceChallengeVerified {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity models[].assurance challenge-verified is the guildhall's "+
					"verdict to mint (§9) — a node never sends it",
			)
			return false
		}
		if ms.Assurance == "" {
			s.sendError(
				protocol.CodeBadMessage,
				"capacity models[].assurance is required — absent reads "+
					"hash-verified, and only a node's own container hash backs that "+
					"claim",
			)
			return false
		}
	}
	return true
}

// validState reports whether s is one of PROTOCOL.md §3's states.
// This is a deliberate value policy, not a forward-compatibility
// break: the ignore-unknown rule covers unknown *fields* and
// *types*, and a state the doc never defined is not something later
// subissues should find stored in the registry. A future protocol
// version that adds a state ships with the version bump, not as an
// ignored value here. (unhealthy, the engine-down state, arrived
// with the engine supervisor subissue — the doc amendment and this
// list moved together.)
func validState(s string) bool {
	return s == protocol.NodeStateActive ||
		s == protocol.NodeStatePaused ||
		s == protocol.NodeStateDraining ||
		s == protocol.NodeStateUnhealthy
}

// validMemoryModel reports whether m is one of §3's gpu.memory_model
// values, with the wire's absent (a node that predates the field,
// per the N−1 rule) accepted as discrete. Same value policy as
// validState: a value the doc never defined is not something later
// subissues should find stored in the registry. A future protocol
// version that adds a model ships with the version bump, not as an
// ignored value here.
func validMemoryModel(m string) bool {
	return m == "" ||
		m == protocol.MemoryModelDiscrete ||
		m == protocol.MemoryModelUnified
}

// validEngineMode reports whether m is one of §3's engine.mode
// values, with the wire's absent (a node that predates the field,
// per the N−1 rule) accepted as attached — attach-only (#110), the
// only mode there is. Same value policy as validState: a value the
// doc never defined is not something later subissues should find
// stored in the registry. The retired guild-built value is refused:
// the frames that carried it are the distribution this issue
// retires, and a stored guild-built mode would read as a node the
// guildhall can floor by build number.
func validEngineMode(m string) bool {
	return m == "" || m == protocol.EngineModeAttached
}

// validAssurance reports whether a is one of §3's models[].assurance
// rungs (#84), with the wire's absent (a node that predates the
// field, per the N−1 rule) accepted as hash-verified. Same value
// policy as validEngineMode: a value the doc never defined is not
// something later subissues should find stored in the registry — and
// a rung the relay floors its dispatch by is a rung the wire
// validates. (The mintable-rung check — challenge-verified has no
// minter yet — and the guild-built cross-check live in handle, where
// the engine mode is in scope.)
func validAssurance(a string) bool {
	return a == "" || protocol.AssuranceRank(a) >= 0
}

// pingLoop is §1.4 liveness: a native WebSocket ping every interval;
// MaxMisses consecutive pings without a pong mark the node offline.
// Ping waits for a pong the read loop delivers (coder/websocket
// processes control frames during Read), so a node that is reading —
// every live daemon is — answers. Timing comes from Config so tests
// run in milliseconds.
func (s *session) pingLoop() {
	ticker := time.NewTicker(s.hub.cfg.PingInterval)
	defer ticker.Stop()
	misses := 0
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			pctx, cancel := context.WithTimeout(s.ctx, s.hub.cfg.PingTimeout)
			err := s.conn.Ping(pctx)
			cancel()
			if err == nil {
				misses = 0
				s.hub.touch(s) // a pong is being heard from
				continue
			}
			if s.ctx.Err() != nil {
				// The session is ending (halt or shutdown cancelled
				// the ping) — that is not the node's miss; leave the
				// log and the registry to cleanup.
				return
			}
			misses++
			if misses >= s.hub.cfg.MaxMisses {
				s.hub.log.Warn("node offline: missed pings",
					"node_id", s.nodeID, "misses", misses)
				// CloseNow, not Close: a node that has not ponged in
				// three intervals will not finish a close handshake
				// either. The read loop observes the close and
				// cleanup marks the node offline.
				s.conn.CloseNow()
				return
			}
		}
	}
}

// send marshals and writes one frame. A write error means the
// connection is gone — coder/websocket closes it on any method
// error, so the read loop exits and cleanup runs.
func (s *session) send(msg protocol.Message) error {
	b, err := protocol.Marshal(msg)
	if err != nil {
		return err
	}
	return s.conn.Write(s.ctx, websocket.MessageText, b)
}

// sendLinkPending replies link.pending{code} — the §2 answer both
// to the opening link.request and to a poll with nothing new to
// say. The code is the payload the member acts on: they approve it
// from the CLI, under their key (#158). DeprecatedURL (when the
// hall carries a URLBase) rides along for daemons from before the
// retraction, whose decoder demands the field; it dies at the next
// protocol version. A write failure ends the session anyway.
func (s *session) sendLinkPending(code, deprecatedURL string) error {
	return s.send(&protocol.LinkPending{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkPending,
			MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
		},
		Code:          code,
		DeprecatedURL: deprecatedURL,
	})
}

// grantLink completes an approved link (§2): mint the node identity,
// persist it and its member binding, hand it over, close. The
// granted token exists on the wire and in the store — never in a
// log. Closing ends the linking session; the daemon reconnects and
// authenticates with hello, which is the flow's "from then on".
func (s *session) grantLink(member string) {
	nodeID, token, err := newNodeCredentials()
	if err != nil {
		s.failLink(err)
		return
	}
	if err := s.hub.cfg.Store.Mint(nodeID, token); err != nil {
		s.failLink(err)
		return
	}
	if member != "" {
		if err := s.hub.cfg.Store.Bind(nodeID, member); err != nil {
			s.failLink(err)
			return
		}
	}
	s.hub.log.Info(
		"node linked",
		"node_id",
		nodeID,
		"member",
		member,
		"remote",
		s.remote,
	)
	err = s.send(&protocol.LinkGranted{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeLinkGranted,
			MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
		},
		NodeID: nodeID,
		Token:  token,
	})
	if err != nil {
		// The peer is gone with its secret still in the store — an
		// orphaned credential nobody will hello with. Revoke it and
		// let the daemon's retry relink.
		if rerr := s.hub.cfg.Store.Revoke(nodeID); rerr != nil {
			s.hub.log.Error("link grant send failed; orphaned credential",
				"node_id", nodeID, "revoke_err", rerr)
		}
		return
	}
	// StatusNormalClosure: the linking session succeeded and is
	// complete; a policy-violation close would tell the daemon it
	// failed.
	if cerr := s.conn.Close(websocket.StatusNormalClosure, "linked"); cerr != nil {
		s.hub.log.Debug(
			"close after link.granted failed",
			"remote",
			s.remote,
			"err",
			cerr,
		)
	}
}

// failLink reports a grant-time failure (mint or store error) to
// the linking peer and closes: the daemon's retry re-enters the
// flow with a fresh code.
func (s *session) failLink(err error) {
	s.hub.log.Error("link grant failed", "remote", s.remote, "err", err)
	s.replyClose(protocol.CodeInternal, "link grant failed")
}

// sendError replies error{code}. Best effort: if the write fails the
// session is ending anyway.
func (s *session) sendError(code, message string) {
	err := s.send(&protocol.Error{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeError,
			MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
		},
		Code:    code,
		Message: message,
	})
	if err != nil {
		s.hub.log.Debug(
			"error reply failed",
			"node_id",
			s.nodeID,
			"code",
			code,
			"err",
			err,
		)
	}
}

// replyClose sends a session-level error frame and closes the
// connection (PROTOCOL.md §7: session-level errors close). The close
// status is policy violation — the peer broke a protocol rule.
func (s *session) replyClose(code, message string) {
	s.sendError(code, message)
	err := s.conn.Close(websocket.StatusPolicyViolation, code)
	if err != nil {
		s.hub.log.Debug(
			"close after session error failed",
			"node_id",
			s.nodeID,
			"code",
			code,
			"err",
			err,
		)
	}
}

// halt cancels and closes the session exactly once — used by hub
// shutdown and replacement.
func (s *session) halt() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.conn.CloseNow()
	})
}

// cleanup is the single session exit path: stop the loops, close the
// connection, drop any pending link (the connection is the linking
// session — its death ends the link), and leave the registry
// consistent (node offline unless a successor session took the entry
// over). OnNodeDown fires for every ended session that reached hello
// — replacement included: the old session's in-flight jobs are
// abandoned either way (§1.4).
func (s *session) cleanup() {
	s.halt()
	s.hub.dropSession(s)
	s.hub.dropLink(s)
	if s.nodeID != "" {
		s.hub.log.Info(
			"node disconnected",
			"node_id",
			s.nodeID,
			"remote",
			s.remote,
		)
		if onNodeDown := s.hub.handlers.Load().onNodeDown; onNodeDown != nil {
			onNodeDown(s.nodeID)
		}
	}
}

// authOK checks hello's token against the credential store (the
// compat view of the phase-0 tokens map when Config.Store is nil).
// The comparison is constant-time — a bearer secret's match must not
// leak through timing. Callers never include the token in replies or
// logs.
func (s *session) authOK(hello *protocol.Hello) bool {
	want, _, ok := s.hub.cfg.Store.Lookup(hello.NodeID)
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hello.Token), []byte(want)) == 1
}
