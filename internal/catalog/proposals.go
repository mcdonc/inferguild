// Proposal blessing (PROTOCOL.md §11, issue #119): the entry a
// blessed proposal becomes. The queue (the guildhall's ledger) holds
// the member's declared draft; approval merges it into the Book of
// Rates with the founder's two policy fields — tier and price —
// and nothing else typed by hand. This file owns the draft-to-entry
// shape so the approval surface and its tests share one constructor.
package catalog

import (
	"github.com/mcdonc/inferguild/protocol"
)

// DraftEntry builds the catalog entry a proposal becomes: the
// draft's declared facts — id, quant, context — with the founder's
// tier and price filled in (#540). The entry carries no bytes: no
// artifact set, no top-level files, no source URL. Challenge
// material, per-rung rates, and routing minimums are absent: a
// proposal carries none of them, and a founder who wants one edits
// the file by hand.
func DraftEntry(
	id, quant string,
	context int,
	tier string,
	price protocol.Price,
) protocol.ModelEntry {
	return protocol.ModelEntry{
		ID:      id,
		Quant:   quant,
		Context: context,
		Price:   price,
		TierMin: tier,
	}
}
