// Model proposals (PROTOCOL.md §11, issue #119): the node drafts
// its catalog entry, and the founder blesses it hall-side. One lane
// (#539): the frame carries the declared facts — id, quant,
// context, parameter count, serving-box VRAM — and nothing measured;
// quant and context are the member's claim, policed by the runtime
// gates, never by the founder's eye.
package protocol

import (
	"fmt"
)

// MaxProposalIDLen caps the string identity fields a proposal
// carries — the model id, the engine family, and the quant label.
// A proposal is untrusted input destined for a signed catalog and
// a founder's screen; a bounded field is the cheap half of that
// hygiene. The cap is generous: real ids, families, and quants sit
// far below it.
const MaxProposalIDLen = 128

// ModelPropose is the daemon's draft catalog entry (§11), sent when
// a configured model is absent from the signed catalog.
// Member-authenticated: the guildhall accepts it only on a
// session that hello'd (§1) — an unauthenticated session has no member to
// attribute the draft to, and the queue keys on the member.
//
// The proposal lane is one lane (#539): the frame carries the
// declared facts and nothing measured. Model is the proposed id,
// Quant and Context the claimed serving facts, Params the
// parameter count, VRAMTotalMB the serving box's VRAM — the facts
// the hall's tier suggestion reads (#536), zero when unstated,
// never a guess — and Engine the family that serves it. The policy
// half — tier and price — is the founder's, and never rides this
// frame. The frame carries no bytes (#536): no container, no file
// set, no digest — an old daemon's measured shape still decodes,
// its byte fields ignored by the unknown-field rule, and drafts
// nothing the hall would queue.
type ModelPropose struct {
	Envelope
	Model       string `json:"model"`
	Quant       string `json:"quant"`
	Context     int    `json:"context"`
	Engine      string `json:"engine"`
	Params      int    `json:"params"`
	VRAMTotalMB int    `json:"vram_total_mb"`
}

// ValidateModelPropose checks one proposal's shape (§11). The
// claimed quant and context must be present: the hall drafts the
// entry verbatim from the frame, and no technical field is
// founder-typed, so an absent claim is a refusal, not a blank.
// Params and VRAMTotalMB are optional — zero is the honest unstated
// value (#536) — and never negative: a parameter count and a byte
// count cannot be.
func ValidateModelPropose(p *ModelPropose) error {
	if p == nil {
		return fmt.Errorf("proposal: nil")
	}
	if err := bounded("model id", p.Model); err != nil {
		return err
	}
	if err := bounded("quant", p.Quant); err != nil {
		return err
	}
	if err := bounded("engine family", p.Engine); err != nil {
		return err
	}
	if p.Context <= 0 {
		return fmt.Errorf(
			"proposal %s: context %d — a claimed context is positive; the hall "+
				"cannot draft the entry without it",
			p.Model,
			p.Context,
		)
	}
	if p.Params < 0 {
		return fmt.Errorf(
			"proposal %s: params %d is negative — a parameter count is a "+
				"count; zero is the unstated value",
			p.Model,
			p.Params,
		)
	}
	if p.VRAMTotalMB < 0 {
		return fmt.Errorf(
			"proposal %s: vram_total_mb %d is negative — memory is a byte "+
				"count; zero is the unstated value",
			p.Model,
			p.VRAMTotalMB,
		)
	}
	return nil
}

func bounded(name, value string) error {
	switch {
	case value == "":
		return fmt.Errorf("proposal: empty %s", name)
	case len(value) > MaxProposalIDLen:
		return fmt.Errorf(
			"proposal: %s is %d bytes — the cap is %d",
			name,
			len(value),
			MaxProposalIDLen,
		)
	}
	return nil
}
