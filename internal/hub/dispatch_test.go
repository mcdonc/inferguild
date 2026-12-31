package hub_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func testJobStart() *protocol.JobStart {
	return &protocol.JobStart{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobStart,
			MID: "rl_1", TS: time.Now().UTC(),
		},
		Job:   "j_1",
		Model: "m-q4",
		Request: protocol.ChatRequest{
			Messages: []protocol.ChatMessage{
				{Role: "user", Content: []byte(`"hello"`)},
			},
		},
	}
}

func connectNode(t *testing.T, srv *httptest.Server) *testClient {
	t.Helper()
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)
	return c
}

func TestSendDeliversToLiveSession(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv)

	if err := h.Send(
		context.Background(), testNodeID, testJobStart(),
	); err != nil {
		t.Fatalf("Send: %v", err)
	}
	msg := c.recvFrame(t, 2*time.Second)
	js, ok := msg.(*protocol.JobStart)
	if !ok {
		t.Fatalf("want job.start, got %T", msg)
	}
	if js.Job != "j_1" || js.Model != "m-q4" {
		t.Fatalf("job.start fields mangled: job=%q model=%q", js.Job, js.Model)
	}
	if js.MID != "rl_1" {
		t.Fatalf("hub rewrote the caller's mid: %q", js.MID)
	}
}

func TestSendToNodeWithoutSession(t *testing.T) {
	h, srv := startTestHub(t, nil)

	if err := h.Send(context.Background(), "n_nope", testJobStart()); !errors.Is(
		err,
		hub.ErrNodeOffline,
	) {
		t.Fatalf("unknown node: want ErrNodeOffline, got %v", err)
	}

	c := connectNode(t, srv)
	c.close()
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected
	})
	if err := h.Send(context.Background(), testNodeID, testJobStart()); !errors.Is(
		err,
		hub.ErrNodeOffline,
	) {
		t.Fatalf("disconnected node: want ErrNodeOffline, got %v", err)
	}
}

// TestSendWaitsForHandshake pins §1's frame order against the
// reconnect race: register runs before the welcome is written, so
// a dispatch that finds the entry in that window (a job.cancel
// from a killed job whose node re-dialed, a challenge dispatch
// racing a reconnect) would land ahead of the welcome — and the
// daemon's decoder treats any non-welcome first frame as a fatal
// handshake failure, tearing the fresh session down. The
// handshake is held deterministically: the catalog fake parks the
// session between register and its welcome write.
func TestSendWaitsForHandshake(t *testing.T) {
	held := newHeldCatalog()
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = held
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	// The cleanup goes in before the park wait: a waitParked
	// timeout must not leave the park holding the session
	// goroutine — hub.Close would hang the whole suite.
	t.Cleanup(held.unhold)
	held.waitParked(t)
	// Registered, handshake not finished: Send can find the session.
	testutil.WaitFor(t, func() bool {
		n, ok := h.Get(testNodeID)
		return ok && n.Connected
	})

	sent := make(chan error, 1)
	go func() {
		sent <- h.Send(context.Background(), testNodeID, testJobStart())
	}()

	// The frame must not jump the handshake: nothing reaches the
	// node while its welcome has not gone out.
	c.recvNothing(t, 150*time.Millisecond)
	held.unhold()

	expectWelcome(t, c)
	msg := c.recvFrame(t, 2*time.Second)
	if _, ok := msg.(*protocol.CatalogUpdate); !ok {
		t.Fatalf("want catalog.update, got %T", msg)
	}
	msg = c.recvFrame(t, 2*time.Second)
	js, ok := msg.(*protocol.JobStart)
	if !ok {
		t.Fatalf("want job.start after welcome, got %T", msg)
	}
	if js.Job != "j_1" {
		t.Fatalf("job.start fields mangled: job=%q", js.Job)
	}
	if err := <-sent; err != nil {
		t.Fatalf("Send after the handshake finished: %v", err)
	}
}

