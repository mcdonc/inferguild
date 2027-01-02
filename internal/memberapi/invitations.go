package memberapi

// InviteView is the attestation the confirm page renders and
// `guild join` reads (#157): the two signatures, the reason, the
// attested mailbox, the expiry. GET /invite/{code} answers it as
// JSON to every client that does not ask for HTML.
type InviteView struct {
	Invitee  string `json:"invitee"`
	Email    string `json:"email"`
	Sponsor  string `json:"sponsor"`
	Cosigner string `json:"cosigner,omitempty"`
	Reason   string `json:"reason"`
	Expires  string `json:"expires"` // the human-readable date the code dies
}

// Redeem is POST /invite/{code}/redeem's shape: the display name
// the new member goes by. It must be the attested invitee — the
// sponsor vouched for that person, and the invitation mints that
// member, not another (#120's rule).
type Redeem struct {
	Name string `json:"name"`
}

// RedeemReply is the mint's answer. The token is in it once — this
// response is the only place the plaintext ever travels after the
// mint, and the route never logs it.
type RedeemReply struct {
	Member string `json:"member"`
	Token  string `json:"token"`
}

// InviteDraft is the draft's JSON shape (#117): the invitee
// identity and the reason the invitee and the founder will both
// read.
type InviteDraft struct {
	Invitee string `json:"invitee"`
	Email   string `json:"email"`
	Reason  string `json:"reason"`
}

// Attestation is the wire shape of one invitation row: the
// attested fields verbatim, the code present only once minted, the
// signup URL beside it — the sponsor's hand-off tool — and, once
// granted, the minted token's fingerprint: the accepted account is
// answerable down to the token (#120).
type Attestation struct {
	ID         int64  `json:"id"`
	Invitee    string `json:"invitee"`
	Email      string `json:"email"`
	Reason     string `json:"reason"`
	Sponsor    string `json:"sponsor"`
	Cosigner   string `json:"cosigner,omitempty"`
	Status     string `json:"status"`
	Code       string `json:"code,omitempty"`
	SignupURL  string `json:"signup_url,omitempty"`
	Expires    string `json:"expires,omitempty"`
	Granted    bool   `json:"granted"`
	TokenHash  string `json:"token_hash,omitempty"`
	DraftedAt  string `json:"drafted_at"`
	CosignedAt string `json:"cosigned_at,omitempty"`
	MintedAt   string `json:"minted_at,omitempty"`
}
