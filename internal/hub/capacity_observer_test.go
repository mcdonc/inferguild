package hub_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// TestOnCapacityObservesValidatedAds pins the commitment tracker's
// feed (#270): every validated capacity advertisement reaches the
// registry observer, and an ad the hub refuses never does — the
// callback sees fact, never garbage.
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

	// The ad's state rides through: a paused ad is observed as
	// paused — the tracker's era flip hangs on it.
	c.send(t, testCapacity(protocol.NodeStatePaused))
	select {
	case s := <-got:
		if s != testNodeID+":paused" {
			t.Errorf("observed ad = %q, want %q:paused", s, testNodeID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnCapacity never fired for the paused ad")
	}

	// An invalid ad is refused before storage: the observer never
	// sees it.
	c.send(t, testCapacity("flying"))
	expectError(t, c, protocol.CodeBadMessage)
	select {
	case s := <-got:
		t.Fatalf("OnCapacity fired for an invalid ad: %q", s)
	case <-time.After(200 * time.Millisecond):
	}

	// The session stays alive through the refusal — the feed's death
	// would end the node's era for nothing.
	n, ok := nodeState(t, h, testNodeID)
	if !ok || !n.Connected {
		t.Error("the session died on an invalid ad")
	}
}

// TestOnCapacityAbsentIsSilent pins the nil shape: a guildhall with
// no tracker wired stores the ad and calls nothing.
func TestOnCapacityAbsentIsSilent(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	c.send(t, testCapacity(protocol.NodeStateActive))
	waitFor(t, 2*time.Second, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateActive
	})
	// The ad stored; no observer, no crash — the assertion is the
	// wait above returning.
}
