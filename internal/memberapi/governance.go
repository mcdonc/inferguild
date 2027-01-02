package memberapi

// Governance is the member acts' shape (#580): the assembly's
// decision, recorded verbatim. elevate, opt-out, and opt-in all
// carry it.
type Governance struct {
	Reason string `json:"reason"`
}

// DrawCap is the draw-cap act's shape (#266): the cap and the
// assembly's decision. The cap is a pointer so a missing cap and a
// cap of zero stay apart: zero is the draw opt-out, a legitimate
// decision, and the missing cap is the caller's mistake.
type DrawCap struct {
	Cap    *int64 `json:"cap"`
	Reason string `json:"reason"`
}

// Elevation is the elevate act's answer (#580): the member the
// mark landed on.
type Elevation struct {
	Member   string `json:"member"`
	Elevated bool   `json:"elevated"`
}

// Exemption is the opt-out and opt-in act's answer (#580): Exempt
// is true for opt-out and false for opt-in.
type Exemption struct {
	Member string `json:"member"`
	Exempt bool   `json:"exempt"`
}

// DrawCapResult is the draw-cap act's answer (#266): the member
// and the cap now in force.
type DrawCapResult struct {
	Member string `json:"member"`
	Cap    int64  `json:"cap"`
}

// Gift is POST /gift's shape (#580): the giver, the receiver, the
// groats, and the optional one-line note.
type Gift struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Groats int64  `json:"groats"`
	Note   string `json:"note"`
}

// GiftReply is the gift's answer: the committed entry and both new
// balances. The balances are a best-effort echo, the CLI's own
// posture: a read that fails there leaves the field out, and the
// committed gift stands.
type GiftReply struct {
	Entry       int64  `json:"entry"`
	From        string `json:"from"`
	To          string `json:"to"`
	Groats      int64  `json:"groats"`
	Note        string `json:"note,omitempty"`
	FromBalance *int64 `json:"from_balance,omitempty"`
	ToBalance   *int64 `json:"to_balance,omitempty"`
}
