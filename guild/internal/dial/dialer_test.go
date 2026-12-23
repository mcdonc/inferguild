package dial_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/guild/internal/dial"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// Test-scale node identity. The token value is a fixture, but it is
// handled as a real secret: the secrecy test pins that it never
// leaks into logs.
const (
	testNodeID = "n_test"
	testToken  = "ntok_test_zx9secret"
)

// identity returns the jitter override that makes the backoff
// schedule deterministic: wait exactly the computed backoff.
func identity() func(time.Duration) time.Duration {
	return func(d time.Duration) time.Duration { return d }
}

// syncBuffer is a mutex-guarded buffer for loggers read while the
// dialer's goroutines still write (the hub's test suite pattern).
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// newLogger builds a Debug-level text logger into buf.
func newLogger(buf *syncBuffer) *slog.Logger {
	return slog.New(
		slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}),
	)
}

// testConfig builds the dialer config used against the real hub:
// tiny deterministic backoff and a sub-second heartbeat override.
// Tests pass the hub's URL separately.
func testConfig() dial.Config {
	return dial.Config{
		Credentials: stubCreds{id: testNodeID, tok: testToken},
		Capacity:    testCapacity,
		Daemon: protocol.DaemonReport{
			Name:    "daemon",
			Version: "test",
			Engine:  "unwired",
			OS:      "linux",
		},
		MinBackoff: 5 * time.Millisecond,
		MaxBackoff: 20 * time.Millisecond,
		Jitter:     identity(),
		Heartbeat:  25 * time.Millisecond,
	}
}

// testCapacity is the library tests' own advertisement content —
// the dialer's shipped stub is gone (#21 deleted it), so the tests
// supply a frame the way main does: a visibly live node with an
// honest cpu label and nothing loaded.
func testCapacity() *protocol.Capacity {
	return &protocol.Capacity{
		State: protocol.NodeStateActive,
		GPU:   protocol.GPUReport{Name: "cpu", Backend: "cpu"},
		Queue: protocol.QueueReport{},
		Tiers: []string{"open"},
	}
}

// startTestHub mounts a real hub behind a real httptest server —
// the acceptance shape from issue #12: a real guildhall, not a fake.
func startTestHub(
	t *testing.T,
	mutate func(*hub.Config),
) (*hub.Hub, *httptest.Server) {
	t.Helper()
	cfg := hub.Config{Tokens: map[string]string{testNodeID: testToken}}
	if mutate != nil {
		mutate(&cfg)
	}
	h := hub.New(cfg)
	srv := httptest.NewServer(h.Handler())
	t.Cleanup(func() {
		h.Close()
		srv.Close()
	})
	return h, srv
}

// runDialer runs d until the test ends or stop is called, and
// returns a function that cancels it and waits for Run to return.
func runDialer(t *testing.T, d *dial.Dialer) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(cancel)
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return within 2s of cancellation")
			return nil
		}
	}
}

// poll waits for cond to hold, failing the test on deadline.
func poll(t *testing.T, what string, deadline time.Duration, cond func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}

