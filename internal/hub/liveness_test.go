package hub_test

import (
	"context"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func livenessTestConfig(cfg *hub.Config) {
	cfg.PingInterval = 12 * time.Millisecond
	cfg.PingTimeout = 12 * time.Millisecond
	cfg.MaxMisses = 3
}

func TestLivenessMissedPingsMarkOffline(t *testing.T) {
	h, srv := startTestHub(t, livenessTestConfig)

	c := dialNode(t, srv, false)
	c.send(t, testHello(testNodeID, testToken))
	msg := oneShotRead(t, c)
	if w, ok := msg.(*protocol.Welcome); !ok {
		t.Fatalf("want welcome, got %T", msg)
	} else if w.HeartbeatS != hub.DefaultHeartbeatS {
		t.Errorf("welcome.heartbeat_s = %d, want default", w.HeartbeatS)
	}

	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.Connected && n.State == hub.StateOffline
	})
}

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
