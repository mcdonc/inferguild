package hub

import (
	"context"
	"crypto/subtle"
	"errors"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

// session is one beadle dial: the WebSocket connection plus its
// node_id once hello is accepted. run owns the goroutine lifecycle —
// the read loop in the session goroutine, the ping loop beside it —
// and cleanup runs exactly once for every exit path.
type session struct {
	hub       *Hub
	conn      *websocket.Conn
	remote    string // r.RemoteAddr at upgrade, for pre-hello logs
	nodeID    string // set by hello
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

// newSession builds a session with its lifecycle context.
func newSession(h *Hub, conn *websocket.Conn, remote string) *session {
	ctx, cancel := context.WithCancel(context.Background())
	return &session{hub: h, conn: conn, remote: remote, ctx: ctx, cancel: cancel}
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

// handshake performs PROTOCOL.md §1 setup: hello within the timeout,
// then the version rule (AcceptsVersion — N and N−1) and token auth.
// Failure is a session-level error: reply the error frame and close.
// A first frame that is not a valid hello ends the dial — there is no
// session to keep alive yet. (link.request as a first frame is the
// §2 device flow, out of scope until its subissue.)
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
	hello := msg.(*protocol.Hello)
	s.nodeID = hello.NodeID

	if !protocol.AcceptsVersion(hello.V) {
		s.replyClose(protocol.CodeUnsupportedVersion, unsupportedVersionMessage(hello.V))
		return errors.New("unsupported version")
	}
	if !authOK(s.hub.cfg.Tokens, hello) {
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

	welcome := &protocol.Welcome{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeWelcome,
			MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
		},
		HeartbeatS:     s.hub.cfg.HeartbeatS,
		CatalogVersion: 0, // the catalog subissue owns the real value
		ServerTime:     s.hub.cfg.Now().UTC(),
	}
	// welcome.v is the common version (PROTOCOL.md, Conventions:
	// Versioning). At protocol v1 the only accepted hello version is
	// 1, so the common version is always protocol.Version; when v2
	// ships, accepting a v1 hello means replying at v1 — a change
	// protocol.Marshal's v==Version check will gate deliberately.
	return s.send(welcome)
}

// decodeHandshake validates the first frame as a hello. All failure
// paths are bad_message: a non-text frame, malformed JSON, or a
// well-formed frame of another type.
func (s *session) decodeHandshake(typ websocket.MessageType, b []byte) (protocol.Message, error) {
	if typ != websocket.MessageText {
		return nil, errors.New("first frame must be a text message")
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		return nil, errors.New("first frame is not a valid message")
	}
	if _, ok := msg.(*protocol.Hello); !ok {
		return nil, errors.New("first frame must be hello")
	}
	return msg, nil
}

// unsupportedVersionMessage names the version pair without echoing
// anything secret — versions are wire metadata, safe to state. At v1
// the accepted set is "1" alone (v0 never existed); the message
// shape is version-agnostic so it stays correct at v2.
func unsupportedVersionMessage(v int) string {
	return "protocol v" + strconv.Itoa(v) + " not supported (this guildhall speaks v" +
		strconv.Itoa(protocol.Version) + ")"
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

// handle dispatches one decoded frame. Phase 0: capacity is the only
// frame the hub acts on; everything else — unknown types by the
// forward-compatibility rule, and known-but-unhandled types (link.*,
// job.*, stream.*) until their subissues — is ignored without reply.
// A repeat hello is ignored like the rest: the negotiation already
// happened, and re-running it mid-session would re-kick sessions.
func (s *session) handle(msg protocol.Message) {
	switch m := msg.(type) {
	case *protocol.Capacity:
		if !validState(m.State) {
			s.sendError(protocol.CodeBadMessage, "capacity state must be active, paused, draining, or unhealthy")
			return
		}
		if !validMemoryModel(m.GPU.MemoryModel) {
			s.sendError(protocol.CodeBadMessage, "capacity gpu.memory_model must be discrete or unified")
			return
		}
		s.hub.updateCapacity(s, m)
		s.hub.touch(s)
	default:
		// *protocol.Unknown lands here too — the ignore path.
		s.hub.touch(s)
	}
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
// values, with the wire's absent (a beadle that predates the field,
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

// pingLoop is §1.4 liveness: a native WebSocket ping every interval;
// MaxMisses consecutive pings without a pong mark the node offline.
// Ping waits for a pong the read loop delivers (coder/websocket
// processes control frames during Read), so a node that is reading —
// every live beadle is — answers. Timing comes from Config so tests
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
		s.hub.log.Debug("error reply failed", "node_id", s.nodeID, "code", code, "err", err)
	}
}

// replyClose sends a session-level error frame and closes the
// connection (PROTOCOL.md §7: session-level errors close). The close
// status is policy violation — the peer broke a protocol rule.
func (s *session) replyClose(code, message string) {
	s.sendError(code, message)
	err := s.conn.Close(websocket.StatusPolicyViolation, code)
	if err != nil {
		s.hub.log.Debug("close after session error failed", "node_id", s.nodeID, "code", code, "err", err)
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
// connection, and leave the registry consistent (node offline unless
// a successor session took the entry over).
func (s *session) cleanup() {
	s.halt()
	s.hub.dropSession(s)
	if s.nodeID != "" {
		s.hub.log.Info("node disconnected", "node_id", s.nodeID, "remote", s.remote)
	}
}

// authOK checks hello's token against the configured node_id → token
// map: the phase-0 manual-minting shortcut (PROTOCOL.md §2). The
// comparison is constant-time — a bearer secret's match must not leak
// through timing. Callers never include the token in replies or logs.
func authOK(tokens map[string]string, hello *protocol.Hello) bool {
	want, ok := tokens[hello.NodeID]
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(hello.Token), []byte(want)) == 1
}
