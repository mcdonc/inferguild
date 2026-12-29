package hub_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// Test-scale node identity. The token value is a fixture, but it is
// handled as a real secret: the secrecy test pins that it never leaks
// into logs or replies.
const (
	testNodeID = "n_test"
	testToken  = "ntok_test_zx9secret"
)

func startTestHub(
	t *testing.T,
	mutate func(*hub.Config),
) (*hub.Hub, *httptest.Server) {
	t.Helper()
	cfg := hub.Config{
		Tokens: map[string]string{
			testNodeID: testToken,
			"n_other":  "ntok_other_node",
		},
	}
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

type testClient struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   *websocket.Conn
	frames chan protocol.Message
	errs   chan error
	// closed records that recvFrame consumed the read error that
	// rode a frame: the reader has ended, so recvErr must not wait
	// for an error that already arrived.
	closed bool
}

func dialNode(t *testing.T, srv *httptest.Server, reader bool) *testClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	conn, _, err := websocket.Dial(dctx, srv.URL+"/node", nil)
	dcancel()
	if err != nil {
		cancel()
		t.Fatalf("dial /node: %v", err)
	}
	c := &testClient{
		ctx: ctx, cancel: cancel, conn: conn,
		frames: make(chan protocol.Message, 16),
		errs:   make(chan error, 1),
	}
	t.Cleanup(c.close)
	if reader {
		go c.readLoop()
	}
	return c
}

func (c *testClient) readLoop() {
	for {
		typ, b, err := c.conn.Read(c.ctx)
		if err != nil {
			c.errs <- err
			return
		}
		if typ != websocket.MessageText {
			c.errs <- fmt.Errorf("server sent a binary frame")
			return
		}
		msg, derr := protocol.Decode(b)
		if derr != nil {
			c.errs <- derr
			return
		}
		c.frames <- msg
	}
}

func (c *testClient) close() {
	c.cancel()
	c.conn.CloseNow()
}

func (c *testClient) sendRaw(t *testing.T, b []byte) {
	t.Helper()
	if err := c.conn.Write(c.ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("client write: %v", err)
	}
}

func (c *testClient) send(t *testing.T, msg protocol.Message) {
	t.Helper()
	b, err := protocol.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal %T: %v", msg, err)
	}
	c.sendRaw(t, b)
}

func (c *testClient) sendBinary(t *testing.T, b []byte) {
	t.Helper()
	if err := c.conn.Write(c.ctx, websocket.MessageBinary, b); err != nil {
		t.Fatalf("client binary write: %v", err)
	}
}

// recvFrame returns the next server frame, failing on read error or
// timeout. A session error's close rides its own error frame — the
// reader delivers the frame before the close — so a buffered frame
// wins over the close error that lands with it: select picks
// randomly when both channels are ready, and on a loaded runner the
// close can land before the waiting goroutine wakes.
func (c *testClient) recvFrame(t *testing.T, d time.Duration) protocol.Message {
	t.Helper()
	select {
	case m := <-c.frames:
		return m
	case err := <-c.errs:
		select {
		case m := <-c.frames:
			c.closed = true
			return m
		default:
		}
		t.Fatalf("read error while expecting a frame: %v", err)
	case <-time.After(d):
		t.Fatalf("no frame within %v", d)
	}
	return nil
}

func (c *testClient) recvNothing(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-c.frames:
		t.Fatalf("unexpected frame %T", m)
	case err := <-c.errs:
		t.Fatalf("unexpected read error: %v", err)
	case <-time.After(d):
	}
}

func (c *testClient) recvErr(t *testing.T) {
	t.Helper()
	if c.closed {
		// recvFrame already read the close that rode its frame.
		return
	}
	select {
	case m := <-c.frames:
		t.Fatalf("unexpected frame %T while expecting close", m)
	case err := <-c.errs:

		_ = err
	case <-time.After(2 * time.Second):
		t.Fatalf("connection still open after 2s")
	}
}

func expectError(t *testing.T, c *testClient, code string) {
	t.Helper()
	msg := c.recvFrame(t, 2*time.Second)
	e, ok := msg.(*protocol.Error)
	if !ok {
		t.Fatalf("want error frame, got %T", msg)
	}
	if e.Code != code {
		t.Fatalf(
			"want error code %q, got %q (message %q)",
			code,
			e.Code,
			e.Message,
		)
	}
}

func expectWelcome(t *testing.T, c *testClient) *protocol.Welcome {
	t.Helper()
	msg := c.recvFrame(t, 2*time.Second)
	w, ok := msg.(*protocol.Welcome)
	if !ok {
		t.Fatalf("want welcome frame, got %T", msg)
	}
	return w
}

// nodeState polls the registry for id's state.
func nodeState(t *testing.T, h *hub.Hub, id string) (hub.Node, bool) {
	t.Helper()
	n, ok := h.Get(id)
	return n, ok
}

func testHello(nodeID, token string) *protocol.Hello {
	return &protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_c1", TS: time.Now().UTC(),
		},
		NodeID: nodeID,
		Token:  token,
		Daemon: protocol.DaemonReport{
			Name: "daemon", Version: "test", Engine: "llama.cpp b0", OS: "linux",
		},
	}
}