// TestSendFailsWhenSessionDiesMidHandshake pins the wait's other
// exit: a session whose handshake never completes (the connection
// dies before the welcome lands) answers offline, not a hang and
// not a frame the daemon cannot parse.
func TestSendFailsWhenSessionDiesMidHandshake(t *testing.T) {
	held := newHeldCatalog()
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = held
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	// The cleanup goes in before the park wait: a waitParked
	// timeout must not leave the park holding the session
	// goroutine — hub.Close would hang the whole suite.
	t.Cleanup(held.unhold)
	held.waitParked(t)

	sent := make(chan error, 1)
	go func() {
		sent <- h.Send(context.Background(), testNodeID, testJobStart())
	}()
	c.recvNothing(t, 150*time.Millisecond)

	c.close()
	held.unhold() // the welcome write fails on the dead conn
	select {
	case err := <-sent:
		if !errors.Is(err, hub.ErrNodeOffline) {
			t.Fatalf("session died mid-handshake: want ErrNodeOffline, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Send hung on a session whose handshake died")
	}
}

type frameRecorder struct {
	mu     sync.Mutex
	frames []string
}

func (f *frameRecorder) onFrame(nodeID string, msg protocol.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delta, ok := msg.(*protocol.StreamDelta)
	if !ok {
		return
	}
	f.frames = append(f.frames, nodeID+":"+delta.Text)
}

func (f *frameRecorder) recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.frames...)
}

// waitForFrame polls until the recorder holds want; on timeout it
// dumps the frames it did record.
func (f *frameRecorder) waitForFrame(t *testing.T, want string) {
	t.Helper()
	if !testutil.WaitUntil(2*time.Second, func() bool {
		for _, got := range f.recorded() {
			if got == want {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("frame %q not recorded; have %v", want, f.recorded())
	}
}

func TestOnFrameReceivesUnhandledFrames(t *testing.T) {
	rec := &frameRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnFrame = rec.onFrame
	})
	c := connectNode(t, srv)

	c.send(t, testCapacity(protocol.NodeStateActive))
	c.send(t, &protocol.StreamDelta{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeStreamDelta,
			MID: "bd_1", TS: time.Now().UTC(),
		},
		Job: "j_1", Text: "hello",
	})
	rec.waitForFrame(t, testNodeID+":hello")
	if got := len(rec.recorded()); got != 1 {
		t.Fatalf(
			"want exactly the delta recorded (capacity is the hub's own), got %d: %v",
			got,
			rec.recorded(),
		)
	}
	_ = h
}

func TestOnFrameSeesUnknownTypes(t *testing.T) {
	var mu sync.Mutex
	unknown := 0
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnFrame = func(nodeID string, msg protocol.Message) {
			mu.Lock()
			defer mu.Unlock()
			if _, ok := msg.(*protocol.Unknown); ok {
				unknown++
			}
		}
	})
	c := connectNode(t, srv)

	c.sendRaw(t, mustJSON(map[string]any{
		"v": protocol.Version, "type": "model.load", "mid": "bd_9",
		"ts": time.Now().UTC().Format(time.RFC3339Nano), "model": "m-q4",
	}))
	testutil.WaitFor(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return unknown == 1
	})
	_ = h
}

type downRecorder struct {
	mu    sync.Mutex
	downs []string
}

func (d *downRecorder) onNodeDown(nodeID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.downs = append(d.downs, nodeID)
}

func (d *downRecorder) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, id := range d.downs {
		if id == testNodeID {
			n++
		}
	}
	return n
}

func TestOnNodeDownFiresOnDisconnect(t *testing.T) {
	down := &downRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnNodeDown = down.onNodeDown
	})
	c := connectNode(t, srv)
	c.close()
	testutil.WaitFor(
		t,
		func() bool { return down.count() == 1 },
	)

	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected
	})
	if got := down.count(); got != 1 {
		t.Fatalf("OnNodeDown fired %d times for one session", got)
	}
}

func TestOnNodeDownFiresOnReplacement(t *testing.T) {
	down := &downRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnNodeDown = down.onNodeDown
	})
	c1 := connectNode(t, srv)
	c1.send(t, testCapacity(protocol.NodeStateActive))

	c2 := connectNode(t, srv)
	c2.send(t, testCapacity(protocol.NodeStateActive))
	testutil.WaitFor(
		t,
		func() bool { return down.count() == 1 },
	)

	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive &&
			n.Capacity != nil
	})
}

func TestAttachRewiresHandlers(t *testing.T) {
	rec := &frameRecorder{}
	down := &downRecorder{}
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv)

	h.Attach(rec.onFrame, down.onNodeDown)

	c.send(t, &protocol.StreamDelta{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeStreamDelta,
			MID: "bd_2", TS: time.Now().UTC(),
		},
		Job: "j_1", Text: "after attach",
	})
	rec.waitForFrame(t, testNodeID+":after attach")
	c.close()
	testutil.WaitFor(
		t,
		func() bool { return down.count() == 1 },
	)
}

