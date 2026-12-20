// Package foyer is the guildhall's public front (issue #115): the
// two member-facing pages behind the link base, served without auth
// from state the process already holds. JOINING.md promises both —
// "you click it, you press yes, that's my machine" and the one-page
// house rules — and before #115 neither page existed: the site root
// and link.pending's URL were both 404s, so the member journey's
// click-flow died at the first click.
//
//   - GET /{$} is the front door: what the guild is, the house
//     rules, the three pointers (key → /account, join → the beadle
//     one-liner stamped with the hall's own origin, curious → the
//     served model ids with the live pulse). Exact root only — wrong
//     API paths keep their own answers, and the mux's 404 for
//     everything else stays.
//   - GET /link/{code} is the confirm page for link.pending's URL:
//     the code is the capability, the same trust shape the POST has.
//     A live code renders the confirm form; an expired or spent one
//     renders the honest refusal at the status the approve route
//     would have answered.
//   - POST /link/{code}/approve is mounted through ApproveHandler,
//     which wraps the hub's route: a browser form POST (Accept
//     prefers text/html) gets the HTML outcome page; every other
//     client gets the hub's plain-text handler untouched, so the
//     CLI's answer is byte-identical to before.
//
// Pages are plain server-rendered HTML, the account surface's
// pattern (internal/account's PageHandler): strings.Builder,
// everything user-derived HTML-escaped, no JavaScript, no assets.
// Deployment shapes: the pages mount at the host root and, when the
// link base carries a reverse-proxy path prefix, under that prefix
// too — the guildhall derives the prefix from the same base
// link.pending carries, so the URL the beadle prints is the URL
// that renders.
package foyer

import (
	"errors"
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/protocol"
)