func testCapacity(state string) *protocol.Capacity {
	return &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_c2", TS: time.Now().UTC(),
		},
		State: state,
		GPU: protocol.GPUReport{
			Name:        "Test GPU",
			Backend:     "cpu",
			MemoryModel: protocol.MemoryModelDiscrete,
			VRAMTotalMB: 100,
			VRAMFreeMB:  50,
		},
		Bench: map[string]float64{"m-q4_tok_s": 31},
		Models: []protocol.ModelSlot{
			{
				ID:        "m-q4",
				Digest:    "sha256:ab",
				Assurance: protocol.AssuranceHashVerified,
				SlotsFree: 2,
			},
		},
		Queue: protocol.QueueReport{Depth: 1},
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestSessionHappyPath(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)

	c.send(t, testHello(testNodeID, testToken))
	w := expectWelcome(t, c)
	if w.V != protocol.Version {
		t.Errorf("welcome.v = %d, want %d", w.V, protocol.Version)
	}
	if w.HeartbeatS != hub.DefaultHeartbeatS {
		t.Errorf(
			"welcome.heartbeat_s = %d, want %d (default)",
			w.HeartbeatS,
			hub.DefaultHeartbeatS,
		)
	}
	if w.CatalogVersion != 0 {
		t.Errorf(
			"welcome.catalog_version = %d, want 0 (no catalog configured — #42's "+
				"zero placeholder)",
			w.CatalogVersion,
		)
	}
	if w.ServerTime.IsZero() {
		t.Error("welcome.server_time is zero")
	}

	c.send(t, testCapacity(protocol.NodeStateActive))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Connected && n.State == protocol.NodeStateActive
	})
	n, ok := nodeState(t, h, testNodeID)
	if !ok {
		t.Fatal("node missing from registry")
	}
	if n.Capacity == nil {
		t.Fatal("registry has no capacity advertisement")
	}
	if n.Capacity.GPU.Name != "Test GPU" || n.Capacity.GPU.Backend != "cpu" {
		t.Errorf("registry capacity.gpu = %+v", n.Capacity.GPU)
	}
	if n.Capacity.GPU.MemoryModel != protocol.MemoryModelDiscrete {
		t.Errorf(
			"registry capacity.gpu.memory_model = %q, want %q",
			n.Capacity.GPU.MemoryModel,
			protocol.MemoryModelDiscrete,
		)
	}
	if len(n.Capacity.Models) != 1 || n.Capacity.Models[0].SlotsFree != 2 {
		t.Errorf("registry capacity.models = %+v", n.Capacity.Models)
	}
	if n.Capacity.Bench["m-q4_tok_s"] != 31 {
		t.Errorf("registry capacity.bench = %v", n.Capacity.Bench)
	}

	if n.Capacity.Queue.Depth != 1 {
		t.Errorf(
			"registry capacity.queue = %+v, want depth 1",
			n.Capacity.Queue,
		)
	}
	if n.LastSeen.IsZero() {
		t.Error("registry last-seen is zero")
	}
	if got := h.Nodes(); len(got) != 1 || got[0].ID != testNodeID {
		t.Errorf("Nodes() = %+v, want the one test node", got)
	}

	c.close()
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

func TestBadFrameKeepsSession(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.sendRaw(t, []byte("not json at all"))
	expectError(t, c, protocol.CodeBadMessage)

	c.sendRaw(
		t,
		mustJSON(map[string]any{"v": "x", "type": "hello"}),
	)
	expectError(t, c, protocol.CodeBadMessage)

	c.sendBinary(t, []byte("binary garbage"))
	expectError(t, c, protocol.CodeBadMessage)

	c.send(t, testCapacity(protocol.NodeStateActive))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateActive
	})
	n, _ := nodeState(t, h, testNodeID)
	if !n.Connected {
		t.Fatal("session died after bad frames")
	}
}

func TestUnknownTypeIgnored(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.sendRaw(t, mustJSON(map[string]any{
		"v": 1, "type": "model.load", "mid": "m_x",
		"ts": time.Now().UTC().Format(time.RFC3339Nano),
	}))
	c.recvNothing(t, 150*time.Millisecond)

	c.send(t, &protocol.StreamDelta{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeStreamDelta,
			MID: "m_y", TS: time.Now().UTC(),
		},
		Job: "j_1", Text: "hi",
	})
	c.recvNothing(t, 150*time.Millisecond)

	c.send(t, testCapacity(protocol.NodeStatePaused))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStatePaused
	})
}

func TestOversizeFrameKillsSession(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.ReadLimit = 512
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	big := mustJSON(map[string]any{
		"v": 1, "type": "future.thing", "mid": "m_big",
		"ts":   time.Now().UTC().Format(time.RFC3339Nano),
		"pad1": strings.Repeat("x", 300),
		"pad2": strings.Repeat("y", 300),
	})
	c.sendRaw(t, big)

	c.recvErr(t)
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}
