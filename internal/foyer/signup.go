// The signup page (#120): the form beside the house rules — the
// journey's last founder-CLI step, closed. The invite code is the
// capability and this is where it redeems in a browser: the page
// shows the attestation the two signatures made and the mailbox the
// invitation was made for (read-only — the sponsor attested it),
// collects the display name and the agreement to the rules, and the
// mint answers with the member token, shown once. The terminal path
// (`guild join`, #157) drives the same mint through the JSON redeem
// route; the ledger's grant row and the keys file cannot tell them
// apart, which is the point.
//
// The mint itself is the guildhall's seam (Surface.Signup): the
// pages own the HTML, the hall owns the gate, the grant, and the
// key store.

package foyer

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// ErrInviteSpent is the once-gate's answer at write time: the code
// was beaten to the grant (or died between the check and the
// write). One sentence with the JSON redeem route's, because the
// two surfaces run one mint — a code grants exactly once.
var ErrInviteSpent = errors.New("invite code already used")

// ErrGuildFull is the member cap's answer (#280): the guild holds
// its size cap and the code cannot land until a slot opens. The
// refusal is the fact, not a fault — the code stays live for the
// next attempt, and the hall's own sentences (the rulebook's,
// carried by the API and the tab badge) name the number; the page's
// kind carries the same fact in the page's register, the way
// ErrInviteSpent does.
var ErrGuildFull = errors.New(
	"the guild is full — the hall holds its member cap; a slot must " +
		"open before this code can be redeemed",
)

// NameMismatch is the identity refusal: the form's display name is
// not the attested invitee, and the invitation mints exactly that
// person — the sponsor vouched for them, not for the person who
// typed the form. Attested is the name the invitation carries; the
// re-render and the plain refusal both say it.
type NameMismatch struct{ Attested string }

func (e *NameMismatch) Error() string {
	return "the name is not the attested invitee — the invitation " +
		"mints " + e.Attested + ", the person the sponsor vouched for"
}

// SignupGrant is the mint's answer: the member's display name and
// the one-time token. The token exists in this reply and in the page
// that renders it — nowhere else, and never again. The tags are
// the redemption route's reply shape: the two doors are
// indistinguishable on the wire, too.
type SignupGrant struct {
	Member string `json:"member"`
	Token  string `json:"token"`
}

// ErrInviteBroken is the mint's internal failure — a store that
// would not read or write. The client gets this fixed sentence and
// nothing else: the real error carries absolute paths, and the
// signup page's whole audience is unauthenticated. The hall logs
// the truth.
var ErrInviteBroken = errors.New(
	"the hall could not complete the signup — try again; if it keeps " +
		"failing, tell the guild's founder",
)

// SignupPageHandler serves GET /signup/{code} — the mail link's
// target. A live code renders the attestation, the house rules, and
// the form; an expired or spent code renders the honest refusal at
// the status the mint route would answer.
func (s *Surface) SignupPageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !onlyGet(w, req) {
			return
		}
		code := req.PathValue("code")
		if !inviteCodeShape(code) {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		if s.InviteLookup == nil {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		switch v, err := s.InviteLookup(code); {
		case err == nil:
			signupPage.Execute(w, http.StatusOK, signupData{
				Base:     s.Prefix,
				Name:     s.Name,
				Sponsor:  v.Sponsor,
				Cosigner: v.Cosigner,
				Solo:     v.Cosigner == "" || v.Cosigner == v.Sponsor,
				Reason:   v.Reason,
				Email:    v.Email,
				Expires:  v.Expires,
				Code:     code,
				Invitee:  v.Invitee,
				Action:   s.signupAction(code),
			})
		case errors.Is(err, ErrInviteExpired):
			s.serveInviteRefusal(w, req, http.StatusGone, inviteExpiredText)
		default:
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
		}
	})
}

// SignupHandler serves POST /signup/{code} — the form's target. A
// browser gets pages: the joined page with the token on it, or the
// form re-rendered with the complaint. Every other client gets the
// mint as JSON — the redemption route's reply shape — and the same
// refusals as plain text. The mailbox travels only on the
// invitation: the form carries the name and the agreement, and the
// posted email field (a readonly box) is ignored, the attested one
// is what the ledger binds.
func (s *Surface) SignupHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST to redeem an invite code",
				http.StatusMethodNotAllowed)
			return
		}
		code := req.PathValue("code")
		if !inviteCodeShape(code) {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		if s.Signup == nil {
			s.serveInviteRefusal(w, req, http.StatusNotFound, inviteUnknownText)
			return
		}
		name := strings.TrimSpace(req.PostFormValue("name"))
		agree := req.PostFormValue("agree") != ""
		html := wantsHTML(req)
		if name == "" {
			s.signupRefuse(w, req, http.StatusBadRequest, code, name,
				"type your display name — the invitation mints exactly "+
					"the person your sponsor attested")
			return
		}
		if !agree {
			s.signupRefuse(w, req, http.StatusBadRequest, code, name,
				"the signup is the agreement — tick the box, or ask the "+
					"guild for the rules on paper")
			return
		}
		grant, err := s.Signup(code, name)
		if err != nil {
			switch {
			case errors.Is(err, ErrInviteExpired):
				s.serveInviteRefusal(w, req, http.StatusGone, inviteExpiredText)
			case errors.Is(err, ErrInviteSpent):
				s.serveInviteRefusal(w, req, http.StatusConflict,
					"this invitation was already used or has just expired — "+
						"a code grants exactly once")
			case errors.Is(err, ErrGuildFull):
				s.serveInviteRefusal(w, req, http.StatusConflict,
					ErrGuildFull.Error())
			case errors.Is(err, ErrInviteUnknown):
				s.serveInviteRefusal(w, req, http.StatusNotFound,
					inviteUnknownText)
			default:
				var mm *NameMismatch
				if errors.As(err, &mm) {
					s.signupRefuse(w, req, http.StatusForbidden, code, name,
						mm.Error())
					return
				}
				// The store broke (the seam wraps it as ErrInviteBroken)
				// or something stranger: the fixed sentence, never the
				// error — its text carries paths this page's audience
				// must not read.
				s.serveInviteRefusal(w, req,
					http.StatusInternalServerError, ErrInviteBroken.Error())
			}
			return
		}
		if !html {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			enc := json.NewEncoder(w)
			enc.SetIndent("", "  ")
			_ = enc.Encode(grant)
			return
		}
		joinedPage.Execute(w, http.StatusOK, joinedData{
			Base: s.Prefix, Name: s.Name, Member: grant.Member,
			Token: grant.Token, Fetch: s.fetchLine(), Attach: s.attachLine(),
			Origin: s.cashInOrigin(),
		})
	})
}

