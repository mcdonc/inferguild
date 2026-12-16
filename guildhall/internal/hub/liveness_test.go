package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/guildhall/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// livenessTestConfig gives the hub millisecond-scale ping timing: a
// ping every 12ms, each pong due within 12ms, offline on the 3rd
// miss. The clock and the defaults stay real — only the intervals
// shrink, which is exactly the injectability PROTOCOL.md §1.4's
// 20s/3-miss rule needs to be testable.
func livenessTestConfig(cfg *hub.Config) {
	cfg.PingInterval = 12 * time.Millisecond
	cfg.PingTimeout = 12 * time.Millisecond
	cfg.MaxMisses = 3
}

// TestLivenessMissedPingsMarkOffline pins §1.4: a node that stops
// answering pings is marked offline and disconnected after 3 misses.
// The dead node is a dial whose client never reads — no read path, no
// pong, the shape of a frozen or network-parted beadle.
func TestLivenessMissedPingsMarkOffline(t *testing.T) {
	h, srv := startTestHub(t, livenessTestConfig)

	// Handshake over a one-shot read, then the client goes silent.
	c := dialNode(t, srv, false)
	c.send(t, testHello(testNodeID, testToken))
	msg := oneShotRead(t, c)
	if w, ok := msg.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome, got %T", msg)
	} else if w.HeartbeatS != hub.DefaultHeartbeatS {
		t.Errorf("welcome.heartbeat_s = %d, want default", w.HeartbeatS)
	}

	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

// TestLivenessPongingNodeStaysOnline pins the other half of §1.4: a
// node that keeps answering stays connected — liveness tracking must
// not evict healthy nodes — and each pong counts as being heard from.
func TestLivenessPongingNodeStaysOnline(t *testing.T) {
	h, srv := startTestHub(t, livenessTestConfig)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	seen1, _ := nodeState(t, h, testNodeID)
	// 40 ping intervals: long enough that a false miss would evict.
	time.Sleep(40 * 12 * time.Millisecond)
	n, ok := nodeState(t, h, testNodeID)
	if !ok || !n.Connected {
		t.Fatalf("healthy node evicted: %+v", n)
	}
	if n.State == hub.StateOffline {
		t.Fatal("healthy node marked offline")
	}
	if !n.LastSeen.After(seen1.LastSeen) {
		t.Error("last-seen did not advance across pongs")
	}
}

// oneShotRead reads a single frame on a client with no read loop —
// the handshake read for the dead-node test.
func oneShotRead(t *testing.T, c *testClient) protocol.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(c.ctx, 2*time.Second)
	defer cancel()
	_, b, err := c.conn.Read(ctx)
	if err != nil {
		t.Fatalf("one-shot read: %v", err)
	}
	msg, derr := protocol.Decode(b)
	if derr != nil {
		t.Fatalf("one-shot decode: %v", derr)
	}
	return msg
}
