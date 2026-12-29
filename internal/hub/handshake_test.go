package hub_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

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
			c.recvErr(t)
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
	c.recvErr(t)

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, "ntok_wrong_token"))
	expectError(t, c2, protocol.CodeAuthFailed)
	c2.recvErr(t)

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
	c1 := connectNode(t, srv)
	c1.send(t, testCapacity(protocol.NodeStateActive))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Connected && n.State == protocol.NodeStateActive
	})

	// The hostile dial: same node id, wrong token.
	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, "ntok_wrong_token"))
	expectError(t, c2, protocol.CodeAuthFailed)
	c2.recvErr(t)
	// The failed dial's cleanup is asynchronous: give it time to
	// run if it is going to, then hold the line.
	time.Sleep(500 * time.Millisecond)
	if got := down.count(); got != 0 {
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
	testutil.WaitFor(
		t,
		func() bool { return down.count() == 1 },
	)
}

func TestHelloAuthenticatesAgainstFingerprintStore(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.Mint(ctx, testNodeID, testToken); err != nil {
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
	c2.recvErr(t)

	c3 := dialNode(t, srv, true)
	c3.send(t, testHello(testNodeID, identity.Fingerprint(testToken)))
	expectError(t, c3, protocol.CodeAuthFailed)
	c3.recvErr(t)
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
			c.recvErr(t)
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
	c.recvErr(t)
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
	c.recvErr(t)
}

func TestEmptyTokensRejectEveryone(t *testing.T) {
	_, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.Tokens = nil
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectError(t, c, protocol.CodeAuthFailed)
	c.recvErr(t)
}

func TestHelloEngineBuildRecorded(t *testing.T) {
	h, srv := startTestHub(t, nil)

	hl := testHello(testNodeID, testToken)
	hl.Daemon.Engine = "llama.cpp b1337"
	c := dialNode(t, srv, true)
	c.send(t, hl)
	expectWelcome(t, c)
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.EngineBuild == 1337
	})

	hl.Daemon.Engine = "llama.cpp b2000"
	c2 := dialNode(t, srv, true)
	c2.send(t, hl)
	expectWelcome(t, c2)
	testutil.WaitFor(t, func() bool {
		n, ok := nodeState(t, h, testNodeID)
		return ok && n.EngineBuild == 2000
	})

	c3 := dialNode(t, srv, true)
	hl2 := testHello("n_other", "ntok_other_node")
	hl2.Daemon.Engine = "engine-without-a-build"
	c3.send(t, hl2)
	expectWelcome(t, c3)
	testutil.WaitFor(t, func() bool {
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

func (s *faultingStore) Lookup(
	context.Context, string,
) (string, string, bool, error) {
	return "", "", false, s.err
}

func (s *faultingStore) Mint(context.Context, string, string) error {
	return nil
}

func (s *faultingStore) Bind(context.Context, string, string) error {
	return nil
}

func (s *faultingStore) Revoke(context.Context, string) error {
	return nil
}

func (s *faultingStore) RevokeMember(context.Context, string) (int, error) {
	return 0, nil
}

func (s *faultingStore) List(context.Context) ([]identity.Binding, error) {
	return nil, nil
}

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
	c.recvErr(t)

	log := logBuf.String()
	if !strings.Contains(log, "node auth lookup failed") {
		t.Errorf("the fault is not the operator's signal:\n%s", log)
	}
	if strings.Contains(log, testToken) {
		t.Errorf("the token leaked into the log:\n%s", log)
	}
}
