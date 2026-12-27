package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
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
// timeout.
func (c *testClient) recvFrame(t *testing.T, d time.Duration) protocol.Message {
	t.Helper()
	select {
	case m := <-c.frames:
		return m
	case err := <-c.errs:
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

func (c *testClient) recvErr(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-c.frames:
		t.Fatalf("unexpected frame %T while expecting close", m)
	case err := <-c.errs:

		_ = err
	case <-time.After(d):
		t.Fatalf("connection still open after %v", d)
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

// waitFor polls cond until it holds or the timeout dies.
func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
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

func rawHello(v any, nodeID, token string) []byte {
	return mustJSON(map[string]any{
		"v": v, "type": protocol.TypeHello, "mid": "m_c1",
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"node_id": nodeID, "token": token,
		"daemon": map[string]any{
			"name": "daemon", "version": "test", "engine": "e", "os": "linux",
		},
	})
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
	waitFor(t, 2*time.Second, func() bool {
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
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

func TestVersionMatrix(t *testing.T) {
	cases := []struct {
		name string
		v    any
		code string
	}{
		{"current version accepted", 1, ""},
		{"version 0 never existed", 0, protocol.CodeUnsupportedVersion},
		{"future version", 2, protocol.CodeUnsupportedVersion},
		{"far future version", 99, protocol.CodeUnsupportedVersion},
		{"negative version", -1, protocol.CodeUnsupportedVersion},
		{"wrong-typed version is a bad frame", "one", protocol.CodeBadMessage},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, srv := startTestHub(t, nil)
			c := dialNode(t, srv, true)
			c.sendRaw(t, rawHello(tc.v, testNodeID, testToken))
			if tc.code == "" {
				expectWelcome(t, c)
				return
			}
			expectError(t, c, tc.code)
			c.recvErr(t, 2*time.Second)
		})
	}
}

// syncBuffer is a mutex-guarded bytes.Buffer: session goroutines log
// to it concurrently with the test reading it.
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

func TestAuthFailures(t *testing.T) {
	var logBuf syncBuffer
	_, srv := startTestHub(t, func(cfg *hub.Config) {

		cfg.Log = slog.New(
			slog.NewTextHandler(
				&logBuf,
				&slog.HandlerOptions{Level: slog.LevelDebug},
			),
		)
	})

	c := dialNode(t, srv, true)
	c.send(t, testHello("n_unknown", "ntok_nobody"))
	msg := c.recvFrame(t, 2*time.Second)
	e, ok := msg.(*protocol.Error)
	if !ok || e.Code != protocol.CodeAuthFailed {
		t.Fatalf("want auth_failed, got %+v", msg)
	}
	if strings.Contains(e.Message, "ntok_nobody") {
		t.Errorf("error message echoes the offered token: %q", e.Message)
	}
	c.recvErr(t, 2*time.Second)

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, "ntok_wrong_token"))
	expectError(t, c2, protocol.CodeAuthFailed)
	c2.recvErr(t, 2*time.Second)

	if log := logBuf.String(); strings.Contains(log, "ntok_wrong_token") ||
		strings.Contains(log, testToken) {
		t.Errorf("token leaked into logs:\n%s", log)
	}
}

// TestAuthFailureUnderLiveNodeIdDoesNotFireNodeDown pins the
// guard: an unauthenticated dial that claims a live node's id
// fails hello, and its cleanup must not fire OnNodeDown for that
// node — the callback is the relay's kill switch for the node's
// in-flight jobs, and a dial that never registered must not pull
// it. Before the registered gate, nodeID was set from hello
// before the auth check, so this very dial ended the live
// session's jobs and closed the tracker's era.
func TestAuthFailureUnderLiveNodeIdDoesNotFireNodeDown(t *testing.T) {
	down := &downRecorder{}
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnNodeDown = down.onNodeDown
	})
	// The live session: connected, advertising, carrying jobs.
	c1 := connectNode(t, srv, testNodeID)
	c1.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Connected && n.State == protocol.NodeStateActive
	})

	// The hostile dial: same node id, wrong token.
	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, "ntok_wrong_token"))
	expectError(t, c2, protocol.CodeAuthFailed)
	c2.recvErr(t, 2*time.Second)
	// The failed dial's cleanup is asynchronous: give it time to
	// run if it is going to, then hold the line.
	time.Sleep(500 * time.Millisecond)
	if got := down.count(testNodeID); got != 0 {
		t.Fatalf(
			"OnNodeDown fired %d time(s) for a dial that never "+
				"registered — a bad-token hello must not end the live "+
				"node's jobs",
			got,
		)
	}
	// The live session is untouched.
	n, ok := nodeState(t, h, testNodeID)
	if !ok || !n.Connected || n.State != protocol.NodeStateActive {
		t.Fatalf("live session disturbed by the failed dial: %+v", n)
	}
	c1.send(t, &protocol.StreamDelta{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeStreamDelta,
			MID: "bd_5", TS: time.Now().UTC(),
		},
		Job: "j_1", Text: "still alive",
	})
	c1.recvNothing(t, 200*time.Millisecond)
	c1.close()
	waitFor(
		t,
		2*time.Second,
		func() bool { return down.count(testNodeID) == 1 },
	)
}

