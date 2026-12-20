// Package foyer is the guildhall's public front (issue #115): the
// two member-facing pages behind the link base, served without auth
// from state the process already holds. JOINING.md promises both —
// "you click it, you press yes, that's my machine" and the one-page
// house rules — and before #115 neither page existed: the site root
// and link.pending's URL were both 404s, so the member journey's
// click-flow died at the first click.
//
//   - GET /{$} is the front door: what the guild is, the house
//     rules, the pointers (join → the guild installer
//     one-liner stamped with the hall's own origin, curious → the
//     served model ids with the live pulse). Exact root only — wrong
//     API paths keep their own answers, and the mux's 404 for
//     everything else stays.
//   - GET /link/{code} is the confirm page for link.pending's URL:
//     the code is the capability, the same trust shape the POST has.
//     A live code renders the confirm form; an expired or spent one
//     renders the honest refusal at the status the approve route
//     would have answered.
//   - GET /signup/{code} and POST /signup/{code} are the signup
//     page (#120): the attestation and the house rules beside the
//     form, and the mint that answers it — the member key, shown
//     once. The invite code is the capability here too; the mint
//     itself is the guildhall's Signup seam.
//   - GET /invite/{code} is the attestation read (#117): the page
//     for a browser, the JSON `guild join` reads for everyone else.
//   - POST /link/{code}/approve is mounted through ApproveHandler,
//     which wraps the hub's route: a browser form POST (Accept
//     prefers text/html) gets the HTML outcome page; every other
//     client gets the hub's plain-text handler untouched, so the
//     CLI's answer is byte-identical to before.
//
// Pages are server-rendered HTML through internal/web's shared
// layout (issue #142): html/template files compiled into the
// binary, contextual auto-escaping for everything user-derived, no
// JavaScript, one embedded stylesheet at /style.css. Deployment
// shapes: the pages mount at the host root and, when the
// link base carries a reverse-proxy path prefix, under that prefix
// too — the guildhall derives the prefix from the same base
// link.pending carries, so the URL the daemon prints is the URL
// that renders.
package foyer

import (
	"embed"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/internal/web"
	"github.com/mcdonc/inferguild/protocol"
)

//go:embed pages
var pageFiles embed.FS

// The five pages, parsed once at boot. Each clones web's layout and
// defines only its title and content; a template that cannot parse
// panics here, at startup, where a broken page belongs.
var (
	frontPage   = web.MustPage(pageFiles, "pages/front.html")
	linkPage    = web.MustPage(pageFiles, "pages/link.html")
	grantedPage = web.MustPage(pageFiles, "pages/granted.html")
	refusedPage = web.MustPage(pageFiles, "pages/refused.html")
	invitePage  = web.MustPage(pageFiles, "pages/invite.html")
	signupPage  = web.MustPage(pageFiles, "pages/signup.html")
	joinedPage  = web.MustPage(pageFiles, "pages/joined.html")
)

// The layout reads Base off every page's data: the mount prefix
// this render arrived under ("" at the host root), so the
// stylesheet href lands inside whatever prefix served the page —
// a prefix-keeping proxy needs no rewrite rule for it either.

// Surface is the public front's dependencies, wired once at boot
// from the pieces runServer already holds. Catalog nil (no -catalog)
// leaves the pulse table out; Origin is the link base the hall
// advertises (the one-liner stamps it only when it passes
// release.SafeOrigin, the guard InstallerHandler applies to the
// script itself); Installer says whether the release channel is
// actually mounted, so the pointers never name a route this
// guildhall does not serve. The account page has no pointer: a
// Bearer gate is a machine shape, so until sign-in gives a browser
// a way in (#129), the front door keeps the account pointer to
// itself.
type Surface struct {
	Hub       *hub.Hub
	Catalog   *catalog.Service
	Origin    string
	Name      string
	Installer bool
	// Prefix is the mount prefix the guildhall derived from the
	// link base's path (mountFoyerSurface stamps it before
	// mounting): the pages carry it on the stylesheet href and the
	// form action, so a prefix-keeping proxy needs no rewrite rule
	// and a prefix that happens to contain "/link/" or "/invite/"
	// still yields the right paths. Empty (the zero value, and the
	// direct-construction tests) means the host-root shape.
	Prefix string
	// InviteLookup resolves a minted invite code to its
	// attestation (#117) — the confirm page's seam, the ledger's
	// word behind it. Nil means the route is not mounted: a
	// guildhall with no ledger mints no invitations and answers no
	// codes.
	InviteLookup func(code string) (InviteView, error)
	// Signup redeems one live invite code — the signup page's mint
	// seam (#120), the guildhall's word behind the form: the gate,
	// the grant, the key mint, all the redemption route's mechanics
	// with pages instead of JSON. Nil means the signup routes are
	// not mounted: a guildhall with no ledger or no key store mints
	// nothing.
	Signup func(code, name string) (SignupGrant, error)
}

