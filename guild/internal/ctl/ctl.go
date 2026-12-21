// Package ctl is the daemon's control channel (issue #22): the
// Unix-domain socket `guild pause` and `guild resume` speak to a
// running daemon with. No listening port — the dial-out rule's
// spirit, kept locally: the daemon opens one socket in the state
// dir, mode 0600, and only a process on this box (same user, or
// root) can reach it.
//
// The protocol is one exchange per connection: a JSON request line
// in, a JSON response line out, close. Requests are {"cmd": "pause"}
// or {"cmd": "resume"}; the response carries the authority's state
// after the command ran, or the error that refused it.
package ctl

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"
)

// MaxLine bounds one request or response: a command is tens of
// bytes, and a bound keeps a wedged peer from growing the daemon's
// memory. Past it the connection is dropped.
const MaxLine = 4096

// ExchangeTimeout bounds the request half of one exchange — the
// connect, the write, and the daemon's read of the command. A
// command is tens of bytes; anything past two seconds is a wedged
// peer, not a slow one.
const ExchangeTimeout = 2 * time.Second

// ResponseTimeout bounds the wait for the daemon's answer. The
// answer is written after the command's effects ran, and a pause's
// effects include the bounded drain of in-flight jobs (the dialer's
// 10s default) — a member typing `guild pause` with a job running
// waits for the memory to actually free, so the budget covers that
// drain with margin: enough for a drain that times out (10s) plus a
// second command queued behind it on the transition lock (10s).
// Past it the CLI reports the daemon as wedged instead of hanging.
const ResponseTimeout = 30 * time.Second

// Request is one command from the CLI. Cmd is "pause" or "resume".
type Request struct {
	Cmd string `json:"cmd"`
}

// Response is the daemon's answer: OK carries the verdict, State
// and Reason report where the pause authority landed ("active" or
// "paused", and why it paused), Error explains a refusal. The
// status command (#55) fills the serving-state fields: NodeID,
// Connected, State (the same derivation the next capacity frame
// carries), Models (loaded ids), QueueDepth (the live job count).
type Response struct {
	OK bool `json:"ok"`
	// "active" | "paused" | "draining" | "unhealthy"
	State string `json:"state,omitempty"`
	// pause kind: "manual" | "auto"
	Kind   string `json:"kind,omitempty"`
	Reason string `json:"reason,omitempty"` // why the pause happened
	// why the command was refused
	Error string `json:"error,omitempty"`
	// status: this node's id (empty while linking)
	NodeID string `json:"node_id,omitempty"`
	// status: a hello'd session is up
	Connected  bool     `json:"connected,omitempty"`
	Models     []string `json:"models,omitempty"`      // status: loaded model ids
	QueueDepth int      `json:"queue_depth,omitempty"` // status: jobs in flight
}

// ErrNoDaemon marks a connect failure — no socket, or nothing
// listening behind it. The CLI's clear error for the case the issue
// names: "a clear error when no daemon is running".
var ErrNoDaemon = errors.New("no daemon listening")

// Server accepts control connections on one socket. Create with
// Listen; Close stops accepting, unlinks the socket, and waits for
// the in-flight exchanges to finish.
type Server struct {
	path   string
	ln     net.Listener
	log    *slog.Logger
	handle func(Request) Response

	wg     sync.WaitGroup
	stop   chan struct{}
	closed sync.Once
}

// Listen opens the control socket at path and starts serving.
// Whatever is already at the path is examined before it is
// touched: a non-socket file is refused (never clobbered — a
// mis-typed --control must not delete a member's file), a socket
// something answers is refused (a live daemon owns it — the
// singleton rule, enforced locally), and only a socket nothing
// answers is removed — the stale leftover of a crashed daemon,
// which would otherwise refuse every future listen. The socket is
// mode 0600, and that mode is the whole gate: the state dir is
// 0755, because the catalog file in it is public data any local
// user reads (#184). The channel stays this user's through the
// socket's own mode alone.
func Listen(
	path string,
	log *slog.Logger,
	handle func(Request) Response,
) (*Server, error) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if handle == nil {
		return nil, errors.New("ctl: no command handler configured")
	}
	if err := clearStaleSocket(path); err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("ctl: listen: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, fmt.Errorf("ctl: socket mode: %w", err)
	}
	s := &Server{
		path:   path,
		ln:     ln,
		log:    log,
		handle: handle,
		stop:   make(chan struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	return s, nil
}

// clearStaleSocket applies Listen's ownership rules to whatever is
// at path (see Listen). Absent is fine. Narrow race, accepted: two
// daemons starting at the same moment over a stale socket can both
// pass the dial check and the second remove wins — the singleton
// rule is enforced best-effort here, structurally by the install
// (one unit per box); the common case, a second start against a
// long-running first, is refused cleanly.
func clearStaleSocket(path string) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("ctl: stat socket: %w", err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf(
			"ctl: %s exists and is not a socket — refusing to remove it",
			path,
		)
	}
	if conn, derr := net.DialTimeout("unix", path, ExchangeTimeout); derr == nil {
		conn.Close()
		return fmt.Errorf(
			"ctl: a daemon is already listening at %s — one daemon per box",
			path,
		)
	}
	// A socket nothing answers: stale, from a daemon that died
	// without cleanup. It is ours to remove.
	if rerr := os.Remove(path); rerr != nil {
		return fmt.Errorf("ctl: remove stale socket: %w", rerr)
	}
	return nil
}

