package main

// The member roster's read (#509): GET /members, answered to any
// valid member token. A row carries the member name and the
// invitation's word — sponsor and cosigner — and nothing else: no
// address, no email, no groats, no standing. Names are already
// public through the leaderboard, and the attestation chain already
// carries sponsor and cosigner to token holders (#117, #321), so
// the roster adds no new sensitive information. Visibility is not
// eligibility: every member reads the roster, and the acts stay
// gated.

import (
	"net/http"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// memberEntry is one roster row as GET /members carries it: the
// name and the invitation's word. A member the chain never vouched
// in — a founder mint or a token issue — carries no sponsor and no
// cosigner.
type memberEntry struct {
	Name     string `json:"name"`
	Sponsor  string `json:"sponsor,omitempty"`
	Cosigner string `json:"cosigner,omitempty"`
}

// memberListReply is GET /members's whole answer: the guild's
// current members in creation order. The common box, the dev
// member, and disabled members are out — the roster is the guild's
// people, the shape the size cap counts (#280).
type memberListReply struct {
	Members []memberEntry `json:"members"`
}

func (s *memberSurface) memberListHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needLedger(w) {
		return
	}
	names, err := s.led.GuildMembers(req.Context())
	if err != nil {
		s.log.Error("member list failed", "member", member, "err", err)
		http.Error(w, "the list failed — try again",
			http.StatusInternalServerError)
		return
	}
	grants, err := s.led.Grants(req.Context())
	if err != nil {
		s.log.Error("member list: the grants read failed",
			"member", member, "err", err)
		http.Error(w, "the list failed — try again",
			http.StatusInternalServerError)
		return
	}
	byName := make(map[string]*ledger.Invitation, len(grants))
	for i := range grants {
		byName[grants[i].Invitee] = &grants[i]
	}
	out := make([]memberEntry, 0, len(names))
	for _, name := range names {
		e := memberEntry{Name: name}
		if g, ok := byName[name]; ok {
			e.Sponsor = g.Sponsor
			e.Cosigner = g.Cosigner
		}
		out = append(out, e)
	}
	writeJSON(w, http.StatusOK, memberListReply{Members: out})
}
