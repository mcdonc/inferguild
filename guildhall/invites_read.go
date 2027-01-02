package main

// The invitation surface's reads (#117, #321): the three GET
// handlers — the chain, the queue, and one attestation — and the
// attestation wire shape they answer with. Split out of invites.go
// to keep the surface under the file-length cap (#9) as the
// invitation feature grows.

import (
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/memberapi"
)

func (s *inviteSurface) listHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	var (
		inv []ledger.Invitation
		err error
	)
	if member == s.founder && s.founder != "" {
		inv, err = s.led.Invitations(req.Context())
	} else {
		inv, err = s.led.InvitationsFor(req.Context(), member)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]memberapi.Attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *inviteSurface) pendingHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	inv, err := s.led.PendingInvitations(req.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]memberapi.Attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *inviteSurface) getHandler(
	w http.ResponseWriter,
	req *http.Request,
	member string,
) {
	if req.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	id, ok := invitationID(w, req)
	if !ok {
		return
	}
	inv, err := s.led.Invitation(req.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if inv == nil || !s.maySee(member, inv) {
		http.Error(w, "no such invitation", http.StatusNotFound)
		return
	}
	s.serveAttestation(w, http.StatusOK, inv)
}

func (s *inviteSurface) maySee(
	member string,
	inv *ledger.Invitation,
) bool {
	if s.founder != "" && member == s.founder {
		return true
	}
	return member == inv.Sponsor || member == inv.Cosigner
}

func newAttestation(
	inv *ledger.Invitation, s *inviteSurface,
) memberapi.Attestation {
	a := memberapi.Attestation{
		ID: inv.ID, Invitee: inv.Invitee, Email: inv.Email,
		Reason: inv.Reason, Sponsor: inv.Sponsor, Cosigner: inv.Cosigner,
		Status: inv.Status, Code: inv.Code, Expires: inv.Expires,
		Granted: inv.GrantedAt != "", TokenHash: inv.TokenHash,
		DraftedAt:  inv.DraftedAt,
		CosignedAt: inv.CosignedAt, MintedAt: inv.MintedAt,
	}
	if inv.Code != "" {
		a.SignupURL = s.signupURL(inv.Code)
	}
	return a
}

func (s *inviteSurface) serveAttestation(
	w http.ResponseWriter,
	status int,
	inv *ledger.Invitation,
) {
	writeJSON(w, status, newAttestation(inv, s))
}

func expiresOf(inv *ledger.Invitation) time.Time {
	t, err := time.Parse(time.RFC3339Nano, inv.Expires)
	if err != nil {
		return time.Time{}
	}
	return t
}