// TestConnectRegistersNode is the happy path: a real hub, a real
// dialer — hello, welcome, and the node active in the guildhall's
// registry with its advertisement (issue #12's acceptance).
func TestConnectRegistersNode(t *testing.T) {
	h, srv := startTestHub(t, nil)
	cfg := testConfig()
	cfg.URL = srv.URL + "/node"
	d := dial.New(cfg)
	stop := runDialer(t, d)

	poll(t, "node to appear in the registry", 2*time.Second, func() bool {
		n, ok := h.Get(testNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	n, _ := h.Get(testNodeID)
	if n.LastSeen.IsZero() {
		t.Error("registry LastSeen is zero after the first capacity")
	}
	// The tests' advertisement, pinned through the wire: active, cpu
	// (never an overclaim), nothing measured or loaded, empty queue,
	// open tier only.
	c := n.Capacity
	if c == nil {
		t.Fatal("registry capacity is nil")
	}
	if c.GPU.Name != "cpu" || c.GPU.Backend != "cpu" {
		t.Errorf("test GPU = %+v, want the fixture's cpu/cpu", c.GPU)
	}
	if len(c.Models) != 0 || len(c.Bench) != 0 || c.Queue.Depth != 0 {
		t.Errorf(
			"fixture advertises work it cannot do: models=%d bench=%d queue=%d",
			len(c.Models),
			len(c.Bench),
			c.Queue.Depth,
		)
	}
	if len(c.Tiers) != 1 || c.Tiers[0] != "open" {
		t.Errorf("stub tiers = %v, want [open] (phase 0)", c.Tiers)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestHeartbeatCadence pins that the advertisement cadence follows
// the heartbeat (the override in tests), not a free-running ticker:
// a fast heartbeat advances the registry's LastSeen, a slow one
// does not.
func TestHeartbeatCadence(t *testing.T) {
	h, srv := startTestHub(t, nil)
	cfg := testConfig()
	cfg.URL = srv.URL + "/node"
	d := dial.New(cfg)
	stop := runDialer(t, d)

	poll(t, "first capacity", 2*time.Second, func() bool {
		n, ok := h.Get(testNodeID)
		return ok && n.State == protocol.NodeStateActive
	})
	first, _ := h.Get(testNodeID)
	time.Sleep(120 * time.Millisecond) // ~5 ticks at 25ms
	second, _ := h.Get(testNodeID)
	if !second.LastSeen.After(first.LastSeen) {
		t.Error("LastSeen did not advance over 120ms of 25ms heartbeats")
	}
	stop()

	// Control: a 10s heartbeat sends exactly the one immediate
	// advertisement; nothing else touches LastSeen within the window
	// (the hub pings at 20s).
	cfg.Heartbeat = 10 * time.Second
	cfg.Capacity = func() *protocol.Capacity {
		// A distinctive advertisement: its arrival in the registry is
		// d2's first capacity, unambiguously — the stale phase-1 entry
		// can satisfy a State poll, but not this marker (replacement
		// takes the entry over without passing through offline).
		return &protocol.Capacity{
			State: protocol.NodeStateActive,
			GPU:   protocol.GPUReport{Name: "slow-control", Backend: "cpu"},
			Tiers: []string{"open"},
		}
	}
	d2 := dial.New(cfg)
	stop2 := runDialer(t, d2)
	poll(t, "first capacity (slow)", 2*time.Second, func() bool {
		n, ok := h.Get(testNodeID)
		return ok && n.Capacity != nil && n.Capacity.GPU.Name == "slow-control"
	})
	a, _ := h.Get(testNodeID)
	time.Sleep(150 * time.Millisecond)
	b, _ := h.Get(testNodeID)
	if !b.LastSeen.Equal(a.LastSeen) {
		t.Error(
			"LastSeen advanced with a 10s heartbeat — cadence is not honored",
		)
	}
	stop2()
}

// TestRetryAfterDialFailure pins the reconnect loop against a dead
// guildhall: attempts continue forever on the (compounding)
// schedule — several within the window, and no hot loop.
func TestRetryAfterDialFailure(t *testing.T) {
	// A listener that accepts and immediately closes: the dial
	// itself fails, never the handshake.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var conns atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			c.Close()
		}
	}()
	t.Cleanup(func() { ln.Close() })

	cfg := testConfig()
	cfg.URL = "ws://" + ln.Addr().String() + "/node"
	cfg.MinBackoff = 10 * time.Millisecond
	cfg.MaxBackoff = 40 * time.Millisecond
	d := dial.New(cfg)
	stop := runDialer(t, d)

	time.Sleep(500 * time.Millisecond)
	got := conns.Load()
	// Compounding schedule: ~12 attempts in 500ms. A hot loop gives
	// 50+; a stalled loop gives 1.
	if got < 6 {
		t.Errorf("only %d dial attempts in 500ms — not retrying", got)
	}
	if got > 40 {
		t.Errorf(
			"%d dial attempts in 500ms — retrying faster than the schedule",
			got,
		)
	}
	if err := stop(); err != nil && err != context.Canceled {
		t.Errorf("Run returned %v, want context.Canceled", err)
	}
}

// TestBackoffResetsAfterCleanSession pins the reset rule: a
// connection whose handshake completed counts as success, so a
// guildhall that welcomes then dies is retried at the floor every
// time, not on a compounding schedule.
func TestBackoffResetsAfterCleanSession(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		if hello := f.readHello(conn); hello != nil &&
			hello.NodeID != testNodeID {
			f.t.Errorf("hello node_id = %q, want %q", hello.NodeID, testNodeID)
		}
		f.send(conn, welcomeFrame())
		conn.Close(websocket.StatusNormalClosure, "restart")
	})
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.MinBackoff = 10 * time.Millisecond
	cfg.MaxBackoff = 80 * time.Millisecond
	d := dial.New(cfg)
	stop := runDialer(t, d)

	time.Sleep(250 * time.Millisecond)
	got := f.conns.Load()
	// Floor resets each time: ~25 attempts in 250ms. Compounding
	// (10+20+40+80...) gives at most 7.
	if got < 15 {
		t.Errorf(
			"only %d connections in 250ms — backoff is compounding across clean "+
				"sessions",
			got,
		)
	}
	if got > 60 {
		t.Errorf("%d connections in 250ms — faster than the floor", got)
	}
	stop()
}

// TestAuthFailedRetries uses the real hub with no token for this
// node: every hello is rejected auth_failed, the dialer retries on
// the backoff schedule, the code reaches its log, and the token
// reaches no log on either side.
func TestAuthFailedRetries(t *testing.T) {
	hubLog := &syncBuffer{}
	_, srv := startTestHub(t, func(c *hub.Config) {
		c.Tokens = map[string]string{"n_other": "ntok_other"}
		c.Log = newLogger(hubLog)
	})
	dialLog := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = srv.URL + "/node"
	cfg.Log = newLogger(dialLog)
	d := dial.New(cfg)
	stop := runDialer(t, d)

	poll(t, "repeated auth failures", 2*time.Second, func() bool {
		return strings.Count(hubLog.String(), "auth failed") >= 3
	})
	if !strings.Contains(dialLog.String(), protocol.CodeAuthFailed) {
		t.Error(
			"the dialer's log never names auth_failed — the operator's clue is missing",
		)
	}
	// Bearer secrecy, both sides.
	if strings.Contains(dialLog.String(), testToken) {
		t.Error("the dialer's log contains the token")
	}
	if strings.Contains(hubLog.String(), testToken) {
		t.Error("the hub's log contains the token")
	}
	stop()
}

// TestGuildhallRestart pins the reconnect promise: the guildhall
// goes away (its session is closed), comes back on the same
// address, and the daemon reconnects and re-advertises — the
// registry of the new hub shows it active again.
func TestGuildhallRestart(t *testing.T) {
	var current atomic.Value
	hub1 := hub.New(
		hub.Config{Tokens: map[string]string{testNodeID: testToken}},
	)
	current.Store(hub1.Handler())
	srv := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			current.Load().(http.Handler).ServeHTTP(w, r)
		}),
	)
	t.Cleanup(srv.Close)

	hub2 := hub.New(
		hub.Config{Tokens: map[string]string{testNodeID: testToken}},
	)
	cfg := testConfig()
	cfg.URL = srv.URL + "/node"
	d := dial.New(cfg)
	stop := runDialer(t, d)

	poll(t, "node connected to the first hub", 2*time.Second, func() bool {
		n, ok := hub1.Get(testNodeID)
		return ok && n.Connected
	})
	// The restart: new hub answers the endpoint, old hub tears its
	// session down — a process dying and its successor taking the
	// port, from the daemon's side of the socket.
	hub2Handler := hub2.Handler()
	current.Store(hub2Handler)
	hub1.Close()

	poll(t, "node re-registered on the second hub", 2*time.Second, func() bool {
		n, ok := hub2.Get(testNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive
	})
	if n, _ := hub1.Get(testNodeID); n.State != hub.StateOffline {
		t.Errorf("old hub shows state %q, want offline", n.State)
	}
	stop()
}

