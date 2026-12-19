package hub_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// Test-scale node identity. The token value is a fixture, but it is
// handled as a real secret: the secrecy test pins that it never leaks
// into logs or replies.
const (
	testNodeID = "n_test"
	testToken  = "ntok_test_zx9secret"
)

// startTestHub mounts a real hub behind a real httptest server at
// /node. mutate tweaks the config before New (timings, log capture).
func startTestHub(t *testing.T, mutate func(*hub.Config)) (*hub.Hub, *httptest.Server) {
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

// testClient is a beadle stand-in: a real coder/websocket dial with a
// background reader, so control frames (the pings it must answer, the
// close frames it must observe) are handled the way a live beadle's
// would. frames carries decoded server frames; errs carries the first
// read error (usually the close).
type testClient struct {
	ctx    context.Context
	cancel context.CancelFunc
	conn   *websocket.Conn
	frames chan protocol.Message
	errs   chan error
}

// dialNode connects and starts the reader. With reader=false the
// client never reads — the "dead node" shape: it answers no pings.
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

// readLoop is the client's read path: pings get answered and closes
// observed by coder/websocket underneath it.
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

// close tears the client down.
func (c *testClient) close() {
	c.cancel()
	c.conn.CloseNow()
}

// sendRaw writes bytes as one text frame.
func (c *testClient) sendRaw(t *testing.T, b []byte) {
	t.Helper()
	if err := c.conn.Write(c.ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("client write: %v", err)
	}
}

// send writes one protocol frame.
func (c *testClient) send(t *testing.T, msg protocol.Message) {
	t.Helper()
	b, err := protocol.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal %T: %v", msg, err)
	}
	c.sendRaw(t, b)
}

// sendBinary writes one binary frame — a bad frame on this wire.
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

// recvNothing asserts silence: no frame, no error, within d.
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

// recvErr asserts the connection ends within d.
func (c *testClient) recvErr(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case m := <-c.frames:
		t.Fatalf("unexpected frame %T while expecting close", m)
	case err := <-c.errs:
		// The close handshake surfaced as a read error — what
		// "the session closed" looks like from a client.
		_ = err
	case <-time.After(d):
		t.Fatalf("connection still open after %v", d)
	}
}

// expectError reads one frame and pins it as error{code}.
func expectError(t *testing.T, c *testClient, code string) {
	t.Helper()
	msg := c.recvFrame(t, 2*time.Second)
	e, ok := msg.(*protocol.Error)
	if !ok {
		t.Fatalf("want error frame, got %T", msg)
	}
	if e.Code != code {
		t.Fatalf("want error code %q, got %q (message %q)", code, e.Code, e.Message)
	}
}

// expectWelcome reads one frame and pins its welcome shape, returning
// it for field checks.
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

// testHello builds a v1 hello for nodeID/token.
func testHello(nodeID, token string) *protocol.Hello {
	return &protocol.Hello{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeHello,
			MID: "m_c1", TS: time.Now().UTC(),
		},
		NodeID: nodeID,
		Token:  token,
		Daemon: protocol.DaemonReport{
			Name: "beadle", Version: "test", Engine: "llama.cpp b0", OS: "linux",
		},
	}
}

// rawHello builds hello bytes with a hand-set v — protocol.Marshal
// refuses to send non-current versions, so the version matrix must
// bypass it. v is any (int, or a wrong-typed JSON value).
func rawHello(v any, nodeID, token string) []byte {
	return mustJSON(map[string]any{
		"v": v, "type": protocol.TypeHello, "mid": "m_c1",
		"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		"node_id": nodeID, "token": token,
		"daemon": map[string]any{
			"name": "beadle", "version": "test", "engine": "e", "os": "linux",
		},
	})
}

// testCapacity builds a full advertisement in the given state.
func testCapacity(state string) *protocol.Capacity {
	return &protocol.Capacity{
		Envelope: protocol.Envelope{
			V: protocol.Version, Type: protocol.TypeCapacity,
			MID: "m_c2", TS: time.Now().UTC(),
		},
		State: state,
		GPU:   protocol.GPUReport{Name: "Test GPU", Backend: "cpu", MemoryModel: protocol.MemoryModelDiscrete, VRAMTotalMB: 100, VRAMFreeMB: 50},
		Bench: map[string]float64{"m-q4_tok_s": 31},
		Models: []protocol.ModelSlot{
			{ID: "m-q4", Digest: "sha256:ab", SlotsFree: 2},
		},
		Queue: protocol.QueueReport{Depth: 1},
		Tiers: []string{"open"},
	}
}