// Surface is the public front's dependencies, wired once at boot
// from the pieces runServer already holds. Catalog nil (no -catalog)
// leaves the pulse table out; Origin is the link base the hall
// advertises (the one-liner stamps it only when it passes
// release.SafeOrigin, the guard InstallerHandler applies to the
// script itself); Installer says whether the release channel is
// actually mounted, so the pointers never name a route this
// guildhall does not serve. The account page has no pointer: a
// Bearer gate is a machine shape, so until sign-in gives a browser
// a way in (#129), the front door keeps the key pointer to itself.
type Surface struct {
	Hub       *hub.Hub
	Catalog   *catalog.Service
	Origin    string
	Name      string
	Installer bool
	// InviteLookup resolves a minted invite code to its
	// attestation (#117) — the confirm page's seam, the ledger's
	// word behind it. Nil means the route is not mounted: a
	// guildhall with no ledger mints no invitations and answers no
	// codes.
	InviteLookup func(code string) (InviteView, error)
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
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(s.renderFront()))
	})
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
			s.serveRefusal(w, http.StatusNotFound, unknownText)
			return
		}
		switch err := s.Hub.LinkCheck(code); {
		case err == nil:
			s.servePage(
				w, http.StatusOK,
				s.renderLinkForm(code, linkAction(req.URL.Path, code), ""),
			)
		case errors.Is(err, hub.ErrLinkExpired):
			s.serveRefusal(w, http.StatusGone, expiredText)
		default:
			s.serveRefusal(w, http.StatusNotFound, unknownText)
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
			s.serveRefusal(w, http.StatusNotFound, unknownText)
			return
		}
		member := req.PostFormValue("member")
		if member == "" {
			s.servePage(w, http.StatusBadRequest, s.renderLinkForm(
				code,
				linkAction(req.URL.Path, code),
				"type your member name — the approval binds the "+
					"machine to it",
			))
			return
		}
		switch err := s.Hub.ApproveLink(code, member); {
		case err == nil:
			s.servePage(w, http.StatusOK, s.renderGranted(member))
		case errors.Is(err, hub.ErrLinkExpired):
			s.serveRefusal(w, http.StatusGone, expiredText)
		case errors.Is(err, hub.ErrUnknownLink):
			s.serveRefusal(w, http.StatusNotFound, unknownText)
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

// linkAction rebuilds the confirm form's POST target from the path
// the request actually arrived on: the page mounts at the host root
// and under a proxy prefix, and the action must carry whichever
// prefix this render used, or the browser's POST misses the
// guildhall through a prefix-keeping proxy. Both callers gate the
// code through hub.ValidLinkCode first, so code carries no slash
// and the LastIndex boundary is the minted code's own.
func linkAction(reqPath, code string) string {
	base := ""
	if i := strings.LastIndex(reqPath, "/link/"); i > 0 {
		base = reqPath[:i]
	}
	return base + "/link/" + url.PathEscape(code) + "/approve"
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

// stampedOrigin is the origin the one-liner may carry: the link
// base when it is a web URL that passes the same guard
// InstallerHandler applies to beadle.sh, else a placeholder —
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
// beadle re-mints an expired code on its next poll and prints the
// fresh link, and a spent or unknown code is gone for good.
const (
	expiredText = "this link code expired — the beadle mints a " +
		"fresh one at its next poll; the new link is in the " +
		"installer's output"
	unknownText = "this link code is unknown or was already used — " +
		"a code grants exactly once; ask the beadle for a fresh link"
)

// servePage writes one HTML page at the given status.
func (s *Surface) servePage(
	w http.ResponseWriter,
	status int,
	body string,
) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// serveRefusal writes the honest-refusal page.
func (s *Surface) serveRefusal(
	w http.ResponseWriter,
	status int,
	why string,
) {
	var b strings.Builder
	b.WriteString(pageHead(s.Name, "link refused"))
	b.WriteString("<h1>link refused</h1>\n<p>")
	b.WriteString(html.EscapeString(why))
	b.WriteString("</p>\n</body>\n</html>\n")
	s.servePage(w, status, b.String())
}

// pageHead is the pages' shared head: charset, title, no assets.
func pageHead(name, title string) string {
	var b strings.Builder
	b.WriteString("<!doctype html>\n<html>\n<head>\n")
	b.WriteString("<meta charset=\"utf-8\">\n<title>")
	b.WriteString(html.EscapeString(title))
	b.WriteString(" — ")
	b.WriteString(html.EscapeString(name))
	b.WriteString("</title>\n</head>\n<body>\n")
	return b.String()
}

// renderFront draws the front door: what the guild is, the house
// rules, the three pointers, the live pulse. Every name and id is
// HTML-escaped; the pointers degrade to honest text when this
// guildhall serves no account page or no installer.
func (s *Surface) renderFront() string {
	var b strings.Builder
	b.WriteString(pageHead(s.Name, "a friends' guild"))
	b.WriteString("<h1>")
	b.WriteString(html.EscapeString(s.Name))
	b.WriteString("</h1>\n<p>a friends' guild sharing GPU time over " +
		"their own hardware.</p>\n")
	s.renderRules(&b)
	s.renderPointers(&b)
	s.renderPulse(&b)
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// renderRules writes the one-page house rules JOINING step 2
// promises, in the short version its own text gives. The invitation
// line is the norm the mechanism (#117) enforces: the front door
// and the invitation flow say the same thing about bringing
// someone in.
func (s *Surface) renderRules(b *strings.Builder) {
	b.WriteString("<h2>house rules</h2>\n<ol>\n")
	b.WriteString("<li>be fair — take your turn, keep your tab " +
		"above its floor</li>\n")
	b.WriteString("<li>don't be a creep</li>\n")
	b.WriteString("<li>nobody here gets paid — helping earns " +
		"credit, asking spends it</li>\n")
	b.WriteString("<li>contribute hardware, not accounts — no " +
		"commercial API keys or subscriptions behind the guild's " +
		"models</li>\n")
	b.WriteString("<li>an invitation is two members' word — you " +
		"answer for who you bring</li>\n")
	b.WriteString("</ol>\n")
}

// renderPointers writes the "what do I do" pointers: the join
// line, the install one-liner, and the /v1 pointer. The account
// page is not among them: until sign-in (#129) gives a browser a
// way past the Bearer gate, the pointer would promise a visit the
// page cannot honor.
func (s *Surface) renderPointers(b *strings.Builder) {
	b.WriteString("<h2>what do I do</h2>\n<ul>\n")
	b.WriteString("<li>Membership is by invite — a member " +
		"invites, another vouches, and the founder can read " +
		"every invitation in the ledger. Ask someone in for " +
		"one.</li>\n")
	if s.Installer {
		b.WriteString("<li>Have a machine with a graphics card? " +
			"Run this on it:\n<pre>curl -fsSL " +
			html.EscapeString(s.stampedOrigin()) +
			"/beadle.sh | sh -s -- \\\n" +
			"  --engine-url http://127.0.0.1:8000 --model " +
			"qwen3-32b</pre>\nThe installer asks first, and your " +
			"engine stays yours.</li>\n")
	} else {
		b.WriteString("<li>Have a machine with a graphics card? " +
			"Ask the founder for the install command.</li>\n")
	}
	// The /v1 pointer. The catalog's presence decides whether the
	// sentence can promise a model list below — with no Book of
	// Rates the page has none to point at.
	if s.Catalog != nil {
		b.WriteString("<li>Point any OpenAI-compatible app at " +
			"this hall's <code>/v1</code> with your key, and pick a " +
			"model from the list below.</li>\n")
	} else {
		b.WriteString("<li>Point any OpenAI-compatible app at " +
			"this hall's <code>/v1</code> with your key.</li>\n")
	}
	b.WriteString("</ul>\n")
}

// renderPulse writes the live table: one row per served model with
// the same facts /v1/models leaks after auth. No catalog, no table
// — one honest sentence instead.
func (s *Surface) renderPulse(b *strings.Builder) {
	rows := s.pulse()
	if len(rows) == 0 {
		b.WriteString("<h2>what the guild serves</h2>\n<p>the " +
			"guild serves nothing right now.</p>\n")
		return
	}
	b.WriteString("<h2>what the guild serves right now</h2>\n" +
		"<table>\n")
	b.WriteString("<tr><th>model</th><th>nodes hot</th>" +
		"<th>queue</th></tr>\n")
	for _, r := range rows {
		b.WriteString("<tr><td>" + html.EscapeString(r.ID) +
			"</td><td>" + strconv.Itoa(r.Nodes) +
			"</td><td>" + strconv.Itoa(r.Queue) +
			"</td></tr>\n")
	}
	b.WriteString("</table>\n")
}

// renderLinkForm draws the confirm page: which machine asked, the
// member name the approval binds, the one button. note (when not
// empty) is the re-render's complaint — the empty-member answer.
func (s *Surface) renderLinkForm(code, action, note string) string {
	var b strings.Builder
	b.WriteString(pageHead(s.Name, "link a machine"))
	b.WriteString("<h1>link a machine to ")
	b.WriteString(html.EscapeString(s.Name))
	b.WriteString("</h1>\n<p>a machine (a beadle) asked to join " +
		"the guild as code <code>")
	b.WriteString(html.EscapeString(code))
	b.WriteString("</code>.</p>\n")
	if note != "" {
		b.WriteString("<p><strong>")
		b.WriteString(html.EscapeString(note))
		b.WriteString("</strong></p>\n")
	}
	b.WriteString("<form method=\"post\" action=\"")
	b.WriteString(html.EscapeString(action))
	b.WriteString("\">\n")
	b.WriteString("<label>your member name <input name=\"member\" " +
		"required></label>\n")
	b.WriteString("<button type=\"submit\">yes, that's my " +
		"machine</button>\n</form>\n")
	b.WriteString("</body>\n</html>\n")
	return b.String()
}

// renderGranted draws the outcome page: the machine is on the
// guild, bound to the member who pressed yes. The beadle's next
// poll picks the grant up within seconds.
func (s *Surface) renderGranted(member string) string {
	var b strings.Builder
	b.WriteString(pageHead(s.Name, "machine linked"))
	b.WriteString("<h1>this machine is on the guild</h1>\n")
	b.WriteString("<p>bound to <strong>")
	b.WriteString(html.EscapeString(member))
	b.WriteString("</strong>. The beadle connects within seconds — " +
		"its machines then show on your account page.</p>\n")
	b.WriteString("</body>\n</html>\n")
	return b.String()
}
