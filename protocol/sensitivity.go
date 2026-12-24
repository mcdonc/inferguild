package protocol

// Sensitivity tiers (#275, DESIGN: Privacy model) — how far a
// requester's prompt may reach. The capacity ad has carried the
// vocabulary since the first frame (§3's `tiers`); the request side
// now carries it too, as a header beside `x-guild-assurance-min`,
// and the gateway routes by it:
//
//   - local: never leaves the member's machine. The gateway refuses
//     to dispatch — the local-only mode DESIGN's table promises.
//   - trusted: rides endorsed nodes only — nodes whose owner the
//     requester endorses.
//   - open: anywhere in the guild. The phase-0 behavior, unchanged.
//
// Absent reads as open. The tiers double as legal-risk tiers
// (DESIGN: Lawfulness): a nervous member serves trusted only.
const (
	SensitivityLocal   = "local"
	SensitivityTrusted = "trusted"
	SensitivityOpen    = "open"
)

// SensitivityKnown reports whether s is one of the three tier words.
// The header's validation and the ad's own phase-0 check share the
// vocabulary, so one rule serves both ends.
func SensitivityKnown(s string) bool {
	switch s {
	case SensitivityLocal, SensitivityTrusted, SensitivityOpen:
		return true
	}
	return false
}
