package memberapi

// TokenIssue is POST /tokens' shape: the label naming the app. The
// founder's mint for another member (POST /members/{name}/tokens)
// carries the same shape (#186).
type TokenIssue struct {
	Label string `json:"label"`
}

// TokenIssueReply is a mint's answer (#154): the key is in it
// once — this response is the only place the plaintext ever
// travels, and the route never logs it.
type TokenIssueReply struct {
	Member string `json:"member"`
	Label  string `json:"label"`
	Token  string `json:"token"`
}

// TokenRevoke is POST /tokens/revoke's shape: the plaintext token
// to kill.
type TokenRevoke struct {
	Token string `json:"token"`
}

// TokenRevokeReply is the member's own revoke's answer.
type TokenRevokeReply struct {
	Status string `json:"status"`
}

// MemberTokenRevoke is the founder revoke's shape: the label names
// the app, the path names the member (#186).
type MemberTokenRevoke struct {
	Label string `json:"label"`
}

// MemberTokenRevokeReply is the founder revoke's answer: how many
// keys the label killed, and whose.
type MemberTokenRevokeReply struct {
	Status  string `json:"status"`
	Revoked int    `json:"revoked"`
	Member  string `json:"member"`
	Label   string `json:"label"`
}
