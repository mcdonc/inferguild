// Package foyer is the guildhall's public front (issue #115): the
// pages served without auth from state the process already holds.
// JOINING.md promises the one-page house rules, and before #115 the
// site root was a 404, so the member journey's first click died
// there. The link-confirm half of the original front (#116) is
// retired (#158): the journey is typed, not clicked — a member
// approves a machine from the CLI, under their key, and no member
// surface keeps a browser form.
//
//   - GET /{$} is the front door: what the guild is, the house
//     rules, the pointers (join → the guild installer
//     one-liner stamped with the hall's own origin, curious → the
//     served model ids with the live pulse). Exact root only — wrong
//     API paths keep their own answers, and the mux's 404 for
//     everything else stays.
//   - GET /signup/{code} and POST /signup/{code} are the signup
//     page (#120): the attestation and the house rules beside the
//     form, and the mint that answers it — the member token, shown
//     once. The invite code is the capability here too; the mint
//     itself is the guildhall's Signup seam.
//   - GET /invite/{code} is the attestation read (#117): the page
//     for a browser, the JSON `guild join` reads for everyone else.
//
// Pages are server-rendered HTML through internal/web's shared
// layout (issue #142): html/template files compiled into the
// binary, contextual auto-escaping for everything user-derived, no
// JavaScript, one embedded stylesheet at /style.css. Deployment
// shapes: the pages mount at the host root and, when the
// link base carries a reverse-proxy path prefix, under that prefix
// too — the guildhall derives the prefix from the same base, so a
// prefix-keeping proxy needs no rewrite rules.
package foyer

import (
	"embed"
	"net/http"
	"regexp"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/web"
	"github.com/mcdonc/inferguild/protocol"
)

//go:embed pages
var pageFiles embed.FS

// The four pages, parsed once at boot. Each clones web's layout and
// defines only its title and content; a template that cannot parse
// panics here, at startup, where a broken page belongs.
var (
	frontPage  = web.MustPage(pageFiles, "pages/front.html")
	invitePage = web.MustPage(pageFiles, "pages/invite.html")
	signupPage = web.MustPage(pageFiles, "pages/signup.html")
	joinedPage = web.MustPage(pageFiles, "pages/joined.html")
)

// The layout reads Base off every page's data: the mount prefix
// this render arrived under ("" at the host root), so the
// stylesheet href lands inside whatever prefix served the page —
// a prefix-keeping proxy needs no rewrite rule for it either.

// Surface is the public front's dependencies, wired once at boot
// from the pieces runServer already holds. Catalog nil (no --catalog)
// leaves the pulse table out; Origin is the link base the hall
// advertises. Member surfaces carry no installer pointer (#242
// retired guild.sh): the member acts from the CLI under their
// key, and the front door's copy names the hall's base alone.
type Surface struct {
	Hub     *hub.Hub
	Catalog *catalog.Service
	Origin  string
	Name    string
	// Releases says whether the release channel is mounted — the
	// one-liner fetches /release/<file>, and the pages must not
	// print a route this guildhall does not serve.
	Releases bool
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
		origin := s.stampedOrigin()
		frontPage.Execute(w, http.StatusOK, frontData{
			Base:       s.Prefix,
			Name:       s.Name,
			Origin:     origin,
			HasOrigin:  origin != originPlaceholder && s.Releases,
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
// enforces. No member surface is among the pointers: a member acts
// from the CLI under their key (#158).
type frontData struct {
	Base       string
	Name       string
	Origin     string
	HasOrigin  bool
	HasCatalog bool
	Pulse      []ModelPulse
}

// wantsHTML says whether the client asked for a page: browsers send
// an Accept header preferring text/html; the CLI and every script
// client send none (or */*), and get the JSON or plain-text answer.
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

// pulse answers the front door's live table: one row per catalog
// entry, the Book of Rates' ids in curation order, each with the
// nodes hot and their queue depth. Nothing per-member, no prices —
// the page is public, and the pulse is the front door's brochure of
// the whole Book of Rates. It is deliberately not /v1/models' shape
// (#179): the API lists the served set, the front door shows every
// blessed entry, unserved ones included, because a member choosing
// what to serve must see the menu. No catalog: the table is absent.
// The registry snapshot is read once for the whole table — an
// unauthenticated page must not deep-copy the registry once per
// model per request.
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
// the Book of Rates attests when the slot's rung claims hashed
// bytes. It is relay.hotNodes' twin by definition: the per-model
// counts the two surfaces show agree. The sets they list do not
// (#179): the front door lists every catalog entry, /v1/models
// only the served ones. pulse guards the nil catalog, so this may
// assume one.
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
			if ms.ID != model {
				continue
			}
			if ms.EffectiveAssurance() == protocol.AssuranceHashVerified &&
				!cat.Advertised(model, ms.Digest) {
				continue
			}
			nodesHot++
			queue += n.Capacity.Queue.Depth
			break // one hot slot per node is all the label needs
		}
	}
	return nodesHot, queue
}

// originPlaceholder is the stand-in stampedOrigin answers with when
// the hall's origin is not a usable web URL; the pages gate on it.
const originPlaceholder = "<your-guildhall-url>"

// stampedOrigin is the origin the pages may carry: the link base
// when it is a plain web URL, else a placeholder — shell-unsafe
// bytes and non-web schemes never reach a member's terminal or
// href from a guildhall page.
func (s *Surface) stampedOrigin() string {
	web := strings.HasPrefix(s.Origin, "http://") ||
		strings.HasPrefix(s.Origin, "https://")
	if web && safeOrigin(s.Origin) {
		return s.Origin
	}
	return originPlaceholder
}

// safeOrigin is the web-URL guard the front pages' stamps share: a
// URL-shaped string with no shell metacharacters. It was the
// guild.sh stamp guard's own rule (release.SafeOrigin) while that
// route lived; the pages keep the guard for the origins they print.
var safeOrigin = regexp.MustCompile(`^[A-Za-z0-9.:/_+-]+$`).MatchString
