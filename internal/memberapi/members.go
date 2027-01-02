package memberapi

// MemberRow is one roster row as GET /members carries it: the
// name and the invitation's word. A member the chain never vouched
// in — a founder mint or a token issue — carries no sponsor and no
// cosigner.
type MemberRow struct {
	Name     string `json:"name"`
	Sponsor  string `json:"sponsor,omitempty"`
	Cosigner string `json:"cosigner,omitempty"`
}

// MembersView is GET /members's whole answer (#509): the guild's
// current members in creation order. The common box, the dev
// member, and disabled members are out — the roster is the guild's
// people, the shape the size cap counts (#280).
type MembersView struct {
	Members []MemberRow `json:"members"`
}
