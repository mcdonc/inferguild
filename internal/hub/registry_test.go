package hub_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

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
		testutil.WaitFor(t, func() bool {
			n, _ := nodeState(t, h, testNodeID)
			return n.State == want
		})
	}

	c.close()
	testutil.WaitFor(t, func() bool {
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
	testutil.WaitFor(t, func() bool {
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
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateActive
	})

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c2)
	c1.recvErr(t)

	c2.send(t, testCapacity(protocol.NodeStatePaused))
	testutil.WaitFor(t, func() bool {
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
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return !n.LastAdvertised["m-q4"].IsZero()
	})

	c2 := dialNode(t, srv, true)
	c2.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c2)
	c1.recvErr(t)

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

	testutil.WaitFor(t, func() bool {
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
	testutil.WaitFor(t, func() bool {
		for _, n := range h.Nodes() {
			if n.Connected || n.State != hub.StateOffline {
				return false
			}
		}
		return true
	})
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