// fakeGuildhall is a scriptable guildhall for the frames the real
// hub cannot be made to send a v1 dialer (a future-version welcome,
// silent bad frames) — every frame it sends is protocol.Marshal'd,
// so no fixture drifts from the wire.
type fakeGuildhall struct {
	t      *testing.T
	srv    *httptest.Server
	conns  atomic.Int64
	script func(f *fakeGuildhall, conn *websocket.Conn)
	hold   chan struct{}
}

// startFake serves one script per connection.
func startFake(
	t *testing.T,
	script func(*fakeGuildhall, *websocket.Conn),
) *fakeGuildhall {
	t.Helper()
	f := &fakeGuildhall{t: t, script: script, hold: make(chan struct{})}
	f.srv = httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			f.conns.Add(1)
			f.script(f, conn)
			conn.CloseNow()
		}),
	)
	t.Cleanup(func() {
		close(f.hold)
		f.srv.Close()
	})
	return f
}

// url returns the /node WebSocket URL.
func (f *fakeGuildhall) url() string { return f.srv.URL + "/node" }

// readHello reads and decodes the first frame, failing the test on
// anything that is not the dialer's hello. A read error returns nil
// quietly: the dialer tears connections down during retries and at
// shutdown, and an EOF on an abandoned connection is not a protocol
// event — scripts no-op on nil, and the test's behavioral
// assertions (retries happen) still catch a dialer that never says
// hello.
func (f *fakeGuildhall) readHello(conn *websocket.Conn) *protocol.Hello {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	typ, b, err := conn.Read(ctx)
	if err != nil {
		return nil
	}
	if typ != websocket.MessageText {
		f.t.Errorf("hello frame type = %v, want text", typ)
		return nil
	}
	msg, err := protocol.Decode(b)
	if err != nil {
		f.t.Errorf("decode hello: %v", err)
		return nil
	}
	hello, ok := msg.(*protocol.Hello)
	if !ok {
		f.t.Errorf("first frame is %T, want *protocol.Hello", msg)
		return nil
	}
	if hello.V != protocol.Version {
		f.t.Errorf("hello.v = %d, want %d", hello.V, protocol.Version)
	}
	return hello
}

