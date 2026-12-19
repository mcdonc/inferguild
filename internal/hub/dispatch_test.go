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

// testJobStart builds a dispatchable job.start — Send requires the
// complete envelope, the relay's own job when it lands.
func testJobStart(jobID string) *protocol.JobStart {
	return &protocol.JobStart{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeJobStart,
			MID: "rl_1", TS: time.Now().UTC(),
		},
		Job:   jobID,
		Model: "m-q4",
		Tier:  "open",
		Request: protocol.ChatRequest{
			Messages: []protocol.ChatMessage{
				{Role: "user", Content: []byte(`"hello"`)},
			},
		},
	}
}

// connectNode dials, handshakes, and returns the ready client.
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

// TestSendDeliversToLiveSession pins the dispatch half: Send writes
// the caller's frame verbatim to node_id's session, and Marshal's
// envelope checks are the caller's contract (mid is the relay's, not
// the hub's — the hub stays content-blind and stamps nothing).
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

// TestSendToNodeWithoutSession pins the stale-dispatch answer:
// unknown node and disconnected node both get ErrNodeOffline, not a
// protocol error — rerouting is the caller's call.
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

// frameRecorder is OnFrame in a test: the text of every stream
// delta, prefixed with its node id. It must tolerate any frame —
// OnFrame is content-blind and sees more than deltas.
type frameRecorder struct {
	mu     sync.Mutex
	frames []string // "nodeID:delta text"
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

// recorded returns a copy of the captured frames.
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

// TestOnFrameReceivesUnhandledFrames pins the content-blind hand-off:
// stream frames reach OnFrame with the node id; capacity does not
// (the hub acts on it — the registry is the consumer).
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

// TestOnFrameSeesUnknownTypes pins the forward-compatibility half of
// the hand-off: a frame of unregistered type still reaches OnFrame —
// a relay may need to pass future-version frames verbatim (Unknown
// keeps the original bytes).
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

// downRecorder counts OnNodeDown calls per node id.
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

// TestOnNodeDownFiresOnDisconnect pins §1.4's notification: a session
// that handshook and died tells the handler, once.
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

	// A second disconnect does not double-fire: one session, one call.
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected
	})
	if got := down.count(testNodeID); got != 1 {
		t.Fatalf("OnNodeDown fired %d times for one session", got)
	}
}

// TestOnNodeDownFiresOnReplacement pins the subtle case: when a
// reconnect replaces a live session, the node stays online in the
// registry, but the old session's end still notifies — its in-flight
// jobs are abandoned regardless (§1.4: no job resumption in v1).
func TestOnNodeDownFiresOnReplacement(t *testing.T) {
	down := &downRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnNodeDown = down.onNodeDown
	})
	c1 := connectNode(t, srv, testNodeID)
	c1.send(t, testCapacity(protocol.NodeStateActive))

	c2 := connectNode(t, srv, testNodeID) // duplicate dial: replaces c1
	c2.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(
		t,
		2*time.Second,
		func() bool { return down.count(testNodeID) == 1 },
	)

	// The node stays online through the swap — the replaced session's
	// end is a notification, not a registry transition.
	waitFor(t, 2*time.Second, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.Connected && n.State == protocol.NodeStateActive &&
			n.Capacity != nil
	})
}

// TestAttachRewiresHandlers pins the construction-order escape: the
// relay needs the hub before it can offer the hub its callbacks, and
// Attach swaps them in after New — visible to live sessions.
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
	// The session must stay alive: the next thing it answers is an
	// error reply (bad capacity state), which proves the read loop
	// kept running past the unhandled frame.
	c.sendRaw(t, mustJSON(map[string]any{
		"v": protocol.Version, "type": protocol.TypeCapacity, "mid": "bd_4",
		"ts": time.Now().UTC().Format(time.RFC3339Nano), "state": "bogus",
	}))
	expectError(t, c, protocol.CodeBadMessage)
	_ = h
}