// mustJSON marshals or fails the test.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// TestSessionHappyPath pins the whole §1 happy path over a real
// WebSocket: hello, welcome's fields, the registry entry with the
// advertised state, and offline on disconnect.
func TestSessionHappyPath(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)

	c.send(t, testHello(testNodeID, testToken))
	w := expectWelcome(t, c)
	if w.V != protocol.Version {
		t.Errorf("welcome.v = %d, want %d", w.V, protocol.Version)
	}
	if w.HeartbeatS != hub.DefaultHeartbeatS {
		t.Errorf("welcome.heartbeat_s = %d, want %d (default)", w.HeartbeatS, hub.DefaultHeartbeatS)
	}
	if w.CatalogVersion != 0 {
		t.Errorf("welcome.catalog_version = %d, want 0 (no catalog configured — #42's zero placeholder)", w.CatalogVersion)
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
		t.Errorf("registry capacity.gpu.memory_model = %q, want %q", n.Capacity.GPU.MemoryModel, protocol.MemoryModelDiscrete)
	}
	if len(n.Capacity.Models) != 1 || n.Capacity.Models[0].SlotsFree != 2 {
		t.Errorf("registry capacity.models = %+v", n.Capacity.Models)
	}
	if n.Capacity.Bench["m-q4_tok_s"] != 31 {
		t.Errorf("registry capacity.bench = %v", n.Capacity.Bench)
	}
	// The full §3 frame round-trips the #8 deep copy — queue depth
	// and tiers included (the beadle's #21 advertisement is the
	// whole frame, so the copy must be too).
	if n.Capacity.Queue.Depth != 1 {
		t.Errorf("registry capacity.queue = %+v, want depth 1", n.Capacity.Queue)
	}
	if len(n.Capacity.Tiers) != 1 || n.Capacity.Tiers[0] != "open" {
		t.Errorf("registry capacity.tiers = %v, want [open]", n.Capacity.Tiers)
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

// TestVersionMatrix pins §1 version negotiation. v1 is accepted; v0,
// v2, v99, and negative versions get unsupported_version and close.
// At protocol v1 there is no N−1 to accept (v0 never existed — pinned
// in package protocol's own tests); when v2 ships, hello v1 through
// this same path becomes the N−1 case.
func TestVersionMatrix(t *testing.T) {
	cases := []struct {
		name string
		v    any
		code string // "" means a welcome is expected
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

// TestAuthFailures pins §1 auth: unknown node and bad token both get
// auth_failed and close — and the token never appears in the error
// reply or the log.
func TestAuthFailures(t *testing.T) {
	var logBuf syncBuffer
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		// Debug level: the hub's session-end lines are Debug, and
		// the pin is "never logged" — so they must be captured.
		cfg.Log = slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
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

// TestBadFrameKeepsSession pins that a malformed or binary frame gets
// bad_message without killing the session — the node recovers and its
// next capacity lands.
func TestBadFrameKeepsSession(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.sendRaw(t, []byte("not json at all"))
	expectError(t, c, protocol.CodeBadMessage)

	c.sendRaw(t, mustJSON(map[string]any{"v": "x", "type": "hello"})) // bad envelope value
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

// TestUnknownTypeIgnored pins the forward-compatibility rule: a frame
// of unknown type gets no reply and does no harm — and a known type
// the phase-0 hub does not act on (stream.delta) is silent the same
// way.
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

// TestInvalidCapacityState pins that an advertisement with a state
// outside §3's three is a bad message: replied, not stored.
func TestInvalidCapacityState(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testCapacity("flying"))
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.State != "" || n.Capacity != nil {
		t.Errorf("invalid state stored anyway: %+v", n)
	}
	if !n.Connected {
		t.Error("session died on an invalid capacity state")
	}

	// unhealthy is §3's engine-down state (the supervisor subissue's
	// amendment): it stores like any other — the accept branch, not
	// just the rejects.
	c.send(t, testCapacity(protocol.NodeStateUnhealthy))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateUnhealthy
	})
}

// TestInvalidCapacityMemoryModel pins that a gpu.memory_model outside
// §3's value space is a bad message: replied, not stored, session
// alive. The wire's absent is valid — an N−1 beadle's frame stores.
func TestInvalidCapacityMemoryModel(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	bad := testCapacity(protocol.NodeStateActive)
	bad.GPU.MemoryModel = "bogus"
	c.send(t, bad)
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("invalid memory_model stored anyway: %+v", n.Capacity.GPU)
	}
	if !n.Connected {
		t.Error("session died on an invalid memory_model")
	}

	absent := testCapacity(protocol.NodeStateActive)
	absent.GPU.MemoryModel = ""
	c.send(t, absent)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.GPU.MemoryModel == ""
	})

	// A unified (Mac) node's advertisement stores its value through
	// the real WebSocket path — the accept branch, not just the rejects.
	unified := testCapacity(protocol.NodeStateActive)
	unified.GPU.Backend = "metal"
	unified.GPU.MemoryModel = protocol.MemoryModelUnified
	c.send(t, unified)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.GPU.MemoryModel == protocol.MemoryModelUnified
	})
}