// send marshals and writes one frame.
func (f *fakeGuildhall) send(conn *websocket.Conn, msg protocol.Message) {
	b, err := protocol.Marshal(msg)
	if err != nil {
		f.t.Errorf("marshal %T: %v", msg, err)
		return
	}
	f.sendRaw(conn, b)
}

// sendRaw writes bytes the fake guildhall crafted itself. Write
// errors are quiet: the dialer abandons connections during retries
// and shutdown, and a write to a closed socket is that, not a
// protocol event.
func (f *fakeGuildhall) sendRaw(conn *websocket.Conn, b []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = conn.Write(ctx, websocket.MessageText, b)
}

// welcomeFrame is the guildhall's side of §1.
func welcomeFrame() *protocol.Welcome {
	now := time.Now().UTC()
	return &protocol.Welcome{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeWelcome,
			MID:  "fake_w",
			TS:   now,
		},
		HeartbeatS:     1,
		CatalogVersion: 0,
		ServerTime:     now,
	}
}

// errorFrame is §7's session-level rejection.
func errorFrame(code string) *protocol.Error {
	return &protocol.Error{
		Envelope: protocol.Envelope{
			V:    protocol.Version,
			Type: protocol.TypeError,
			MID:  "fake_e",
			TS:   time.Now().UTC(),
		},
		Code:    code,
		Message: "fake guildhall rejection",
	}
}

// TestRejectedHelloRetries pins the reaction to session-level
// rejections in the handshake: close, retry on the schedule — for
// unsupported_version (§7) and for a welcome at a version this
// build cannot speak (the N−1 rule read from the daemon's side).
func TestRejectedHelloRetries(t *testing.T) {
	for name, reply := range map[string]func(
		f *fakeGuildhall, conn *websocket.Conn,
	){
		"unsupported_version error": func(f *fakeGuildhall, conn *websocket.Conn) {
			f.readHello(conn)
			f.send(conn, errorFrame(protocol.CodeUnsupportedVersion))
			conn.Close(websocket.StatusPolicyViolation, protocol.CodeUnsupportedVersion)
		},
		"welcome from the future": func(f *fakeGuildhall, conn *websocket.Conn) {
			f.readHello(conn)
			w := welcomeFrame()
			w.V = protocol.Version + 1
			// Raw json, not protocol.Marshal: a future-version guildhall
			// writes bytes this build's Marshal refuses on purpose —
			// that refusal is exactly what the dialer must survive.
			b, err := json.Marshal(w)
			if err != nil {
				f.t.Fatalf("marshal future welcome: %v", err)
			}
			f.sendRaw(conn, b)
			conn.Close(websocket.StatusNormalClosure, "")
		},
		"first frame is not welcome": func(f *fakeGuildhall, conn *websocket.Conn) {
			f.readHello(conn)
			f.send(conn, &protocol.Capacity{
				Envelope: protocol.Envelope{
					V: protocol.Version, Type: protocol.TypeCapacity,
					MID: "fake_c", TS: time.Now().UTC(),
				},
				State: protocol.NodeStateActive,
			})
			conn.Close(websocket.StatusNormalClosure, "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := startFake(t, reply)
			cfg := testConfig()
			cfg.URL = f.url()
			d := dial.New(cfg)
			stop := runDialer(t, d)
			poll(t, "retry after rejection", 2*time.Second, func() bool {
				return f.conns.Load() >= 2
			})
			stop()
		})
	}
}