// signupRefuse answers a form fault: the form re-rendered with the
// complaint and the name as typed (only the tick box to redo), or
// the bare sentence for every non-browser client. The attestation
// rides again when the lookup still answers — the code went live
// for this render and can die between the fault and the re-render,
// and then the form speaks without it.
func (s *Surface) signupRefuse(
	w http.ResponseWriter,
	req *http.Request,
	status int,
	code, typedName, note string,
) {
	if !wantsHTML(req) {
		http.Error(w, note, status)
		return
	}
	d := signupData{
		Base: s.Prefix, Name: s.Name, Code: code, Invitee: typedName,
		Action: s.signupAction(code), Note: note,
	}
	if s.InviteLookup != nil {
		if v, err := s.InviteLookup(code); err == nil {
			d.Sponsor, d.Cosigner = v.Sponsor, v.Cosigner
			d.Solo = v.Cosigner == "" || v.Cosigner == v.Sponsor
			d.Reason, d.Email, d.Expires = v.Reason, v.Email, v.Expires
		}
	}
	signupPage.Execute(w, status, d)
}

// signupAction builds the signup form's POST target — the mount
// prefix, then the route. Same derivation as approveAction's: the
// guildhall stamps the prefix, not the request path.
func (s *Surface) signupAction(code string) string {
	return s.Prefix + "/signup/" + url.PathEscape(code)
}

// fetchLine is the joined page's stamped download: the release
// fetch for a bare machine (#242 — guild.sh is retired; the binary
// the member runs is the installer). The member needs it to mint
// API keys, so it lives with the "use the guild" verbs, not only
// with the optional share. Empty when the hall advertises no usable
// origin or serves no release channel.
func (s *Surface) fetchLine() string {
	origin := s.stampedOrigin()
	if origin == originPlaceholder || !s.Releases {
		return ""
	}
	return "curl -fsSL " + origin +
		"/release/guild-$(uname -s | tr A-Z a-z)-$(uname -m | " +
		"sed 's/x86_64/amd64/;s/aarch64\\|arm64/arm64/').tar.gz | " +
		"tar -xz guild"
}

// attachLine is the joined page's stamped share command: the attach
// shape (#242), run from the binary fetchLine downloaded. The model
// facts are the member's own — the page names the flags, the member
// fills them from their engine; an id-only example would be a
// command attach refuses (#147's floor applies here too). No
// --hall: the member config saved at cash-in carries it, and the
// member token with it. Empty under the same conditions as
// fetchLine.
func (s *Surface) attachLine() string {
	origin := s.stampedOrigin()
	if origin == originPlaceholder || !s.Releases {
		return ""
	}
	return "./guild attach --engine-url http://127.0.0.1:8000 \\\n" +
		"  --model <model-id> --container <gguf|rad|safetensors> \\\n" +
		"  --path <weights-dir> --quant <quant> --context <tokens>"
}

// signupData is the signup page's render: the attestation (who
// invited, who vouched, why, for which mailbox, until when), the
// rules, and the form — the display name (prefilled with the
// attested invitee) and the agreement. Note (when not empty) is the
// re-render's complaint; a refusal re-render carries no
// attestation, only the code, the action, and the note.
type signupData struct {
	Base, Name        string
	Sponsor, Cosigner string
	Solo              bool
	Reason, Email     string
	Expires, Code     string
	Invitee           string
	Action, Note      string
}

// cashInOrigin is the hall's usable web origin, or empty when it
// stamps none (#330). The cash-in page's config block and the front
// door's /v1 pointer both use it, and each falls back when it is
// empty. Unlike fetchLine and attachLine, the release channel is no
// condition: the member verbs work against the hall whether or not
// it serves binaries.
func (s *Surface) cashInOrigin() string {
	origin := s.stampedOrigin()
	if origin == originPlaceholder {
		return ""
	}
	return origin
}

// joinedData is the outcome page: the account exists, the token is
// on it — shown once, then never again. Fetch is the stamped
// download and Attach the stamped share command, both empty when
// the hall serves no installer. Origin is the hall's URL for the
// one-file config the page hands over (#330), empty when the hall
// stamps no usable origin.
type joinedData struct {
	Base, Name, Member, Token string
	Fetch, Attach             string
	Origin                    string
}
