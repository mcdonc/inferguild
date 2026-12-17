package relay

import (
	"github.com/mcdonc/inferguild/protocol"
)

// pickNode chooses the node for one dispatch: an active, connected
// node whose advertisement carries the model with a free slot.
// §3: "routing decisions are made from this message alone" — the
// capacity advertisement, nothing else. Nodes() is sorted by id, so
// the choice is deterministic; excluded holds the nodes that already
// rejected or failed this request (reroute bookkeeping).
//
// This is the placeholder the router subissue replaces — session
// pinning, engine_build_min, placement policy, deprioritizing
// rejectors (DESIGN: Routing — "the router stays dumb on purpose:
// declared properties only").
func (r *Relay) pickNode(model string, excluded map[string]bool) (string, bool) {
	for _, n := range r.hub.Nodes() {
		if excluded[n.ID] || !n.Connected || n.State != protocol.NodeStateActive || n.Capacity == nil {
			continue
		}
		for _, ms := range n.Capacity.Models {
			if ms.ID == model && ms.SlotsFree > 0 {
				return n.ID, true
			}
		}
	}
	return "", false
}