// ModelPulse is one row of the front door's live table: the
// manifest id verbatim (the routing contract) plus the same two
// live facts /v1/models leaks after auth.
type ModelPulse struct {
	ID    string
	Nodes int
	Queue int
}

// FrontHandler serves GET /{$} — the front door. The mux pattern is
// exact-root, so only the bare path renders; every wrong API path
// keeps the answer it had.
func (s *Surface) FrontHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !onlyGet(w, req) {
			return
		}
		frontPage.Execute(w, http.StatusOK, frontData{
			Base:       s.Prefix,
			Name:       s.Name,
			Origin:     s.stampedOrigin(),
			Installer:  s.Installer,
			HasCatalog: s.Catalog != nil,
			Pulse:      s.pulse(),
		})
	})
}

// frontData is the front door's render: the guild's name and
// install pointers, and the live pulse (nil when nothing is
// served — the template answers with the honest sentence). The
// house rules section is the one-page promise JOINING step 2
// makes, and its invitation line is the norm the mechanism (#117)
// enforces. The account page is not among the pointers: until
// sign-in (#129) gives a browser a way past the Bearer gate, the
// pointer would promise a visit the page cannot honor.
type frontData struct {
	Base       string
	Name       string
	Origin     string
	Installer  bool
	HasCatalog bool
	Pulse      []ModelPulse
}

// LinkPageHandler serves GET /link/{code} — the click surface for
// link.pending's URL. The code is the whole credential: LinkCheck's
// word decides between the confirm form (a live code) and the
// honest refusal (expired, unknown, or already spent) at the same
// statuses the approve route answers.
func (s *Surface) LinkPageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !onlyGet(w, req) {
			return
		}
		code := req.PathValue("code")
		if !hub.ValidLinkCode(code) {
			// A code outside the minted shape was never minted. The
			// gate also keeps forged path bytes out of the form the
			// page would otherwise build around them.
			s.serveRefusal(w, req, http.StatusNotFound, unknownText)
			return
		}
		switch err := s.Hub.LinkCheck(code); {
		case err == nil:
			linkPage.Execute(w, http.StatusOK, linkData{
				Base:   s.Prefix,
				Name:   s.Name,
				Code:   code,
				Action: s.approveAction(code),
			})
		case errors.Is(err, hub.ErrLinkExpired):
			s.serveRefusal(w, req, http.StatusGone, expiredText)
		default:
			s.serveRefusal(w, req, http.StatusNotFound, unknownText)
		}
	})
}

// ApproveHandler mounts POST /link/{code}/approve with the HTML
// outcome half the click-flow needs. The hub's own handler stays
// the answer for every non-browser client (the CLI posts without an
// Accept header and reads its plain-text reply); a browser form
// POST gets the page: granted, or the honest refusal.
func (s *Surface) ApproveHandler() http.Handler {
	plain := s.Hub.LinkApproveHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !wantsHTML(req) {
			plain.ServeHTTP(w, req)
			return
		}
		code := req.PathValue("code")
		if !hub.ValidLinkCode(code) {
			s.serveRefusal(w, req, http.StatusNotFound, unknownText)
			return
		}
		member := req.PostFormValue("member")
		if member == "" {
			linkPage.Execute(w, http.StatusBadRequest, linkData{
				Base:   s.Prefix,
				Name:   s.Name,
				Code:   code,
				Action: s.approveAction(code),
				Note: "type your member name — the approval binds the " +
					"machine to it",
			})
			return
		}
		switch err := s.Hub.ApproveLink(code, member); {
		case err == nil:
			grantedPage.Execute(w, http.StatusOK, grantedData{
				Base:   s.Prefix,
				Name:   s.Name,
				Member: member,
			})
		case errors.Is(err, hub.ErrLinkExpired):
			s.serveRefusal(w, req, http.StatusGone, expiredText)
		case errors.Is(err, hub.ErrUnknownLink):
			s.serveRefusal(w, req, http.StatusNotFound, unknownText)
		default:
			http.Error(w, err.Error(),
				http.StatusInternalServerError)
		}
	})
}

// wantsHTML says whether the client asked for a page: browsers send
// an Accept header preferring text/html on form POSTs; the CLI and
// every script client send none (or */*), and keep the plain-text
// answer the route has always given.
func wantsHTML(req *http.Request) bool {
	return strings.Contains(req.Header.Get("Accept"), "text/html")
}