// TestOnFrameNilIsPlainIgnore pins the default: no callback, no
// panic, session unharmed — the pre-relay hub behavior.
func TestOnFrameNilIsPlainIgnore(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv)

	c.send(t, &protocol.StreamDone{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeStreamDone,
			MID: "bd_3", TS: time.Now().UTC(),
		},
		Job: "j_1", FinishReason: "stop",
	})

	c.sendRaw(t, mustJSON(map[string]any{
		"v": protocol.Version, "type": protocol.TypeCapacity, "mid": "bd_4",
		"ts": time.Now().UTC().Format(time.RFC3339Nano), "state": "bogus",
	}))
	expectError(t, c, protocol.CodeBadMessage)
	_ = h
}

// pinnedBufListener pins the socket buffers of every accepted
// connection to a few KB. TestSendBoundedByContext needs the hub's
// write to block in flight, and the kernel's default buffers absorb
// frames up to a few MB; pinning them down makes a modest frame
// block deterministically on any machine.
type pinnedBufListener struct{ net.Listener }

// Accept pins the buffers on each accepted connection. The errors
// are ignored: a failure leaves the buffers at their defaults, which
// only widens the frame needed to block the write, and the test's
// assertions fail loudly if that happens.
func (l pinnedBufListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcp, ok := c.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(4096)
		_ = tcp.SetWriteBuffer(4096)
	}
	return c, nil
}

// TestSendBoundedByContext pins #508: a node that accepts the
// connection and stops reading cannot hold Send past the caller's
// bound. Both ends pin their socket buffers to a few KB, so the
// hub's write of a 256 KB frame blocks in flight — the frame is far
// over the buffers and the client never reads — while marshaling the
// frame stays fast (tens of ms even under -race). The bound expires
// while the write is in flight, the one expiry path that tears the
// connection down, so Send must answer the caller at the bound and
// the registry must drop the node.
func TestSendBoundedByContext(t *testing.T) {
	h := hub.New(hub.Config{
		Tokens: map[string]string{testNodeID: testToken},
	})
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(h.Handler())
	srv.Listener = pinnedBufListener{raw}
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		h.Close()
	})

	// The client pins its receive buffer too, so the window the hub
	// writes into stays a few KB as well.
	transport := &http.Transport{
		DialContext: func(
			ctx context.Context, network, addr string,
		) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			if tcp, ok := c.(*net.TCPConn); ok {
				_ = tcp.SetReadBuffer(4096)
			}
			return c, nil
		},
	}
	dctx, dcancel := context.WithTimeout(
		context.Background(), 5*time.Second,
	)
	dopts := &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: transport},
	}
	conn, _, err := websocket.Dial(dctx, srv.URL+"/node", dopts)
	dcancel()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })

	b, err := protocol.Marshal(testHello(testNodeID, testToken))
	if err != nil {
		t.Fatal(err)
	}
	err = conn.Write(context.Background(), websocket.MessageText, b)
	if err != nil {
		t.Fatal(err)
	}
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.Connected
	})

	// 256 KB marshals in tens of ms even under -race, far inside the
	// bound, and far over the pinned buffers, so the write blocks.
	msg := testJobStart()
	msg.Request.Messages[0].Content =
		[]byte(`"` + strings.Repeat("n", 256<<10) + `"`)

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = h.Send(ctx, testNodeID, msg)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Send to a node that stopped reading succeeded")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Send to a stalled node: want DeadlineExceeded, got %v", err)
	}
	// The write blocked for the full bound: Send answered at the
	// bound, not before it and not at some later liveness kill.
	if elapsed < time.Second {
		t.Fatalf("Send answered after %v, before the 1s bound", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Send held for %v past the context bound", elapsed)
	}
	// The bound expired while the frame was in flight: the write's
	// teardown closed the connection and the registry drops the node.
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return !ok || !n.Connected
	})
}

// TestSendWaitsForHandshakeHonorsContext pins the other half of
// #508: even while the frame waits on a held handshake, the
// caller's bound answers.
func TestSendWaitsForHandshakeHonorsContext(t *testing.T) {
	held := newHeldCatalog()
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Catalog = held
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	t.Cleanup(held.unhold)
	held.waitParked(t)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := h.Send(ctx, testNodeID, testJobStart())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf(
			"Send while the handshake was held: want DeadlineExceeded, got %v",
			err,
		)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("Send answered before the context bound ran out")
	}
	// The bound expired while the frame waited on the handshake: no
	// write was attempted, so the session is untouched and the node
	// stays connected. The teardown happens only when a write is in
	// flight.
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.Connected
	})
}
