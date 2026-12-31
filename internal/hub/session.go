package hub

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/protocol"
)

// session is one daemon dial: the WebSocket connection plus its
// node_id once hello is accepted. run owns the goroutine
// lifecycle — the read loop in the session goroutine, the ping
// loop beside it — and cleanup runs exactly once for every exit
// path.
type session struct {
	hub         *Hub
	conn        *websocket.Conn
	remote      string // r.RemoteAddr at upgrade, for pre-hello logs
	nodeID      string // set by hello
	engineBuild int    // daemon.engine's build number, set by hello (§4)
	// registered is set once register installed this session as
	// the node's live entry. cleanup's node-down half — the
	// disconnect log and the OnNodeDown callback — runs only for
	// registered sessions: nodeID is taken from hello before the
	// auth check, so without the gate a dial that failed auth
	// under a live node's id would end that node's jobs.
	registered bool
	// closed when the handshake's frames are out — publishes may target the
	// session from then on
	readyCh   chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
}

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

func (s *session) ready() bool {
	select {
	case <-s.readyCh:
		return true
	default:
		return false
	}
}

func (s *session) run() {
	defer s.cleanup()
	s.conn.SetReadLimit(s.hub.cfg.ReadLimit)
	if err := s.handshake(); err != nil {
		// A pre-steady-state exit: a bad first frame, a refused
		// hello, or a send that failed on a dead connection — the
		// welcome, the catalog frames, or the catch-up after them.
		s.hub.log.Debug("node session ended before steady state",
			"remote", s.remote, "node_id", s.nodeID, "err", err)
		return
	}
	go s.pingLoop()
	s.readLoop()
}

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
	return s.helloHandshake(msg.(*protocol.Hello))
}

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
	s.registered = true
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
	if err := s.send(s.ctx, welcome); err != nil {
		return err
	}
	if catalogVer > 0 {
		if err := s.send(s.ctx, &protocol.CatalogUpdate{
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
	// A publish that landed while this handshake ran skipped the
	// session (it was not ready): its frame never arrived, and the
	// node would hold the pre-publish catalog until the next change
	// or its next reconnect — a reconnect racing an edit can hold a
	// stale Book of Rates indefinitely. Re-read the held catalog once
	// the session is publishable and send it when the version is
	// not the one the handshake already delivered. A duplicate (a
	// publish that did reach the node) is harmless: the daemon
	// re-applies a version it already holds and refuses a regression.
	if c := s.hub.cfg.Catalog; c != nil {
		if v, body, sig := c.Snapshot(); v > 0 && v != catalogVer {
			if err := s.send(s.ctx, &protocol.CatalogUpdate{
				Envelope: protocol.Envelope{
					V: protocol.Version, Type: protocol.TypeCatalogUpdate,
					MID: s.hub.nextMID(), TS: s.hub.cfg.Now().UTC(),
				},
				CatalogVersion: v,
				Signature:      sig,
				Catalog:        body,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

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
	case *protocol.Hello:
		return msg, nil
	default:
		return nil, errors.New("first frame must be hello")
	}
}

func unsupportedVersionMessage(v int) string {
	return "protocol v" + strconv.Itoa(
		v,
	) + " not supported (this guildhall speaks v" +
		strconv.Itoa(
			protocol.Version,
		) + ")"
}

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
		// #270's feed: the commitment tracker hears the ad. A stale
		// session's updateCapacity no-ops, so the observer can see a
		// frame the registry did not store — the ad is real and the
		// successor re-advertises. The callback runs on this read
		// goroutine — a tracker that blocks stalls this node's frames.
		s.hub.onCapacity(s.nodeID, m)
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
		// and the queue keys on the member — so an unauthenticated session
		// (no hello, no node identity) is refused, not stored. The
		// shape is the catalog entry's own manifest discipline; a
		// bad frame is a bad_message, and the session stays.
		if s.nodeID == "" {
			s.sendError(
				protocol.CodeBadMessage,
				"model.propose is member-authenticated — hello first (§1), "+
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

func (s *session) capacityRungsValid(m *protocol.Capacity) bool {
	for i := range m.Models {
		ms := &m.Models[i]
		switch ms.Assurance {
		case protocol.AssuranceDeclared:
			// The rung every attached model claims (#536).
		case "", protocol.AssuranceLegacyHashVerified:
			// The ladder collapsed to two rungs (#536): the wire's
			// absent (the N−1 rule read it as the retired hash rung)
			// and the legacy hash-verified word itself both degrade
			// to declared in place — the digest a legacy frame also
			// carried is ignored at decode (the ad is unsigned), and
			// refusing the word would take an old node's models
			// dark. The rewrite is what the registry stores, so the
			// relay and every other consumer read declared.
			ms.Assurance = protocol.AssuranceDeclared
		case protocol.AssuranceChallengeVerified:
			s.sendError(
				protocol.CodeBadMessage,
				"capacity models[].assurance challenge-verified is the guildhall's "+
					"verdict to mint (§9) — a node never sends it",
			)
			return false
		default:
			s.sendError(
				protocol.CodeBadMessage,
				"capacity models[].assurance must be declared or challenge-verified",
			)
			return false
		}
	}
	return true
}

func validState(s string) bool {
	return s == protocol.NodeStateActive ||
		s == protocol.NodeStatePaused ||
		s == protocol.NodeStateDraining ||
		s == protocol.NodeStateUnhealthy
}

func validMemoryModel(m string) bool {
	return m == "" ||
		m == protocol.MemoryModelDiscrete ||
		m == protocol.MemoryModelUnified
}

func validEngineMode(m string) bool {
	return m == "" || m == protocol.EngineModeAttached
}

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

func (s *session) send(ctx context.Context, msg protocol.Message) error {
	b, err := protocol.Marshal(msg)
	if err != nil {
		return err
	}
	return s.conn.Write(ctx, websocket.MessageText, b)
}

func (s *session) sendError(code, message string) {
	err := s.send(s.ctx, &protocol.Error{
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

func (s *session) halt() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.conn.CloseNow()
	})
}

func (s *session) cleanup() {
	s.halt()
	s.hub.dropSession(s)
	// Only a session that registered owns node-down semantics. A
	// hello that failed decode, version, or auth leaves nodeID set
	// but never registered: nothing was routed through it, and the
	// node it named — possibly live under another session — must
	// not hear its jobs end. A replaced session did register, so it
	// still fires: its own jobs are gone even though the node stays
	// online.
	if s.nodeID == "" || !s.registered {
		return
	}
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

func (s *session) authOK(hello *protocol.Hello) bool {
	want, _, ok, err := s.hub.cfg.Store.Lookup(s.ctx, hello.NodeID)
	if err != nil {
		// A store fault refuses like an unknown — the handshake
		// claims nothing — but the fault is the operator's signal
		// (#412). No token in the log: bearer secrets are never
		// echoed.
		s.hub.log.Error("node auth lookup failed; refusing the hello",
			"node_id", hello.NodeID, "err", err)
		return false
	}
	if !ok {
		return false
	}
	return identity.Matches(hello.Token, want)
}
