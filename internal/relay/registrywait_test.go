package relay_test

import (
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/protocol"
)

// Registry-wait helpers: the relay routes on the hub's registry
// snapshot, and a capacity frame crosses two goroutines (the node's
// write, the hub's read loop) before it lands there — so a request
// a test makes after an advertisement must wait for the registry to
// hold it, or it routes on the previous frame.

// waitActive polls the registry until the node is registered and
// advertising — the relay routes from that snapshot.
func waitActive(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && n.Connected &&
			n.State == protocol.NodeStateActive {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s never became active in the registry", nodeID)
}

// waitSlots waits until the registry holds exactly want as the
// node's advertised slots — the snapshot a dispatch reads. A
// capacity frame crosses two goroutines (the node's write, the
// hub's read loop) before it lands, so a POST that depends on new
// slot content waits here: without it, the request routes on the
// previous frame — the CI flake TestMixedRungSlotsGateAndRoute
// showed (want 404, got 200 on the stale attested slot).
func waitSlots(
	t *testing.T,
	h *hub.Hub,
	nodeID string,
	want []protocol.ModelSlot,
) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok := h.Get(nodeID); ok && n.Connected &&
			slotsMatch(n.Capacity, want) {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("node %s's advertised slots never reached %v", nodeID, want)
}

// slotsMatch reports whether c advertises exactly want, slot for
// slot. ModelSlot is comparable, so the fields that gate routing —
// id, digest, rung, headroom — compare whole.
func slotsMatch(c *protocol.Capacity, want []protocol.ModelSlot) bool {
	if c == nil || len(c.Models) != len(want) {
		return false
	}
	for i := range want {
		if c.Models[i] != want[i] {
			return false
		}
	}
	return true
}
