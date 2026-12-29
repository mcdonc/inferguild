// Proposal blessing (PROTOCOL.md §11, issue #119): the entry a
// blessed proposal becomes. The queue (the guildhall's ledger) holds
// the member's measured draft; approval merges it into the Book of
// Rates with the founder's two policy fields — tier and price —
// and nothing else typed by hand. This file owns the draft-to-entry
// shape so the approval surface and its tests share one constructor.
package catalog

import (
	"github.com/mcdonc/inferguild/protocol"
)

// DraftEntry builds the catalog entry a proposal becomes: the
// proposal's identity and measured set verbatim — id, quant,
// context, the container set — with the founder's tier and price
// filled in. The entry is container-addressed (#89): its files ride
// the artifact set, no top-level manifest, no source URL — attach
// mode never fetches, and a blessed entry makes no transport
// promise the guild does not keep. Validate admits the shape
// (files, artifacts, or both). Challenge material, per-rung rates,
// and routing minimums are absent: a proposal carries none of them,
// and a founder who wants one edits the file by hand.
//
// The declared (appliance) lane (#481) is the exception: a
// proposal with no container and no files blesses into an entry
// with no artifact set. The entry claims no bytes; the rung alone
// is the claim, and the challenge is the byte substitute.
func DraftEntry(
	p *protocol.ModelPropose,
	tier string,
	price protocol.Price,
) protocol.ModelEntry {
	files := make([]protocol.ModelFile, len(p.Files))
	copy(files, p.Files)
	entry := protocol.ModelEntry{
		ID:      p.Model,
		Quant:   p.Quant,
		Context: p.Context,
		Price:   price,
		TierMin: tier,
	}
	if p.Container != "" {
		entry.Artifacts = []protocol.ArtifactSet{
			{Format: p.Container, Files: files},
		}
	}
	return entry
}
