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
	tok, err := s.apiKeys.Issue(req.Context(), member, label)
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
	owner, _, ok, err := s.apiKeys.Lookup(req.Context(), tok)
	if err != nil {
		// A store fault is not "not yours": the key may still be
		// live, and the 404 would claim the account does not hold
		// it. The truth goes to the log; the fixed sentence to the
		// client — the revoke's own posture, one call earlier
		// (#412).
		s.log.Error("token revoke lookup failed",
			"member", member, "err", err)
		http.Error(w, "the revoke failed — try again",
			http.StatusInternalServerError)
		return
	}
	if !ok || owner != member {
		http.Error(w, "no such token on your account", http.StatusNotFound)
		return
	}
	if err := s.apiKeys.Revoke(req.Context(), tok); err != nil {
		if errors.Is(err, apikey.ErrNoneToRevoke) {
			// The only way past the ownership check to this answer is
			// a concurrent revoke deleting it first — the caller's
			// goal is already met, so the answer is the same
			// success. Gone is gone, whoever said it first.
			s.log.Info("token revoke raced a concurrent revoke; answering "+
				"the same success", "member", member)
		} else {
			// A store fault is not a raced win: the key the member
			// meant to kill is still live, and the answer must not
			// say otherwise. The truth goes to the log; the fixed
			// sentence to the client, the node revoke's own posture.
			s.log.Error("token revoke failed",
				"member", member, "err", err)
			http.Error(w, "the revoke failed — try again",
				http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(map[string]string{"status": "revoked"})
}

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
	if _, _, ok, err := s.led.MemberFacts(req.Context(), name); err != nil {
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
	tok, err := s.apiKeys.Issue(req.Context(), name, label)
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
	n, err := s.apiKeys.RevokeLabeled(req.Context(), name, label)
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
