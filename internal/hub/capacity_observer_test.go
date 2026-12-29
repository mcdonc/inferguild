package hub_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

func TestOnCapacityObservesValidatedAds(t *testing.T) {
	got := make(chan string, 8)
	h, srv := startTestHub(t, func(cfg *hub.Config) {
		cfg.OnCapacity = func(nodeID string, c *protocol.Capacity) {
			got <- nodeID + ":" + c.State
		}
	})
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testCapacity(protocol.NodeStateActive))
	select {
	case s := <-got:
		if s != testNodeID+":active" {
			t.Errorf("observed ad = %q, want %q:active", s, testNodeID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnCapacity never fired for a valid ad")
	}

	c.send(t, testCapacity(protocol.NodeStatePaused))
	select {
	case s := <-got:
		if s != testNodeID+":paused" {
			t.Errorf("observed ad = %q, want %q:paused", s, testNodeID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnCapacity never fired for the paused ad")
	}

	c.send(t, testCapacity("flying"))
	expectError(t, c, protocol.CodeBadMessage)
	select {
	case s := <-got:
		t.Fatalf("OnCapacity fired for an invalid ad: %q", s)
	case <-time.After(200 * time.Millisecond):
	}

	n, ok := nodeState(t, h, testNodeID)
	if !ok || !n.Connected {
		t.Error("the session died on an invalid ad")
	}
}

func TestOnCapacityAbsentIsSilent(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testCapacity(protocol.NodeStateActive))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateActive
	})
	// The ad stored; no observer, no crash — the assertion is the
	// wait above returning.
}