// Path returns the socket's filesystem path — the CLI's default
// resolution and the tests' reach.
func (s *Server) Path() string { return s.path }

// Close stops the server, unlinks the socket, and waits for the
// in-flight exchanges to finish. Idempotent.
func (s *Server) Close() error {
	var err error
	s.closed.Do(func() {
		close(s.stop)
		err = s.ln.Close()
		s.wg.Wait()
		if rerr := os.Remove(s.path); rerr != nil &&
			!errors.Is(rerr, os.ErrNotExist) {
			s.log.Debug("ctl socket not removed", "err", rerr)
		}
	})
	return err
}

// acceptLoop hands each connection to its own goroutine: a slow or
// wedged peer holds only its own exchange, never the listener.
func (s *Server) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			select {
			case <-s.stop:
				return
			default:
				s.log.Error("ctl accept failed", "err", err)
				return
			}
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			s.serveOne(conn)
		}()
	}
}

// serveOne reads one request line, runs the handler, writes one
// response line. The read deadline is short — a written request
// arrives immediately — and the write deadline is set fresh after
// the handler returns, because a command's effects (a pause's
// bounded drain) legitimately take seconds. Any failure ends the
// exchange — the CLI speaks one command per connection, so there
// is nothing to resynchronize.
func (s *Server) serveOne(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(ExchangeTimeout))
	line, err := readLine(conn)
	if err != nil {
		s.log.Debug("ctl request unreadable", "err", err)
		return
	}
	var req Request
	if err := json.Unmarshal([]byte(line), &req); err != nil {
		s.reply(
			conn,
			Response{
				OK:    false,
				Error: "ctl: request is not JSON: " + err.Error(),
			},
		)
		return
	}
	s.reply(conn, s.handle(req))
}

// reply writes one response as a JSON line, on a fresh write
// deadline set after the handler's effects. A response over
// MaxLine is logged loudly before it is sent: the CLI's read is
// bounded by the same number, so an oversized answer is a wedged
// exchange both ends can name — the daemon's log must not be the
// silent half of that failure.
func (s *Server) reply(conn net.Conn, resp Response) {
	b, err := json.Marshal(resp)
	if err != nil {
		s.log.Error("ctl response unmarshalable", "err", err)
		return
	}
	if len(b)+1 > MaxLine {
		s.log.Error(
			"ctl response over the line limit; the CLI will fail to read it",
			"bytes",
			len(b),
			"limit",
			MaxLine,
		)
	}
	_ = conn.SetWriteDeadline(time.Now().Add(ExchangeTimeout))
	if _, err := conn.Write(append(b, '\n')); err != nil {
		s.log.Debug("ctl response write failed", "err", err)
	}
}

// Call speaks one command to the daemon at path and returns its
// answer. A connect failure is ErrNoDaemon (wrapped, with the
// socket path); a daemon that answers reports its own verdict. The
// reply's budget is ResponseTimeout — the command's effects run
// before the answer is written (see ResponseTimeout).
func Call(path, cmd string) (Response, error) {
	conn, err := net.DialTimeout("unix", path, ExchangeTimeout)
	if err != nil {
		return Response{}, fmt.Errorf("%w at %s", ErrNoDaemon, path)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(ExchangeTimeout))
	b, err := json.Marshal(Request{Cmd: cmd})
	if err != nil {
		return Response{}, err
	}
	if _, err := conn.Write(append(b, '\n')); err != nil {
		return Response{}, fmt.Errorf("ctl: write: %w", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(ResponseTimeout))
	line, err := readLine(conn)
	if err != nil {
		return Response{}, fmt.Errorf("ctl: read: %w", err)
	}
	var resp Response
	if err := json.Unmarshal([]byte(line), &resp); err != nil {
		return Response{}, fmt.Errorf("ctl: response is not JSON: %w", err)
	}
	return resp, nil
}

// readLine reads one newline-terminated line, bounded by MaxLine:
// ReadSlice fills at most its buffer, so a peer that never sends a
// newline (or sends a line longer than the bound) is cut off at the
// limit instead of growing a buffer without bound — which is what
// ReadString would do.
func readLine(conn net.Conn) (string, error) {
	line, err := bufio.NewReaderSize(conn, MaxLine).ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		return "", fmt.Errorf("line over %d bytes", MaxLine)
	}
	if err != nil {
		return "", err
	}
	return string(line), nil
}

// Unlink removes the socket at path — the daemon's exit path, so a
// clean shutdown leaves nothing stale for the next start to trip
// over. Best effort.
func Unlink(path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		// Nothing to do: a foreign file at the path is Listen's
		// problem on the next start, not the exit's.
		_ = err
	}
}
