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
		return n.Capacity != nil &&
			n.Capacity.GPU.MemoryModel == protocol.MemoryModelUnified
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