func TestHelloAuthenticatesAgainstFingerprintStore(t *testing.T) {
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.Mint(testNodeID, testToken); err != nil {
		t.Fatalf("mint: %v", err)
	}
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Tokens = nil
		cfg.Store = nodes
	})

	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, "ntok_wrong_token"))
	expectError(t, c2, protocol.CodeAuthFailed)
	c2.recvErr(t, 2*time.Second)

	c3 := dialNode(t, srv, true)
	c3.send(t, testHello(testNodeID, identity.Fingerprint(testToken)))
	expectError(t, c3, protocol.CodeAuthFailed)
	c3.recvErr(t, 2*time.Second)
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
	waitFor(t, 2*time.Second, func() bool {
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
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStatePaused
	})
}

func TestRegistryStateTransitions(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	for _, state := range []string{
		protocol.NodeStateActive,
		protocol.NodeStatePaused,
		protocol.NodeStateUnhealthy,
		protocol.NodeStateActive,
		protocol.NodeStateDraining,
	} {
		c.send(t, testCapacity(state))
		want := state
		waitFor(t, 2*time.Second, func() bool {
			n, _ := nodeState(t, h, testNodeID)
			return n.State == want
		})
	}

	c.close()
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == hub.StateOffline
	})
}

func TestSnapshotIsolation(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)
	c.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil
	})

	n1, _ := nodeState(t, h, testNodeID)
	n1.Capacity.Bench["m-q4_tok_s"] = 999
	n1.Capacity.Models[0].SlotsFree = 99
	n1.State = "bogus"

	n2, _ := nodeState(t, h, testNodeID)
	if n2.Capacity.Bench["m-q4_tok_s"] != 31 ||
		n2.Capacity.Models[0].SlotsFree != 2 ||
		n2.State != protocol.NodeStateActive {
		t.Errorf("registry snapshot corrupted via returned copy: %+v", n2)
	}
}

func TestDuplicateDialReplaces(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c1 := dialNode(t, srv, true)
	c1.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c1)
	c1.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateActive
	})

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c2)
	c1.recvErr(t, 2*time.Second)

	c2.send(t, testCapacity(protocol.NodeStatePaused))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Connected && n.State == protocol.NodeStatePaused
	})
}

func TestLastAdvertisedCarriesAcrossReconnect(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c1 := dialNode(t, srv, true)
	c1.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c1)
	c1.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.LastAdvertised["m-q4"].IsZero()
	})

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c2)
	c1.recvErr(t, 2*time.Second)

	n, _ := nodeState(t, h, testNodeID)
	if n.LastAdvertised["m-q4"].IsZero() {
		t.Errorf(
			"LastAdvertised[m-q4] did not carry across the reconnect: %+v",
			n.LastAdvertised,
		)
	}

	n.LastAdvertised["m-q4"] = time.Time{}
	n2, _ := nodeState(t, h, testNodeID)
	if n2.LastAdvertised["m-q4"].IsZero() {
		t.Errorf("registry LastAdvertised corrupted via returned copy")
	}
}

func TestLastAdvertisedIsCapped(t *testing.T) {
	const wantCap = 256
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	big := testCapacity(protocol.NodeStateActive)
	big.Models = nil
	for i := 0; i < wantCap+50; i++ {
		big.Models = append(big.Models, protocol.ModelSlot{
			ID:        fmt.Sprintf("m-%04d", i),
			Digest:    "sha256:ab",
			Assurance: protocol.AssuranceHashVerified,
			SlotsFree: 1,
		})
	}
	c.send(t, big)

	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return len(n.LastAdvertised) == wantCap
	})
	n, _ := nodeState(t, h, testNodeID)
	if len(n.LastAdvertised) != wantCap {
		t.Fatalf(
			"LastAdvertised size = %d after advertising %d models, "+
				"want the cap %d",
			len(n.LastAdvertised), wantCap+50, wantCap,
		)
	}
}

func TestHandshakeBadFirstFrame(t *testing.T) {
	cases := []struct {
		name string
		send func(c *testClient)
	}{
		{
			name: "well-formed non-hello",
			send: func(c *testClient) {
				c.send(t, testCapacity(protocol.NodeStateActive))
			},
		},
		{
			name: "garbage JSON",
			send: func(c *testClient) { c.sendRaw(t, []byte("not json at all")) },
		},
		{
			name: "binary frame",
			send: func(c *testClient) { c.sendBinary(t, []byte("binary")) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, srv := startTestHub(t, nil)
			c := dialNode(t, srv, true)
			tc.send(c)
			expectError(t, c, protocol.CodeBadMessage)
			c.recvErr(t, 2*time.Second)
			if nodes := h.Nodes(); len(nodes) != 0 {
				t.Errorf("node registered without a hello: %+v", nodes)
			}
		})
	}
}

