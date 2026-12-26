package hub_test

import (
	"errors"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

func testJobStart(jobID string) *protocol.JobStart {
	return &protocol.JobStart{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobStart,
			MID: "rl_1", TS: time.Now().UTC(),
		},
		Job:   jobID,
		Model: "m-q4",
		Request: protocol.ChatRequest{
			Messages: []protocol.ChatMessage{
				{Role: "user", Content: []byte(`"hello"`)},
			},
		},
	}
}

func connectNode(
	t *testing.T,
	srv *httptest.Server,
	nodeID string,
) *testClient {
	t.Helper()
	c := dialNode(t, srv, true)
	c.send(t, testHello(nodeID, testToken))
	expectWelcome(t, c)
	return c
}

func TestSendDeliversToLiveSession(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv, testNodeID)

	if err := h.Send(testNodeID, testJobStart("j_1")); err != nil {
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

	if err := h.Send("n_nope", testJobStart("j_1")); !errors.Is(
		err,
		hub.ErrNodeOffline,
	) {
		t.Fatalf("unknown node: want ErrNodeOffline, got %v", err)
	}

	c := connectNode(t, srv, testNodeID)
	c.close()
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected
	})
	if err := h.Send(testNodeID, testJobStart("j_1")); !errors.Is(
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
	held := newHeldCatalog(1)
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
	waitFor(t, 2*time.Second, func() bool {
		n, ok := h.Get(testNodeID)
		return ok && n.Connected
	})

	sent := make(chan error, 1)
	go func() { sent <- h.Send(testNodeID, testJobStart("j_1")) }()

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
	held := newHeldCatalog(1)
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
	go func() { sent <- h.Send(testNodeID, testJobStart("j_1")) }()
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

// waitForFrame polls until the recorder holds want.
func (f *frameRecorder) waitForFrame(t *testing.T, want string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, got := range f.recorded() {
			if got == want {
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("frame %q not recorded; have %v", want, f.recorded())
}

func TestOnFrameReceivesUnhandledFrames(t *testing.T) {
	rec := &frameRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnFrame = rec.onFrame
	})
	c := connectNode(t, srv, testNodeID)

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
	c := connectNode(t, srv, testNodeID)

	c.sendRaw(t, mustJSON(map[string]any{
		"v": protocol.Version, "type": "model.load", "mid": "bd_9",
		"ts": time.Now().UTC().Format(time.RFC3339Nano), "model": "m-q4",
	}))
	waitFor(t, 2*time.Second, func() bool {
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

func (d *downRecorder) count(nodeID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, id := range d.downs {
		if id == nodeID {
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
	c := connectNode(t, srv, testNodeID)
	c.close()
	waitFor(
		t,
		2*time.Second,
		func() bool { return down.count(testNodeID) == 1 },
	)

	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected
	})
	if got := down.count(testNodeID); got != 1 {
		t.Fatalf("OnNodeDown fired %d times for one session", got)
	}
}

func TestOnNodeDownFiresOnReplacement(t *testing.T) {
	down := &downRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnNodeDown = down.onNodeDown
	})
	c1 := connectNode(t, srv, testNodeID)
	c1.send(t, testCapacity(protocol.NodeStateActive))

	c2 := connectNode(t, srv, testNodeID)
	c2.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(
		t,
		2*time.Second,
		func() bool { return down.count(testNodeID) == 1 },
	)

	waitFor(t, 2*time.Second, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive &&
			n.Capacity != nil
	})
}

func TestAttachRewiresHandlers(t *testing.T) {
	rec := &frameRecorder{}
	down := &downRecorder{}
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv, testNodeID)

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
	waitFor(
		t,
		2*time.Second,
		func() bool { return down.count(testNodeID) == 1 },
	)
}

// TestOnFrameNilIsPlainIgnore pins the default: no callback, no
// panic, session unharmed — the pre-relay hub behavior.
func TestOnFrameNilIsPlainIgnore(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := connectNode(t, srv, testNodeID)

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
