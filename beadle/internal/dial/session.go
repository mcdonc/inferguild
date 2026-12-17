package dial

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/protocol"
)

// session is one guildhall connection from dial to close. The
// handshake's outcome decides Run's backoff bookkeeping (connect
// reports whether steady state was reached), and the loops after it
// — capacity, ping, read — all stop on the session context, which
// cleanup cancels exactly once per session.
type session struct {
	d         *Dialer
	conn      *websocket.Conn
	heartbeat time.Duration // capacity cadence: welcome.heartbeat_s, or Config's override
	ctx       context.Context
	cancel    context.CancelFunc
	closeOnce sync.Once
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
	s := &session{d: d, conn: conn}
	s.ctx, s.cancel = context.WithCancel(dctx)
	defer s.cleanup()
	return s.run()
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
			"node_id", s.d.cfg.NodeID, "err", err)
		return false, err
	}
	s.d.log.Info("guildhall connected",
		"node_id", s.d.cfg.NodeID, "url", s.d.cfg.URL,
		"heartbeat_s", s.heartbeat)
	go s.capacityLoop()
	go s.pingLoop()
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
	hello := &protocol.Hello{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeHello,
			MID:  s.d.nextMID(),
			TS:   s.d.cfg.Now().UTC(),
		},
		NodeID: s.d.cfg.NodeID,
		Token:  s.d.cfg.Token,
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
// ignore rule (Conventions: Forward compatibility) — and job.*,
// stream.*, and catalog.update frames wait for their subissues.
// The loop returns when the connection dies, which is Run's signal
// to redial.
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

// handle dispatches one decoded guildhall frame. Phase 0 ignores
// everything — unknown types per the forward-compatibility rule,
// known-but-unhandled types (job.*, stream.*, catalog.update, link.*)
// until their subissues — but an error frame gets a log line: a
// session-level error precedes the close that follows it, and the
// code is the operator's clue.
func (s *session) handle(msg protocol.Message) {
	switch m := msg.(type) {
	case *protocol.Error:
		s.d.log.Warn("guildhall error", "code", m.Code, "message", m.Message)
	case *protocol.CatalogUpdate:
		s.d.log.Debug("catalog update received; catalog subissue owns it",
			"catalog_version", m.CatalogVersion)
	default:
	}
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
// decodeWelcome bounds the wire's heartbeat_s.
func (s *session) advertise() {
	c := s.d.cfg.Capacity()
	if c == nil {
		s.d.log.Warn("capacity callback returned nil; advertisement skipped",
			"node_id", s.d.cfg.NodeID)
		return
	}
	frame := *c
	frame.Envelope = protocol.Envelope{
		V:    protocol.Version,
		Type: protocol.TypeCapacity,
		MID:  s.d.nextMID(),
		TS:   s.d.cfg.Now().UTC(),
	}
	if err := s.send(&frame); err != nil {
		s.d.log.Debug("capacity send failed", "node_id", s.d.cfg.NodeID, "err", err)
	}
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
// the connection. Run's connect defers this.
func (s *session) cleanup() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.conn.CloseNow()
	})
}