// TestInvalidCapacityEngineMode pins the arrival value policy for
// engine.mode (#83): a value outside §3's pair is a bad message —
// replied, not stored, session alive. The wire's absent is valid (a
// pre-#83 beadle's frame stores) and reads as guild-built downstream.
func TestInvalidCapacityEngineMode(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	bad := testCapacity(protocol.NodeStateActive)
	bad.Engine.Mode = "federated"
	c.send(t, bad)
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("invalid engine.mode stored anyway: %+v", n.Capacity.Engine)
	}
	if !n.Connected {
		t.Error("session died on an invalid engine.mode")
	}

	// Absent stores — the N−1 frame.
	old := testCapacity(protocol.NodeStateActive)
	c.send(t, old)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.Engine.Mode == ""
	})
}

// TestInvalidCapacityAssurance pins the arrival value policy for
// models[].assurance (#84): a value outside §3's ladder is a bad
// message; challenge-verified is refused whole until the challenge
// infrastructure mints it (a self-claimed rung that skips the digest
// gate is the fraud the ladder closes); a guild-built engine claiming
// declared is refused (#43's rule — it hashed the weights or loaded
// nothing); an attached engine claims declared and stores. The
// relay floors dispatch by this rung, so the wire is where a lie
// dies. The wire's absent is valid (a pre-#84 beadle's frame stores)
// and reads as hash-verified downstream.
func TestInvalidCapacityAssurance(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	bad := testCapacity(protocol.NodeStateActive)
	bad.Models[0].Assurance = "attested"
	c.send(t, bad)
	expectError(t, c, protocol.CodeBadMessage)

	// The unmintable rung: refused whatever the engine mode says —
	// attached included. No beadle can honestly send it today.
	mintless := testCapacity(protocol.NodeStateActive)
	mintless.Engine.Mode = protocol.EngineModeAttached
	mintless.Models[0].Assurance = protocol.AssuranceChallengeVerified
	c.send(t, mintless)
	expectError(t, c, protocol.CodeBadMessage)

	// The guild-built dodge: the byte guarantee is not opt-out. The
	// frame's absent engine object reads guild-built, so a declared
	// slot on it is a bad message — pre-#84 beadles (no engine
	// object, no assurance) still store, the N−1 shape.
	dodge := testCapacity(protocol.NodeStateActive)
	dodge.Models[0].Assurance = protocol.AssuranceDeclared
	c.send(t, dodge)
	expectError(t, c, protocol.CodeBadMessage)

	// The attached omission upgrade: an attached frame without the
	// field would self-claim the top rung by silence (the N−1
	// reading's justification — pre-field beadles were guild-built —
	// cannot hold for a frame that carries a mode). Refused.
	omission := testCapacity(protocol.NodeStateActive)
	omission.Engine.Mode = protocol.EngineModeAttached
	omission.Models[0].Assurance = ""
	c.send(t, omission)
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("invalid assurance stored anyway: %+v", n.Capacity.Models)
	}
	if !n.Connected {
		t.Error("session died on an invalid assurance")
	}

	// The hash rung on either mode, and declared on attached, store.
	for _, tc := range []struct {
		mode, rung string
	}{
		{"", protocol.AssuranceHashVerified},
		{protocol.EngineModeGuildBuilt, protocol.AssuranceHashVerified},
		{protocol.EngineModeAttached, protocol.AssuranceHashVerified},
		{protocol.EngineModeAttached, protocol.AssuranceDeclared},
	} {
		framed := testCapacity(protocol.NodeStateActive)
		framed.Engine.Mode = tc.mode
		framed.Models[0].Assurance = tc.rung
		c.send(t, framed)
		want := tc.rung
		waitFor(t, 2*time.Second, func() bool {
			n, _ := nodeState(t, h, testNodeID)
			return n.Capacity != nil && n.Capacity.Models[0].Assurance == want
		})
	}

	// Absent stores — the N−1 frame.
	old := testCapacity(protocol.NodeStateActive)
	c.send(t, old)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.Models[0].Assurance == ""
	})
}

