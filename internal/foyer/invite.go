// The invite confirm page (#117): the click surface behind the
// mint's mail. The link-confirm page (#115) shows which machine
// asked to join; this one shows who answered for the person. The
// code is the capability — whoever holds the URL sees the
// attestation the two signatures made: invited by, vouched by, the
// sponsor's reason, the mailbox it was made for, the expiry. The
// signup form itself is #120's; until it lands this page is the
// invitee's landing place and the mail's signup URL's target.

package foyer

import (
	"errors"
	"html"
	"net/http"
	"strings"
)

// The lookup seam's answers, mapped to statuses the same way the
// link page maps the hub's: expired is 410, everything else that is
// not a live attestation is 404.
var (
	// ErrInviteUnknown: no live minted attestation carries this
	// code — unknown, never minted (a draft has no code), or
	// already spent. One answer for all three, no oracle.
	ErrInviteUnknown = errors.New("unknown invite code")
	// ErrInviteExpired: the code was real and its week ran out.
	ErrInviteExpired = errors.New("invite code expired")
)

// InviteView is the attestation the confirm page renders: the two
// signatures, the reason, the attested mailbox, the expiry.
type InviteView struct {
	Invitee  string
	Email    string
	Sponsor  string
	Cosigner string
	Reason   string
	Expires  string // the human-readable date the code dies
}

// InvitePageHandler serves GET /invite/{code}. Lookup nil means the
// route was never mounted (no ledger) — the guildhall mounts it
// only when it can resolve codes.
func (s *Surface) InvitePageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !onlyGet(w, req) {
			return
		}
		code := req.PathValue("code")
		if !inviteCodeShape(code) {
			s.serveRefusal(w, http.StatusNotFound, inviteUnknownText)
			return
		}
		if s.InviteLookup == nil {
			s.serveRefusal(w, http.StatusNotFound, inviteUnknownText)
			return
		}
		switch v, err := s.InviteLookup(code); {
		case err == nil:
			s.servePage(
				w, http.StatusOK, s.renderInvite(code, v),
			)
		case errors.Is(err, ErrInviteExpired):
			s.serveRefusal(w, http.StatusGone, inviteExpiredText)
		default:
			s.serveRefusal(w, http.StatusNotFound, inviteUnknownText)
		}
	})
}

// inviteCodeShape gates the path bytes before the lookup sees them:
// the minted shape is inv_ plus ten characters. A URL outside the
// shape was never minted, and the page refuses it without a store
// round-trip.
func inviteCodeShape(code string) bool {
	if len(code) != len("inv_")+10 || !strings.HasPrefix(code, "inv_") {
		return false
	}
	for _, c := range code[len("inv_"):] {
		switch {
		case c >= '2' && c <= '9', c >= 'A' && c <= 'Z':
		default:
			return false
		}
	}
	return true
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

// renderInvite draws the confirm page: who invited, who vouched,
// why, for which mailbox, until when. Every user-derived string is
// HTML-escaped; the page carries no form — the signup surface is
// #120's, and this page says so.
func (s *Surface) renderInvite(code string, v InviteView) string {
	var b strings.Builder
	b.WriteString(pageHead(s.Name, "your invitation"))
	b.WriteString("<h1>you are invited to ")
	b.WriteString(html.EscapeString(s.Name))
	b.WriteString("</h1>\n")
	if v.Cosigner == "" || v.Cosigner == v.Sponsor {
		b.WriteString("<p>invited by <strong>")
		b.WriteString(html.EscapeString(v.Sponsor))
		b.WriteString("</strong>, the guild's founder.</p>\n")
	} else {
		b.WriteString("<p>invited by <strong>")
		b.WriteString(html.EscapeString(v.Sponsor))
		b.WriteString("</strong>, vouched by <strong>")
		b.WriteString(html.EscapeString(v.Cosigner))
		b.WriteString("</strong>.</p>\n")
	}
	if v.Reason != "" {
		b.WriteString("<p>why: ")
		b.WriteString(html.EscapeString(v.Reason))
		b.WriteString("</p>\n")
	}
	b.WriteString("<p>this invitation was made for <code>")
	b.WriteString(html.EscapeString(v.Email))
	b.WriteString("</code>")
	if v.Expires != "" {
		b.WriteString(" and expires ")
		b.WriteString(html.EscapeString(v.Expires))
	}
	b.WriteString(".</p>\n")
	b.WriteString("<p>signing up opens here — keep this link and " +
		"your code <code>")
	b.WriteString(html.EscapeString(code))
	b.WriteString("</code> safe: whoever holds them becomes the " +
		"member.</p>\n")
	b.WriteString("</body>\n</html>\n")
	return b.String()
}
