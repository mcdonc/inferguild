package hub_test

import (
	"testing"

	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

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

	c.send(t, testCapacity(protocol.NodeStateUnhealthy))
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.State == protocol.NodeStateUnhealthy
	})
}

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
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.GPU.MemoryModel == ""
	})

	unified := testCapacity(protocol.NodeStateActive)
	unified.GPU.Backend = "metal"
	unified.GPU.MemoryModel = protocol.MemoryModelUnified
	c.send(t, unified)
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil &&
			n.Capacity.GPU.MemoryModel == protocol.MemoryModelUnified
	})
}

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

	old := testCapacity(protocol.NodeStateActive)
	c.send(t, old)
	testutil.WaitFor(t, func() bool {
		n, _ := nodeState(t, h, testNodeID)
		return n.Capacity != nil && n.Capacity.Engine.Mode == ""
	})
}

// TestCapacityRungs pins the collapsed ladder's arrival gate
// (#536): declared is the rung every attached model claims; the
// hall's own mint (challenge-verified) and any unknown word are
// refused; the legacy shapes — the wire's absent and the retired
// hash-verified word — degrade to declared in place, so an old
// node's frames store and route as declared, never refuse.
func TestInvalidCapacityAssurance(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	bad := testCapacity(protocol.NodeStateActive)
	bad.Models[0].Assurance = "attested"
	c.send(t, bad)
	expectError(t, c, protocol.CodeBadMessage)

	mintless := testCapacity(protocol.NodeStateActive)
	mintless.Models[0].Assurance = protocol.AssuranceChallengeVerified
	c.send(t, mintless)
	expectError(t, c, protocol.CodeBadMessage)

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("invalid assurance stored anyway: %+v", n.Capacity.Models)
	}
	if !n.Connected {
		t.Error("session died on an invalid assurance")
	}

	for _, rung := range []string{
		protocol.AssuranceDeclared,
		"",
		protocol.AssuranceLegacyHashVerified,
	} {
		framed := testCapacity(protocol.NodeStateActive)
		framed.Models[0].Assurance = rung
		c.send(t, framed)
		testutil.WaitFor(t, func() bool {
			n, _ := nodeState(t, h, testNodeID)
			return n.Capacity != nil &&
				n.Capacity.Models[0].Assurance == protocol.AssuranceDeclared
		})
	}
	if n, _ := nodeState(t, h, testNodeID); !n.Connected {
		t.Error("session died on a legacy rung")
	}
}