// TestRegistryStateTransitions pins the §1 lifecycle the registry
// records: active ⇄ paused → draining, then offline on disconnect.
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

// TestSnapshotIsolation pins the deep copy: mutating a returned Node's
// capacity cannot corrupt the registry's next snapshot.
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
	n1.Capacity.Tiers[0] = "hacked"
	n1.State = "bogus"

	n2, _ := nodeState(t, h, testNodeID)
	if n2.Capacity.Bench["m-q4_tok_s"] != 31 ||
		n2.Capacity.Models[0].SlotsFree != 2 ||
		n2.Capacity.Tiers[0] != "open" ||
		n2.State != protocol.NodeStateActive {
		t.Errorf("registry snapshot corrupted via returned copy: %+v", n2)
	}
}

// TestDuplicateDialReplaces pins reconnect semantics: a new dial for
// the same node_id wins immediately — the old connection is closed,
// the registry entry belongs to the new session.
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

// TestHandshakeBadFirstFrame pins every first-frame failure branch
// of the handshake: a well-formed non-hello, garbage JSON, and a
// binary frame all get bad_message, close, and no registry entry.
func TestHandshakeBadFirstFrame(t *testing.T) {
	cases := []struct {
		name string
		send func(c *testClient)
	}{
		{
			name: "well-formed non-hello",
			send: func(c *testClient) { c.send(t, testCapacity(protocol.NodeStateActive)) },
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
	c := dialNode(t, srv, true) // dials, sends no hello

	start := time.Now()
	h.Close()
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("Close blocked %v — near the 400ms handshake timeout (the hang shape)", elapsed)
	}
	c.recvErr(t, 2*time.Second) // the dial is cut, not parked
}

// TestHubClose pins shutdown: Close disconnects every session, marks
// every node offline, and returns.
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

// TestEmptyTokensRejectEveryone pins that a hub with no tokens
// authenticates nobody — the empty map is fail-closed, not fail-open.
func TestEmptyTokensRejectEveryone(t *testing.T) {
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Tokens = nil
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectError(t, c, protocol.CodeAuthFailed)
	c.recvErr(t, 2*time.Second)
}

// TestCloseRefusesNewDials pins the post-Close gate: a hub that has
// begun closing answers the upgrade with a refusal, not a live
// session.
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

// TestOversizeFrameKillsSession pins the read-limit exception to
// "bad frames error without killing the session": a frame over
// ReadLimit cannot be bad_message-replied (the hub was never given
// the bytes), so the session ends — documented in hub.go's
// defaultReadLimit comment.
func TestOversizeFrameKillsSession(t *testing.T) {
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.ReadLimit = 512 // big enough for hello and welcome, small enough to trip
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
	// No error frame is possible — the hub never saw the message.
	c.recvErr(t, 2*time.Second)
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

// TestHelloEngineBuildRecorded pins §4's "the guildhall routes
// against hello's build number": the registry snapshot carries the
// build daemon.engine reported, it refreshes when the node
// reconnects, and an identity without a build token records 0 — the
// fail-closed floor.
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

	// The same node reconnects with a newer engine: the fresh hello's
	// build replaces the old one.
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