// TestHandshakeTimeout pins the no-hello dial: it is closed within the
// (injected) deadline and leaves no registry entry.
func TestHandshakeTimeout(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.HandshakeTimeout = 60 * time.Millisecond
	})
	c := dialNode(t, srv, true)
	c.recvErr(t, 2*time.Second)
	if nodes := h.Nodes(); len(nodes) != 0 {
		t.Errorf("registry not empty: %+v", nodes)
	}
}

// TestCloseDuringHandshake pins the shutdown hang the round-1 review
// found: a session mid-handshake is tracked from the dial, so Close
// halts it instead of waiting out its handshake timeout. (Close is
// idempotent; the cleanup's second Close returns immediately.)
func TestCloseDuringHandshake(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.HandshakeTimeout = 400 * time.Millisecond
	})
	c := dialNode(t, srv, true)

	start := time.Now()
	h.Close()
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf(
			"Close blocked %v — near the 400ms handshake timeout (the hang shape)",
			elapsed,
		)
	}
	c.recvErr(t, 2*time.Second)
}

func TestHubClose(t *testing.T) {
	h, srv := startTestHub(t, nil)
	for _, id := range []string{testNodeID, "n_other"} {
		token := testToken
		if id != testNodeID {
			token = "ntok_other_node"
		}
		c := dialNode(t, srv, true)
		c.send(t, testHello(id, token))
		expectWelcome(t, c)
	}

	h.Close()
	waitFor(t, 2*time.Second, func() bool {
		for _, n := range h.Nodes() {
			if n.Connected || n.State != hub.StateOffline {
				return false
			}
		}
		return true
	})
}

func TestEmptyTokensRejectEveryone(t *testing.T) {
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Tokens = nil
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectError(t, c, protocol.CodeAuthFailed)
	c.recvErr(t, 2*time.Second)
}

func TestCloseRefusesNewDials(t *testing.T) {
	h, srv := startTestHub(t, nil)
	h.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _, err := websocket.Dial(ctx, srv.URL+"/node", nil)
	if err == nil {
		t.Fatal("dial succeeded on a closed hub")
	}
	if !errors.Is(err, websocket.ErrBadStatus) {
		t.Errorf("want ErrBadStatus (non-101 answer), got %v", err)
	}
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

	c.recvErr(t, 2*time.Second)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

func TestHelloEngineBuildRecorded(t *testing.T) {
	h, srv := startTestHub(t, nil)

	hl := testHello(testNodeID, testToken)
	hl.Daemon.Engine = "llama.cpp b1337"
	c := dialNode(t, srv, true)
	c.send(t, hl)
	expectWelcome(t, c)
	waitFor(t, 2*time.Second, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.EngineBuild == 1337
	})

	hl.Daemon.Engine = "llama.cpp b2000"
	c2 := dialNode(t, srv, true)
	c2.send(t, hl)
	expectWelcome(t, c2)
	waitFor(t, 2*time.Second, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.EngineBuild == 2000
	})

	c3 := dialNode(t, srv, true)
	hl2 := testHello("n_other", "ntok_other_node")
	hl2.Daemon.Engine = "engine-without-a-build"
	c3.send(t, hl2)
	expectWelcome(t, c3)
	waitFor(t, 2*time.Second, func() bool {
		n, ok := nodeState(t, h, "n_other")
		return ok && n.EngineBuild == 0
	})
}

// faultingStore is an identity.Store whose every Lookup faults: the
// shape a broken store keeps when the read leg cannot answer. It
// pins the handshake's fail-closed rule — a fault refuses like an
// unknown node, with the fault logged as the operator's signal
// (#412) and no token echoed.
type faultingStore struct{ err error }

func (s *faultingStore) Lookup(string) (string, string, bool, error) {
	return "", "", false, s.err
}

func (s *faultingStore) Mint(string, string) error { return nil }

func (s *faultingStore) Bind(string, string) error { return nil }

func (s *faultingStore) Revoke(string) error { return nil }

func (s *faultingStore) RevokeMember(string) (int, error) { return 0, nil }

func (s *faultingStore) List() ([]identity.Binding, error) { return nil, nil }

// TestHelloRefusesAFaultedLookup: the auth gate stays closed under
// a store fault — auth_failed, the fixed sentence, the fault in
// the log, and the offered token in neither.
func TestHelloRefusesAFaultedLookup(t *testing.T) {
	var logBuf syncBuffer
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Store = &faultingStore{err: errors.New("store: disk on fire")}
		cfg.Log = slog.New(slog.NewTextHandler(&logBuf, nil))
	})

	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	msg := c.recvFrame(t, 2*time.Second)
	e, ok := msg.(*protocol.Error)
	if !ok || e.Code != protocol.CodeAuthFailed {
		t.Fatalf("want auth_failed, got %+v", msg)
	}
	if !strings.Contains(e.Message, "unknown node or bad token") {
		t.Fatalf("the refusal lost its fixed sentence: %q", e.Message)
	}
	c.recvErr(t, 2*time.Second)

	log := logBuf.String()
	if !strings.Contains(log, "node auth lookup failed") {
		t.Errorf("the fault is not the operator's signal:\n%s", log)
	}
	if strings.Contains(log, testToken) {
		t.Errorf("the token leaked into the log:\n%s", log)
	}
}
