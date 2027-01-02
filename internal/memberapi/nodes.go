package memberapi

// NodeMint is POST /nodes's optional shape: the identity the mint
// supersedes (#245). A re-mint over a standing identity names it
// here, and the mint transaction revokes it — a re-attach leaves
// one live row, not two. Absent (the ordinary fresh machine),
// nothing is revoked.
type NodeMint struct {
	Replaces string `json:"replaces,omitempty"`
}

// NodeMintReply is the mint's answer (#245). The node token is in
// it once — the daemon stores it, and no route shows it again.
type NodeMintReply struct {
	Member string `json:"member"`
	NodeID string `json:"node_id"`
	Token  string `json:"token"`
}

// NodeEntry is one live node identity as GET /nodes carries it
// (#245): the id, the issued stamp, and the last-seen when the
// registry knows one. No credential material rides the read.
type NodeEntry struct {
	NodeID   string `json:"node_id"`
	Issued   string `json:"issued"`
	LastSeen string `json:"last_seen,omitempty"`
}

// NodeListView is GET /nodes's whole answer (#245): the caller's
// live node identities, how many, and the quota's cap — the
// member's visibility into which machines hold identities against
// their account and how close they sit to the cap.
type NodeListView struct {
	Member string      `json:"member"`
	Nodes  []NodeEntry `json:"nodes"`
	Quota  int         `json:"quota"`
}

// NodeRevokeReply is the node revoke's answer (#245): the id the
// revoke took, which the next hello fails auth against.
type NodeRevokeReply struct {
	Status string `json:"status"`
	NodeID string `json:"node_id"`
}
