package relay

import (
	"github.com/mcdonc/inferguild/protocol"
)

// pickNode chooses the node for one dispatch: an active, connected
// node whose advertisement carries the model with a free slot —
// and whose slot's digest the signed catalog confirms (#44, §3's
// "a model missing from the signed catalog makes the whole
// advertisement invalid"). §3: "routing decisions are made from
// this message alone" — the capacity advertisement, plus the Book
// of Rates that says what its digests mean. Nodes() is sorted by
// id, so the choice is deterministic; excluded holds the nodes
// that already rejected or failed this request (reroute
// bookkeeping).
//
// The digest gate is routing-only, per the issue: an unverified
// slot never receives a job.start, and a node's cataloged slots
// keep routing — the gate skips the slot, not the node. Without a
// catalog configured there is nothing to attest against: every
// slot routes, the pre-catalog world (the same seam the billing
// half keeps for flags).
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
			if ms.ID != model || ms.SlotsFree <= 0 {
				continue
			}
			if !r.attest(n.ID, model, ms.Digest) {
				continue
			}
			return n.ID, true
		}
	}
	return "", false
}

// attest is the digest gate (#44): a slot routes only when the
// signed catalog confirms its advertised digest is the manifest's.
// The refusal is loud — the operator's clue is here, in the
// guildhall's log, because the client sees only the honest
// model_not_found — and it names the sharpened vocabulary: an
// unknown digest names bytes the guild never signed.
//
// Like the pricing seam, the gate is one live read of the Book of
// Rates: a catalog reloading between this read, the estimate's
// price read, and the post's price read can judge one dispatch
// against two snapshots. That non-atomicity is the accepted shape
// (Billing.Catalog's doc): a snapshot captured at dispatch would be
// state for phase-0's worth.
func (r *Relay) attest(nodeID, model, digest string) bool {
	b := r.cfg.Billing
	if b == nil || b.Catalog == nil {
		return true // no Book of Rates configured: nothing to attest against
	}
	if b.Catalog.Advertised(model, digest) {
		return true
	}
	r.log.Warn("slot ignored for routing: advertised digest is not in the signed catalog",
		"node_id", nodeID, "model", model, "digest", digest)
	return false
}
