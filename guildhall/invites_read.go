package main

// The invitation surface's reads (#117, #321): the three GET
// handlers — the chain, the queue, and one attestation — and the
// attestation wire shape they answer with. Split out of invites.go
// to keep the surface under the file-length cap (#9) as the
// invitation feature grows.

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// listHandler serves GET /invitations: the founder reads the whole
// attestation chain (the issue's visibility promise); a member
// reads the invitations they stand behind.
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
		inv, err = s.led.Invitations()
	} else {
		inv, err = s.led.InvitationsFor(member)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// pendingHandler serves GET /invitations/pending: the queue of
// drafts awaiting a cosign (#321). Every authenticated member reads
// it — visibility is not eligibility — and each entry carries its
// attestation id, so a member can read the queue and run
// `guild invite cosign <id>` without the sponsor announcing it.
// The full attestation answers: a member who cosigns sees the whole
// row anyway, and a reduced shape would push members back to
// asking the sponsor for the reason. An empty queue answers [].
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
	inv, err := s.led.PendingInvitations()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	out := make([]attestation, 0, len(inv))
	for i := range inv {
		out = append(out, newAttestation(&inv[i], s))
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
}

// getHandler serves GET /invitations/{id}: one attestation, visible
// to the founder and the two members whose signatures it carries —
// nobody else, and with no difference between unknown and
// unseen (no oracle).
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
	inv, err := s.led.Invitation(id)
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

// maySee answers who can read one attestation: the founder, the
// sponsor, or the cosigner.
func (s *inviteSurface) maySee(
	member string,
	inv *ledger.Invitation,
) bool {
	if s.founder != "" && member == s.founder {
		return true
	}
	return member == inv.Sponsor || member == inv.Cosigner
}

// attestation is the wire shape of one invitation row: the
// attested fields verbatim, the code present only once minted, the
// signup URL beside it — the sponsor's hand-off tool — and, once
// granted, the minted token's fingerprint: the accepted account is
// answerable down to the token (#120).
type attestation struct {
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

// newAttestation maps a row to its wire shape.
func newAttestation(inv *ledger.Invitation, s *inviteSurface) attestation {
	a := attestation{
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
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(newAttestation(inv, s))
}

// expiresOf parses a minted row's expiry for the mail's human
// date. The mint always stamps a parseable expiry, so the zero
// value answers only a corrupted row — and the store's own gate
// would have refused that grant long before the mail.
func expiresOf(inv *ledger.Invitation) time.Time {
	t, err := time.Parse(time.RFC3339Nano, inv.Expires)
	if err != nil {
		return time.Time{}
	}
	return t
}