// onlyGet gates the public pages: GET renders, HEAD is the same
// answer with the body net/http discards, anything else is a 405
// with the right Allow.
func onlyGet(w http.ResponseWriter, req *http.Request) bool {
	switch req.Method {
	case http.MethodGet, http.MethodHead:
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	http.Error(w, "GET only", http.StatusMethodNotAllowed)
	return false
}

// pulse answers the front door's live table: one row per served
// model, the Book of Rates' ids in curation order, each with the
// nodes hot and their queue depth. Nothing per-member, no prices —
// the page is public, and the pulse is the guild advertising what
// it serves right now. No catalog: the table is absent, the same
// honest nothing /v1/models lists. The registry snapshot is read
// once for the whole table — an unauthenticated page must not
// deep-copy the registry once per model per request.
func (s *Surface) pulse() []ModelPulse {
	if s.Catalog == nil {
		return nil
	}
	nodes := s.Hub.Nodes()
	entries := s.Catalog.Entries()
	out := make([]ModelPulse, 0, len(entries))
	for _, e := range entries {
		nodesHot, queue := hot(nodes, s.Catalog, e.ID)
		out = append(out, ModelPulse{
			ID: e.ID, Nodes: nodesHot, Queue: queue,
		})
	}
	return out
}

// hot counts the nodes hot for one model over one registry
// snapshot — connected, active, and advertising it under a digest
// the Book of Rates attests. It is relay.hotNodes' twin by
// definition (the two displays must agree), kept local so the
// foyer holds no relay dependency. pulse guards the nil catalog,
// so this may assume one.
func hot(
	nodes []hub.Node,
	cat *catalog.Service,
	model string,
) (nodesHot, queue int) {
	for _, n := range nodes {
		if !n.Connected || n.State != protocol.NodeStateActive ||
			n.Capacity == nil {
			continue
		}
		for _, ms := range n.Capacity.Models {
			if ms.ID != model || !cat.Advertised(model, ms.Digest) {
				continue
			}
			nodesHot++
			queue += n.Capacity.Queue.Depth
			break // one hot slot per node is all the label needs
		}
	}
	return nodesHot, queue
}

// approveAction builds the confirm form's POST target: the mount
// prefix the surface was stamped with, then the approve route. The
// prefix comes from the guildhall's own derivation (mount prefix
// == page prefix), not from the request path — a link base whose
// path itself contains "/link/" must not confuse the two. ValidLinkCode
// gates the code before every caller, so it carries no slash and
// needs no escaping beyond the path-escape for safety.
func (s *Surface) approveAction(code string) string {
	return s.Prefix + "/link/" + url.PathEscape(code) + "/approve"
}

// stampedOrigin is the origin the one-liner may carry: the link
// base when it is a web URL that passes the same guard
// InstallerHandler applies to guild.sh, else a placeholder —
// shell-unsafe bytes and non-web schemes never reach a member's
// terminal or href from a guildhall page.
func (s *Surface) stampedOrigin() string {
	web := strings.HasPrefix(s.Origin, "http://") ||
		strings.HasPrefix(s.Origin, "https://")
	if web && release.SafeOrigin(s.Origin) {
		return s.Origin
	}
	return "<your-guildhall-url>"
}

// The refusal texts. They say what happened and what works: the
// daemon re-mints an expired code on its next poll and prints the
// fresh link, and a spent or unknown code is gone for good.
const (
	expiredText = "this link code expired — the daemon mints a " +
		"fresh one at its next poll; the new link is in the " +
		"installer's output"
	unknownText = "this link code is unknown or was already used — " +
		"a code grants exactly once; ask the daemon for a fresh link"
)

// The pages' render data. Every struct carries Base (the layout's
// stylesheet href) and Name (the guild's name, in the title).
type (
	// linkData is the confirm form: which machine asked, the member
	// name the approval binds, the one button. Note (when not
	// empty) is the re-render's complaint — the empty-member answer.
	linkData struct {
		Base, Name, Code, Action, Note string
	}
	// grantedData is the outcome page: the machine is on the guild,
	// bound to the member who pressed yes.
	grantedData struct {
		Base, Name, Member string
	}
	// refusedData is the honest-refusal page: what happened and
	// what works.
	refusedData struct {
		Base, Name, Why string
	}
)

// serveRefusal writes the honest-refusal page at the given status.
func (s *Surface) serveRefusal(
	w http.ResponseWriter,
	req *http.Request,
	status int,
	why string,
) {
	refusedPage.Execute(w, status, refusedData{
		Base: s.Prefix,
		Name: s.Name,
		Why:  why,
	})
}