// TestWelcomeTimeout pins the handshake deadline: a guildhall that
// never answers hello gets one WelcomeWait, then a redial.
func TestWelcomeTimeout(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		<-f.hold // never answer
	})
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.WelcomeWait = 40 * time.Millisecond
	d := dial.New(cfg)
	stop := runDialer(t, d)
	poll(t, "redial after welcome timeout", 2*time.Second, func() bool {
		return f.conns.Load() >= 2
	})
	stop()
}

// TestBadFramesNotFatal pins the steady-state tolerance: a guildhall
// that sends garbage text and a binary frame keeps its session —
// the daemon logs, survives, and keeps advertising.
func TestBadFramesNotFatal(t *testing.T) {
	var capacity atomic.Int64
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		// Junk on the wire, both failure shapes at once.
		wctx, wcancel := context.WithTimeout(
			context.Background(),
			2*time.Second,
		)
		defer wcancel()
		if err := conn.Write(
			wctx,
			websocket.MessageText,
			[]byte("this is not json"),
		); err != nil {
			f.t.Errorf("write garbage: %v", err)
		}
		if err := conn.Write(
			wctx,
			websocket.MessageBinary,
			[]byte{0x00, 0x01},
		); err != nil {
			f.t.Errorf("write binary: %v", err)
		}
		// Read until the session ends; count capacity frames.
		rctx, rcancel := context.WithCancel(context.Background())
		defer rcancel()
		go func() { <-f.hold; rcancel() }()
		for {
			typ, b, err := conn.Read(rctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			if msg, derr := protocol.Decode(b); derr == nil {
				if _, ok := msg.(*protocol.Capacity); ok {
					capacity.Add(1)
				}
			}
		}
	})
	cfg := testConfig()
	cfg.URL = f.url()
	d := dial.New(cfg)
	stop := runDialer(t, d)
	poll(t, "capacity to keep flowing after junk", 2*time.Second, func() bool {
		return capacity.Load() >= 3
	})
	if f.conns.Load() != 1 {
		t.Errorf(
			"connections = %d, want 1 — the session should survive bad frames",
			f.conns.Load(),
		)
	}
	stop()
}

// TestHalfOpenDetection pins the outbound liveness: a guildhall
// that stops reading answers no pings, so the daemon's own ping
// loop detects the half-open connection and redials.
func TestHalfOpenDetection(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		<-f.hold // hold the socket open, read nothing: the deaf guildhall
	})
	logBuf := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Log = newLogger(logBuf)
	cfg.PingInterval = 20 * time.Millisecond
	cfg.PingTimeout = 25 * time.Millisecond
	cfg.MaxMisses = 3
	d := dial.New(cfg)
	stop := runDialer(t, d)
	poll(t, "redial after missed pings", 2*time.Second, func() bool {
		return f.conns.Load() >= 2
	})
	if !strings.Contains(logBuf.String(), "missed pings") {
		t.Error("the log never reports the missed pings")
	}
	stop()
}

