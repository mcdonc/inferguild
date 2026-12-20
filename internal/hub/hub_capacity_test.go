package hub_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/protocol"
)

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
// alive. The wire's absent is valid — an N−1 daemon's frame stores.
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
		return n.Capacity != nil &&
			n.Capacity.GPU.MemoryModel == protocol.MemoryModelUnified
	})
}

// TestInvalidCapacityEngineMode pins the arrival value policy for
// engine.mode (#83): a value outside §3's pair is a bad message —
// replied, not stored, session alive. The wire's absent is valid (a
// pre-#83 daemon's frame stores) and reads as guild-built downstream.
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
// models[].assurance (#84, attach-only #110): a value outside §3's
// ladder is a bad message; challenge-verified is refused whole
// until the challenge infrastructure mints it (a self-claimed rung
// that skips the digest gate is the fraud the ladder closes); and
// the field is REQUIRED — the absent field's old N−1 reading
// self-claimed hash-verified by silence, and with the guild-built
// serving nodes that reading justified gone, there is nothing left for
// silence to be honest about. The relay floors dispatch by this
// rung, so the wire is where a lie dies.
func TestInvalidCapacityAssurance(t *testing.T) {
	h, srv := startTestHub(t, nil)
	c := dialNode(t, srv, true)
	c.send(t, testHello(testNodeID, testToken))
	expectWelcome(t, c)

	bad := testCapacity(protocol.NodeStateActive)
	bad.Models[0].Assurance = "attested"
	c.send(t, bad)
	expectError(t, c, protocol.CodeBadMessage)

	// The unmintable rung: refused. No daemon can honestly send it
	// today.
	mintless := testCapacity(protocol.NodeStateActive)
	mintless.Models[0].Assurance = protocol.AssuranceChallengeVerified
	c.send(t, mintless)
	expectError(t, c, protocol.CodeBadMessage)

	// Silence is the dodge: the byte guarantee is not opt-out.
	// Refused, whatever the engine object says or omits.
	for _, body := range []*protocol.Capacity{
		func() *protocol.Capacity {
			omission := testCapacity(protocol.NodeStateActive)
			omission.Models[0].Assurance = ""
			return omission
		}(),
		func() *protocol.Capacity {
			omission := testCapacity(protocol.NodeStateActive)
			omission.Engine.Mode = protocol.EngineModeAttached
			omission.Models[0].Assurance = ""
			return omission
		}(),
	} {
		c.send(t, body)
		expectError(t, c, protocol.CodeBadMessage)
	}

	n, _ := nodeState(t, h, testNodeID)
	if n.Capacity != nil {
		t.Errorf("invalid assurance stored anyway: %+v", n.Capacity.Models)
	}
	if !n.Connected {
		t.Error("session died on an invalid assurance")
	}

	// The hash rung and declared store — the ladder a member can
	// honestly climb: the container hash (#89) or the declared word.
	for _, rung := range []string{
		protocol.AssuranceHashVerified,
		protocol.AssuranceDeclared,
	} {
		framed := testCapacity(protocol.NodeStateActive)
		framed.Models[0].Assurance = rung
		c.send(t, framed)
		want := rung
		waitFor(t, 2*time.Second, func() bool {
			n, _ := nodeState(t, h, testNodeID)
			return n.Capacity != nil && n.Capacity.Models[0].Assurance == want
		})
	}
}
