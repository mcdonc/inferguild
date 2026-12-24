package main

// The token routes of the member API, split out of member_api.go to
// keep that file under the length cap. The member mints and revokes
// their own API keys (#154, #157); the founder does the same for a
// member (#186, #191). The surface, its wiring, and the auth gates
// stay in member_api.go.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/mcdonc/inferguild/internal/apikey"
)

// tokenIssueBody is POST /tokens' shape: the label naming the app.
type tokenIssueBody struct {
	Label string `json:"label"`
}

// tokenIssueHandler serves POST /tokens — #154's mint path,
// member-side: the member token mints an API key for the
// caller's own account, one label per app. The founder hand-carry
// dies. The plaintext rides this reply alone; the store keeps its
// hash.
func (s *memberSurface) tokenIssueHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	var body tokenIssueBody
	if !decodeBody(w, req, &body) {
		return
	}
	// The store's own label rule routes a bad label to the client's
	// 400; what slips past it is a store failure — the mint route's
	// 500. One implementation, no drift.
	label := strings.TrimSpace(body.Label)
	if err := apikey.CheckLabel(label); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tok, err := s.apiKeys.Issue(member, label)
	if err != nil {
		// A label fault was refused above; what is left is a store
		// failure — the mint route's 500, not a client mistake.
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{
		"member": member, "label": label, "token": tok,
	})
}

// tokenRevokeBody is POST /tokens/revoke's shape: the plaintext
// token to kill.
type tokenRevokeBody struct {
	Token string `json:"token"`
}

// tokenRevokeHandler serves POST /tokens/revoke: the member kills
// one of their own API keys by its plaintext. A token bound
// to another member is a 404 — the reply says nothing about whose
// it was (no oracle), and the caller's own tokens stand.
func (s *memberSurface) tokenRevokeHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	var body tokenRevokeBody
	if !decodeBody(w, req, &body) {
		return
	}
	tok := strings.TrimSpace(body.Token)
	if tok == "" {
		http.Error(w, "the revoke needs the token", http.StatusBadRequest)
		return
	}
	owner, _, ok := s.apiKeys.Lookup(tok)
	if !ok || owner != member {
		http.Error(w, "no such token on your account", http.StatusNotFound)
		return
	}
	if err := s.apiKeys.Revoke(tok); err != nil {
		// The only way past the ownership check is a concurrent
		// revoke deleting it first — the caller's goal is already
		// met, so the answer is the same success. Revoke here is
		// idempotent: gone is gone, whoever said it first.
		s.log.Info("token revoke raced a concurrent revoke; answering "+
			"the same success", "member", member)
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{"status": "revoked"})
}

// memberTokenIssueHandler serves POST /members/{name}/tokens
// (#191): the founder mints an API key for another member.
// POST /tokens mints the caller's own (#154, #157); this is the
// same mint with the member read from the path and the founder's
// token on the call. The target must be a member the ledger knows
// — a token for a ghost is a metering row nobody can reconcile.
func (s *memberSurface) memberTokenIssueHandler(
	w http.ResponseWriter,
	req *http.Request,
	founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	if !s.needLedger(w) {
		return
	}
	name := strings.TrimSpace(req.PathValue("name"))
	if name == "" {
		http.Error(w, "the mint needs a member", http.StatusBadRequest)
		return
	}
	if _, _, ok, err := s.led.MemberFacts(name); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	} else if !ok {
		http.Error(w, "no member "+name+" in the ledger",
			http.StatusNotFound)
		return
	}
	var body tokenIssueBody
	if !decodeBody(w, req, &body) {
		return
	}
	label := strings.TrimSpace(body.Label)
	if err := apikey.CheckLabel(label); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	tok, err := s.apiKeys.Issue(name, label)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder minted an API key",
		"founder", founder, "member", name, "label", label)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{
		"member": name, "label": label, "token": tok,
	})
}

// memberTokenRevokeBody is the founder revoke's shape: the label
// names the app, the path names the member (#186).
type memberTokenRevokeBody struct {
	Label string `json:"label"`
}

// memberTokenRevokeHandler serves POST /members/{name}/tokens/
// revoke (#186's founder half, moved behind the member token by
// #191): the founder kills a member's app token by the two names
// the store records beside every hash — the member from the path,
// the label from the body. No plaintext changes hands; the leak
// report names the app, not the secret. A member/label pair the
// store does not know is the honest 404.
func (s *memberSurface) memberTokenRevokeHandler(
	w http.ResponseWriter,
	req *http.Request,
	founder string,
) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	if !s.needTokens(w) {
		return
	}
	name := strings.TrimSpace(req.PathValue("name"))
	if name == "" {
		http.Error(w, "the revoke needs a member", http.StatusBadRequest)
		return
	}
	var body memberTokenRevokeBody
	if !decodeBody(w, req, &body) {
		return
	}
	label := strings.TrimSpace(body.Label)
	if label == "" {
		http.Error(w, "the revoke needs the label", http.StatusBadRequest)
		return
	}
	n, err := s.apiKeys.RevokeLabeled(name, label)
	if err != nil {
		if errors.Is(err, apikey.ErrNoneLabeled) {
			http.Error(w, "no API key of "+name+" carries the label "+
				label, http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.log.Info("founder revoked API keys",
		"founder", founder, "member", name, "label", label, "revoked", n)
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]any{
		"status": "revoked", "revoked": n, "member": name, "label": label,
	})
}
