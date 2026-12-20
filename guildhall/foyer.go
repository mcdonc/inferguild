package main

// The guildhall's public-front wiring (issue #115): which routes the
// foyer mounts, where the proxy prefix comes from, and the boot
// line's word for it. The pages themselves live in internal/foyer;
// this file is the seam between the flags and them.

import (
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"

	"github.com/mcdonc/inferguild/internal/catalog"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/hub"
	"github.com/mcdonc/inferguild/internal/release"
	"github.com/mcdonc/inferguild/internal/web"
)

// foyerSurfaceOf builds the public front's dependencies (#115)
// from the boot state: the hub (links and the live pulse), the
// catalog (the served ids), the link base (the stamped origin),
// and the boolean saying whether the release channel is mounted —
// the front door must not point at a page that answers 404.
func foyerSurfaceOf(
	h *hub.Hub,
	cat *catalog.Service,
	base, name string,
	rel *release.Channel,
	inviteLookup func(string) (foyer.InviteView, error),
	signup func(string, string) (foyer.SignupGrant, error),
) *foyer.Surface {
	return &foyer.Surface{
		Hub:          h,
		Catalog:      cat,
		Origin:       base,
		Name:         name,
		Installer:    rel != nil,
		InviteLookup: inviteLookup,
		Signup:       signup,
	}
}

// mountFoyerSurface registers #115's public routes on the guildhall's
// mux: the front door at GET /{$} (exact root only — wrong API paths
// keep their own answers), the link-confirm page at GET
// /link/{code}, and the approve POST wrapped so a browser gets the
// HTML outcome while every other client keeps the hub's plain-text
// answer. When the link base carries a reverse-proxy path prefix,
// the same three routes mount under it too: the URL link.pending
// prints is then the URL that renders, through the proxy unchanged.
func mountFoyerSurface(
	mux *http.ServeMux,
	f *foyer.Surface,
	prefix string,
) {
	// The pages carry the mount prefix on the stylesheet href and
	// the form action (#142) — the guildhall's own derivation, not
	// a sniff of the request path, so a link base whose path
	// contains "/link/" or "/invite/" still yields right paths.
	f.Prefix = prefix
	// One mount per surface: the stamp above retargets every page's
	// href and action, so mounting the same surface twice under two
	// prefixes would leave the first mount pointing at the last.
	mux.Handle("GET /{$}", f.FrontHandler())
	mux.Handle("GET /link/{code}", f.LinkPageHandler())
	mux.Handle("POST /link/{code}/approve", f.ApproveHandler())
	// The signup page (#120): the form beside the rules, and the
	// mint behind it. Mounted when the hall can mint (the Signup
	// seam is set — ledger and key store both open); the mail links
	// here, so the page follows the same root-and-prefix rule as the
	// link page.
	if f.Signup != nil {
		mux.Handle("GET /signup/{code}", f.SignupPageHandler())
		mux.Handle("POST /signup/{code}", f.SignupHandler())
	}
	// The pages' one stylesheet (#142): compiled in, served at the
	// root and under the prefix like the pages themselves, so the
	// layout's href works through a prefix-keeping proxy unchanged.
	mux.Handle("GET /style.css", web.StylesheetHandler())
	// The invite confirm page (#117) mounts when the hall can
	// resolve codes — the ledger is open. The mint's mail links
	// here, so the page follows the same root-and-prefix rule as
	// the link page.
	if f.InviteLookup != nil {
		mux.Handle("GET /invite/{code}", f.InvitePageHandler())
	}
	if prefix == "" {
		return
	}
	mux.Handle("GET "+prefix+"/{$}", f.FrontHandler())
	mux.Handle("GET "+prefix+"/link/{code}", f.LinkPageHandler())
	mux.Handle("POST "+prefix+"/link/{code}/approve",
		f.ApproveHandler())
	if f.Signup != nil {
		mux.Handle("GET "+prefix+"/signup/{code}", f.SignupPageHandler())
		mux.Handle("POST "+prefix+"/signup/{code}", f.SignupHandler())
	}
	mux.Handle("GET "+prefix+"/style.css", web.StylesheetHandler())
	if f.InviteLookup != nil {
		mux.Handle("GET "+prefix+"/invite/{code}",
			f.InvitePageHandler())
	}
}

// mountPrefixShape is what may be built into a ServeMux pattern:
// a plain literal path. ServeMux parses the patterns it is given,
// and a brace in a pattern panics the boot; anything outside this
// set mounts nothing and says so.
var mountPrefixShape = regexp.MustCompile(`^[A-Za-z0-9._~/-]+$`)

// linkMountPrefix derives the reverse-proxy path prefix the public
// pages mount under from the link base's own path: -link-base
// https://host/guildhall mounts them at /guildhall/… as well, so a
// prefix-keeping proxy needs no rewrite rules. A base that is not
// a URL, or whose path is not a plain path, mounts nothing and
// says so — ServeMux would panic on a brace, and a mis-derived
// prefix would strand the pages behind routes that do not exist.
// Dot segments never survive as dots: Clean resolves them (and
// ServeMux cleans a raw request path the same way, so a proxy
// forwarding one literally still lands on the page).
func linkMountPrefix(base string, log *slog.Logger) string {
	u, err := url.Parse(base)
	if err != nil {
		log.Warn("guildhall: the link base is not a URL — the "+
			"public pages mount at the host root only",
			"base", base)
		return ""
	}
	prefix := path.Clean("/" + u.Path)
	if prefix == "/" {
		return ""
	}
	if !mountPrefixShape.MatchString(prefix) {
		log.Warn("guildhall: the link base's path is not a plain "+
			"path — the public pages mount at the host root only",
			"base", base)
		return ""
	}
	return prefix
}

// foyerNote is the boot line's public-front segment (#115): the
// two pages and their mount shape. A prefix (the link base carried
// a reverse-proxy path) is named with its forwarding requirement:
// the hall's own routes stay mounted at the root, so a
// prefix-keeping proxy must forward them too. The list is built
// from what is actually mounted — no key store, no account route;
// no release dir, no installer paths.
func foyerNote(prefix string, keys, rel, invites bool) string {
	// The invite and signup pages mount at the root and under the
	// prefix, the same two ways the link page does — the note says
	// whichever shape the boots route actually serves. The signup
	// page (#120) mounts with the mint: a hall that resolves codes
	// but mints nothing renders the confirm page alone.
	pages := ""
	if invites {
		pages = ", invite confirm at GET " + prefix + "/invite/<code>"
		if keys {
			pages += ", signup at GET and POST " + prefix +
				"/signup/<code>"
		}
	}
	if prefix == "" {
		return "; front door at GET / and link confirm at GET " +
			"/link/<code>" + pages + " (public)"
	}
	forward := "/node, /v1, /style.css"
	if keys {
		forward += ", /account"
	}
	if rel {
		forward += ", /guild.sh, /release"
	}
	return "; front door at GET " + prefix + "/ and link confirm at " +
		"GET " + prefix + "/link/<code>" + pages +
		" (public, root too; the proxy must also forward " + forward + ")"
}
