package memberapi

import "github.com/mcdonc/inferguild/protocol"

// Proposal is the wire shape of one queued draft (#540): the
// declared facts pre-filled, the derived defaults spelled, and the
// conflicts the queue can see named — the catalog's entry holding
// different declared facts, or a rival draft stating different
// ones.
type Proposal struct {
	Member         string         `json:"member"`
	Node           string         `json:"node"`
	Model          string         `json:"model"`
	Quant          string         `json:"quant"`
	Context        int            `json:"context"`
	Params         int            `json:"params"`
	VRAMTotalMB    int            `json:"vram_total_mb"`
	Engine         string         `json:"engine"`
	ProposedAt     string         `json:"proposed_at"`
	SuggestedPrice protocol.Price `json:"suggested_price"`
	Conflicts      []string       `json:"conflicts,omitempty"`
}

// CatalogApprove is the approve call's shape: the member and the
// model to bless, the optional price override, and the optional
// entry id the bless lands under.
type CatalogApprove struct {
	Member   string `json:"member"`
	Model    string `json:"model"`
	PriceIn  *int64 `json:"price_in"`
	PriceOut *int64 `json:"price_out"`
	As       string `json:"as"`
}

// CatalogDeny is the deny call's shape: the member and the model
// to refuse, and the reason the member hears.
type CatalogDeny struct {
	Member string `json:"member"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// ApproveResult is the approve call's reply: what was blessed,
// into what, and how it reaches the nodes — the watch republishes
// within its poll interval, no restart.
type ApproveResult struct {
	Approved       bool           `json:"approved"`
	AlreadyBlessed bool           `json:"already_blessed,omitempty"`
	Member         string         `json:"member"`
	Model          string         `json:"model"`
	EntryID        string         `json:"entry_id"`
	Price          protocol.Price `json:"price"`
	CatalogVersion int            `json:"catalog_version"`
	Note           string         `json:"note"`
}

// DenyResult is the deny call's reply: the refusal, and the reason
// the member hears (#126).
type DenyResult struct {
	Denied bool   `json:"denied"`
	Member string `json:"member"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// CatalogDelist is the delist call's shape (#473): the model id to
// pull from the Book of Rates. The member's name is the token's,
// never the body's — a delist is the member's own act, and the
// body carrying a name would make it a forgery surface.
type CatalogDelist struct {
	Model string `json:"model"`
}

// DelistResult is the delist call's reply (#473): what left the
// book, at what version, how many machines were reached with the
// drop directive, what happens next on the nodes, and whether the
// founder pulled an entry no proposal of theirs stood behind
// (#504).
type DelistResult struct {
	Delisted       bool   `json:"delisted"`
	Member         string `json:"member"`
	Model          string `json:"model"`
	CatalogVersion int    `json:"catalog_version"`
	Notified       int    `json:"notified"`
	Machines       int    `json:"machines"`
	Founder        bool   `json:"founder"`
	Note           string `json:"note"`
}

// CatalogView is GET /catalog's whole answer (#180): the accepted
// snapshot's version, signature, and model list — the same halves
// catalog.update carries, so a reader can hold a signature and the
// body it signs together.
type CatalogView struct {
	CatalogVersion int              `json:"catalog_version"`
	Signature      string           `json:"signature"`
	Catalog        protocol.Catalog `json:"catalog"`
}
