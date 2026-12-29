package relay_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/testutil"
	"github.com/mcdonc/inferguild/protocol"
)

// waitActive polls the registry until the node is registered and
// advertising — the relay routes from that snapshot.
func waitActive(t *testing.T, h *hub.Hub, nodeID string) {
	t.Helper()
	testutil.Poll(
		t,
		fmt.Sprintf("node %s to become active in the registry", nodeID),
		2*time.Second,
		func() bool {
			n, ok := h.Get(nodeID)
			return ok && n.Connected && n.State == protocol.NodeStateActive
		},
	)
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
	testutil.Poll(
		t,
		fmt.Sprintf("node %s's advertised slots to reach %v", nodeID, want),
		2*time.Second,
		func() bool {
			n, ok := h.Get(nodeID)
			return ok && n.Connected && slotsMatch(n.Capacity, want)
		},
	)
}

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