// TestWireHeartbeatHonored pins the wire cadence end-to-end: with
// no Config override, the daemon advertises on welcome.heartbeat_s —
// the fake's welcome says 1s, so a second capacity frame arrives
// only if the wire value (not a free-running or override-driven
// ticker) drives the loop. This test alone would not catch a
// dropped seconds conversion; session_internal_test.go's
// TestDecodeWelcomeWireCadence owns that half of the pair.
func TestWireHeartbeatHonored(t *testing.T) {
	var capacity atomic.Int64
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		rctx, rcancel := context.WithCancel(context.Background())
		defer rcancel()
		go func() { <-f.hold; rcancel() }()
		for {
			typ, b, err := conn.Read(rctx)
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			if msg, derr := protocol.Decode(b); derr == nil {
				if _, ok := msg.(*protocol.Capacity); ok {
					capacity.Add(1)
				}
			}
		}
	})
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Heartbeat = 0 // honor the wire: the fake's welcome says 1s
	d := dial.New(cfg)
	stop := runDialer(t, d)
	poll(
		t,
		"a second capacity on the wire heartbeat",
		3*time.Second,
		func() bool {
			return capacity.Load() >= 2
		},
	)
	if f.conns.Load() != 1 {
		t.Errorf("connections = %d, want 1", f.conns.Load())
	}
	stop()
}

// TestNilCapacityCallbackSkipped pins the nil guard: a Capacity
// callback returning nil is logged and skipped, not a nil-dereference
// panic in the capacity goroutine — which would kill the whole test
// process, so this test passing at all is the assertion.
func TestNilCapacityCallbackSkipped(t *testing.T) {
	f := startFake(t, func(f *fakeGuildhall, conn *websocket.Conn) {
		f.readHello(conn)
		f.send(conn, welcomeFrame())
		<-f.hold // keep the session alive; nothing more to do
	})
	logBuf := &syncBuffer{}
	cfg := testConfig()
	cfg.URL = f.url()
	cfg.Log = newLogger(logBuf)
	cfg.Capacity = func() *protocol.Capacity { return nil }
	d := dial.New(cfg)
	stop := runDialer(t, d)
	poll(t, "the nil-capacity warning", 2*time.Second, func() bool {
		return strings.Contains(logBuf.String(), "returned nil")
	})
	if f.conns.Load() != 1 {
		t.Errorf(
			"connections = %d, want 1 — a nil advertisement must not end the session",
			f.conns.Load(),
		)
	}
	stop()
}

// TestConfigErrors pins fail-fast: an empty URL or nil credentials
// returns an error instead of retrying forever.
func TestConfigErrors(t *testing.T) {
	for name, mutate := range map[string]func(*dial.Config){
		"no URL":         func(c *dial.Config) { c.URL = "" },
		"no credentials": func(c *dial.Config) { c.Credentials = nil },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := testConfig()
			cfg.URL = "ws://127.0.0.1:1/node" // would fail if dialed
			mutate(&cfg)
			d := dial.New(cfg)
			ctx, cancel := context.WithTimeout(
				context.Background(),
				100*time.Millisecond,
			)
			defer cancel()
			err := d.Run(ctx)
			if err == nil || !strings.Contains(err.Error(), "dial: ") {
				// A retry-forever bug surfaces as a context deadline
				// error here instead — pinned by the prefix check.
				t.Errorf("want a dial: configuration error, got %v", err)
			}
		})
	}
}

// TestInvalidCapacityFrameSkipped pins §3's shape validation at the
// wire: a frame with an unknown state, a tier phase 0 does not
// serve, or a body over the hub's read limit is never sent — the
// registry stores nothing from it — while the session itself stays
// up, and the callback's next good frame lands normally. The
// pluggable callback can return anything; the dialer is the one
// that keeps a bad frame off the wire.
func TestInvalidCapacityFrameSkipped(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*protocol.Capacity)
	}{
		{"unknown state", func(c *protocol.Capacity) { c.State = "flying" }},
		{"bad memory model", func(c *protocol.Capacity) {
			c.GPU.MemoryModel = "spectrum"
		}},
		{"wrong tier", func(c *protocol.Capacity) { c.Tiers = []string{"secret"} }},
		{"oversize frame", func(c *protocol.Capacity) {
			c.Bench = map[string]float64{strings.Repeat("x", 2<<20): 1}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := startTestHub(t, nil)
			var bad atomic.Bool
			bad.Store(true) // bad frames until the flip
			cfg := testConfig()
			cfg.URL = srv.URL + "/node"
			cfg.Capacity = func() *protocol.Capacity {
				c := testCapacity()
				if bad.Load() {
					tc.mutate(c)
				}
				return c
			}
			d := dial.New(cfg)
			stop := runDialer(t, d)
			defer stop()

			poll(t, "node to connect", 2*time.Second, func() bool {
				n, ok := h.Get(testNodeID)
				return ok && n.Connected
			})
			// Bad frames only: past several heartbeats, nothing
			// was stored.
			time.Sleep(100 * time.Millisecond)
			if n, _ := h.Get(testNodeID); n.Capacity != nil {
				t.Fatalf("registry stored the invalid frame: %+v", n.Capacity)
			}
			// The fix lands on the next beat.
			bad.Store(false)
			poll(t, "the good frame to land", 2*time.Second, func() bool {
				n, _ := h.Get(testNodeID)
				return n.Capacity != nil && n.State == protocol.NodeStateActive
			})
		})
	}
}

