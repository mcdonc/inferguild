// The invite confirm page (#117): the click surface behind the
// mint's mail — the read half. The link-confirm page (#115) shows
// which machine asked to join; this one shows who answered for the
// person. The code is the capability — whoever holds the URL sees
// the attestation the two signatures made: invited by, vouched by,
// the sponsor's reason, the mailbox it was made for, the expiry.
// The signup form (#120) lives at GET /signup/{code} and this page
// links to it; a browser that lands here signs up from there, and
// every non-browser client — `guild join` above all (#157) — reads
// the attestation here as JSON.

package foyer

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/mcdonc/inferguild/internal/invite"
)

// The lookup seam's answers, mapped to statuses the same way the
// link page maps the hub's: expired is 410, the hall's own
// breakage is 500 with the fixed sentence, and everything else
// that is not a live attestation is 404.
var (
	// ErrInviteUnknown: no live minted attestation carries this
	// code — unknown, never minted (a draft has no code), or
	// already spent. One answer for all three, no oracle.
	ErrInviteUnknown = errors.New("unknown invite code")
	// ErrInviteExpired: the code was real and its week ran out.
	ErrInviteExpired = errors.New("invite code expired")
	// ErrInviteUnreadable: the hall's side broke while reading the
	// attestation — a store that would not answer. The client gets
	// this fixed sentence and nothing else: "unknown" would be a
	// lie about a code the ledger may well hold, and the real
	// error carries paths this page's audience must not read. The
	// hall logs the truth. The mint doors hold the same line for
	// their own reads (the signup seam's ErrInviteBroken): the
	// posture is one, the sentence names the door it meets.
	ErrInviteUnreadable = errors.New(
		"the hall could not read this invitation — try again; if it " +
			"keeps failing, tell the guild's founder",
	)
)

// InviteView is the attestation the confirm page renders: the two
// signatures, the reason, the attested mailbox, the expiry. The
// JSON tags are the machine shape `guild join` reads (#157).
type InviteView struct {
	Invitee  string `json:"invitee"`
	Email    string `json:"email"`
	Sponsor  string `json:"sponsor"`
	Cosigner string `json:"cosigner,omitempty"`
	Reason   string `json:"reason"`
	Expires  string `json:"expires"` // the human-readable date the code dies
}

// InvitePageHandler serves GET /invite/{code}. Lookup nil means the
// route was never mounted (no ledger) — the guildhall mounts it
// only when it can resolve codes. A browser (Accept prefers
// text/html) gets the confirm page; every other client — `guild
// join` above all (#157) — gets the attestation as JSON, the same
// facts the page renders: who vouched, for whom, until when.
func (s *Surface) InvitePageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !onlyGet(w, req) {
			return
		}
		code := req.PathValue("code")
		// The mint's own shape check — one implementation, so the
		// page and the redeem cannot disagree about what a code is.
		if !invite.ValidCode(code) {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		if s.InviteLookup == nil {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		switch v, err := s.InviteLookup(req.Context(), code); {
		case err == nil:
			if wantsHTML(req) {
				d := inviteData{
					Base:     s.Prefix,
					Name:     s.Name,
					Sponsor:  v.Sponsor,
					Cosigner: v.Cosigner,
					Solo:     v.Cosigner == "" || v.Cosigner == v.Sponsor,
					Reason:   v.Reason,
					Email:    v.Email,
					Expires:  v.Expires,
					Code:     code,
				}
				// The signup link mounts only when the mint does — a
				// ledger without a key store resolves codes but mints
				// nothing, and the page must not point at a 404.
				if s.Signup != nil {
					d.SignupURL = s.signupAction(code)
				}
				invitePage.Execute(w, http.StatusOK, d)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
		case errors.Is(err, ErrInviteExpired):
			s.serveInviteRefusal(w, req, http.StatusGone, inviteExpiredText)
		case errors.Is(err, ErrInviteUnreadable):
			s.serveInviteRefusal(w, req, http.StatusInternalServerError,
				ErrInviteUnreadable.Error())
		default:
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
		}
	})
}

func (s *Surface) serveInviteRefusal(
	w http.ResponseWriter,
	_ *http.Request,
	status int,
	why string,
) {
	http.Error(w, why, status)
}

// The refusal texts: what happened and what works — a fresh invite
// from the sponsor, and the founder's ear for anything stranger.
const (
	inviteExpiredText = "this invitation expired — ask your sponsor " +
		"for a fresh one; the guild's ledger keeps the original " +
		"attestation"
	inviteUnknownText = "this invitation is unknown, was never minted, " +
		"or was already used — a code grants exactly once"
)

// inviteData is the confirm page's render: who invited, who
// vouched, why, for which mailbox, until when. Solo collapses the
// sponsor line when the founder cosigned their own invitation —
// one "invited by", no phantom voucher. SignupURL (when not empty)
// is the signup form's link — the mint must be mounted for the
// page to point there. The template's auto-escaping covers every
// user-derived field; no hand-rolled html.EscapeString remains.
type inviteData struct {
	Base, Name        string
	Sponsor, Cosigner string
	Solo              bool
	Reason, Email     string
	Expires, Code     string
	SignupURL         string
}
