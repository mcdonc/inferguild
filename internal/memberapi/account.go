package memberapi

// Invites is one member's invitation eligibility, computed by the
// guildhall from the rulebook (#117) — the badges are facts, not
// math the member does. The refusals carry the reason, so a "no"
// badge says what would change it. The tab carries it (#158: the
// page that rendered the badges is gone).
type Invites struct {
	CanInvite bool   `json:"can_invite"`
	CanCosign bool   `json:"can_cosign"`
	NotInvite string `json:"not_invite,omitempty"` // why not, when it is no
	NotCosign string `json:"not_cosign,omitempty"`
}

// TabEntry is one journal line as the tab carries it.
type TabEntry struct {
	ID     int64  `json:"id"`
	Debit  string `json:"debit"`
	Credit string `json:"credit"`
	Groats int64  `json:"groats"`
	Kind   string `json:"kind"`
	Job    string `json:"job,omitempty"`
	Node   string `json:"node,omitempty"`
	Model  string `json:"model,omitempty"`
	Voided bool   `json:"voided,omitempty"`
	Note   string `json:"note,omitempty"`
}

// TabProposal is one proposal record as the tab carries it: the
// draft's declared facts and the decision's state.
type TabProposal struct {
	ID          int64  `json:"id"`
	Model       string `json:"model"`
	Quant       string `json:"quant"`
	Context     int    `json:"context"`
	Params      int    `json:"params"`
	VRAMTotalMB int    `json:"vram_total_mb"`
	Status      string `json:"status"`
	Reason      string `json:"reason,omitempty"`
	ProposedAt  string `json:"proposed_at"`
	DecidedAt   string `json:"decided_at,omitempty"`
}

// TabEvent is one member event as the tab carries it.
type TabEvent struct {
	TS     string `json:"ts"`
	Kind   string `json:"kind"`
	Detail string `json:"detail"`
}

// Tab is GET /account/tab's whole answer: the numbers, the newest
// entries, the proposal records, and the member events — the
// pull-record view (#157), the account's facts in machine shape.
// Invitations carries the rulebook's badges (#117) when the
// invitation surface is mounted (#158: the page that rendered them
// is gone; the tab is the member's read).
type Tab struct {
	Member      string        `json:"member"`
	Balance     int64         `json:"balance"`
	Floor       int64         `json:"floor"`
	Earnings    int64         `json:"earnings"`
	Address     string        `json:"address,omitempty"`
	Invitations *Invites      `json:"invitations,omitempty"`
	Entries     []TabEntry    `json:"entries"`
	Proposals   []TabProposal `json:"proposals"`
	Events      []TabEvent    `json:"events"`
}

// Status is GET /account/status's answer — the machine route's
// ledger numbers (#55), sized to what its one consumer reads. The
// node inventory stays out: it scales with the guild, and the
// CLI's serving block is the daemon's own, read locally.
type Status struct {
	Member   string `json:"member"`
	Balance  int64  `json:"balance"`
	Floor    int64  `json:"floor"`
	Earnings int64  `json:"earnings"`
}

// Box is GET /box's answer (#582): the common box's depth, the
// club's own account.
type Box struct {
	Balance int64 `json:"balance"`
}

// AddressSet is POST /account/address's shape: the new mailbox.
type AddressSet struct {
	Address string `json:"address"`
}

// AddressReply is POST /account/address's answer: the member the
// change landed for and the address now on file.
type AddressReply struct {
	Member  string `json:"member"`
	Address string `json:"address"`
}