// TestRejectedFrameLogsOncePerStreak pins the log discipline the
// validation failure path owes a stuck callback: one Error when the
// bad streak starts, silence after (Debug does not print at the
// default level), and a fresh Error when a passing frame resets the
// streak and a new one begins — never a line per heartbeat.
func TestRejectedFrameLogsOncePerStreak(t *testing.T) {
	h, srv := startTestHub(t, nil)
	var bad atomic.Bool
	bad.Store(true)
	cfg := testConfig()
	cfg.URL = srv.URL + "/node"
	cfg.Heartbeat = 15 * time.Millisecond
	logBuf := &lockedBuffer{}
	cfg.Log = slog.New(slog.NewTextHandler(logBuf, nil))
	cfg.Capacity = func() *protocol.Capacity {
		c := testCapacity()
		if bad.Load() {
			c.State = "flying"
		}
		return c
	}
	d := dial.New(cfg)
	stop := runDialer(t, d)
	defer stop()

	count := func() int {
		return strings.Count(logBuf.String(), "capacity frame rejected")
	}
	poll(
		t,
		"the streak's first Error",
		2*time.Second,
		func() bool { return count() == 1 },
	)
	time.Sleep(80 * time.Millisecond) // several heartbeats of bad frames
	if got := count(); got != 1 {
		t.Errorf(
			"logged %d rejections during the streak, want 1 (Debug stays quiet)",
			got,
		)
	}

	bad.Store(false) // a good frame resets the streak
	poll(t, "the good frame to land", 2*time.Second, func() bool {
		n, _ := h.Get(testNodeID)
		return n.Capacity != nil
	})
	bad.Store(true) // a new streak earns one fresh Error
	poll(
		t,
		"the second streak's Error",
		2*time.Second,
		func() bool { return count() == 2 },
	)
	if got := count(); got > 2 {
		t.Errorf("logged %d rejections total, want 2 (one per streak)", got)
	}
}

// lockedBuffer is a mutex-guarded buffer for loggers read while the
// session's goroutines still write (the engine suite's pattern) —
// the -race-detector answer to a log read from the test goroutine.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServingWithoutCapacitySource pins the status read's guard
// (#55): Serving is reachable from the control socket before Run
// ever validates Config.Capacity, and a panic there would kill the
// daemon answering `guild status`. A dialer wired with no capacity
// source reports the honest nothing.
func TestServingWithoutCapacitySource(t *testing.T) {
	d := dial.New(dial.Config{Credentials: stubCreds{id: "n_1", tok: "tok"}})
	sv := d.Serving()
	if sv.Connected || sv.State != "" || len(sv.Models) != 0 || sv.Depth != 0 {
		t.Errorf(
			"Serving with no capacity source = %+v, want the empty honest shape",
			sv,
		)
	}
	if sv.NodeID != "n_1" {
		t.Errorf("Serving NodeID = %q, want n_1", sv.NodeID)
	}
}

// stubCreds is a fixed identity for tests that need a non-nil
// dial.Credentials but no state dir. The real thing is the state
// dir's node.json (#250).
type stubCreds struct{ id, tok string }

func (s stubCreds) Current() (string, string, bool) { return s.id, s.tok, true }
func (s stubCreds) Save(string, string) error       { return nil }
func (s stubCreds) Clear() error                    { return nil }
