package main

// The board's browser half (#437): the login a browser hits when
// it holds no session, the cookie that carries the session after,
// and the board page the session reads. The charter's shape holds:
// the member token still drives every member act through the Bearer
// routes, and the session's scope is this one read — no other
// route looks at the cookie, and no state-changing verb answers
// it. The one exception is logout, the session's own end: it
// revokes the session the cookie names and nothing else.
//
// The flow: GET /leaderboard in a browser with no session renders
// the login page (internal/board). POST /login takes the member
// token once, checks it through the member-token store, and mints
// a session whose ID travels in an HttpOnly, Secure,
// SameSite=Strict cookie — the token itself never enters a cookie
// and is never logged. The session is the rolling thirty-day
// window internal/session holds; a member disable sweeps it with
// the other credentials.
//
// The refusal posture is the member API's own: a bad token at
// login, a stale cookie, and a browser-less nobody all get the
// same fixed sentence, no oracle. The Bearer path answers exactly
// as it did before this file — the CLI's JSON board is untouched.

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/mcdonc/inferguild/internal/board"
	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/identity"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/reliability"
	"github.com/mcdonc/inferguild/internal/session"
)

// boardCookieName is the session cookie's name. One cookie, one
// purpose: the board page's read.
const boardCookieName = "guild_session"

// boardSurface is the browser half's wiring: the member surface it
// gates through, the session store the login mints into, the
// ledger and node identity the board page reads, and the link
// base's host — the origin a form behind a reverse proxy claims.
type boardSurface struct {
	member   *memberSurface
	sessions session.Store
	led      *ledger.Store
	nodes    identity.Store
	name     string
	prefix   string
	baseHost string
}

// boardSurfaceOf builds the surface from the pieces runServer
// holds. Nil (no member tokens, or no ledger to mint into) mounts
// nothing: the CLI's gate keeps the board alone, the phase-0
// shape the lanes run on.
func boardSurfaceOf(
	s *memberSurface, led *ledger.Store, nodes identity.Store,
	name, base, prefix string,
) *boardSurface {
	if s == nil || led == nil {
		return nil
	}
	var baseHost string
	if u, err := url.Parse(base); err == nil {
		baseHost = strings.ToLower(u.Host)
	}
	return &boardSurface{
		member: s, sessions: credstore.NewSessions(led),
		led: led, nodes: nodes, name: name, prefix: prefix,
		baseHost: baseHost,
	}
}

// mountBoardRoutes mounts the board's browser half: the board
// route (which answers the Bearer CLI too), the login, and the
// logout. Root and mount prefix both, the foyer's rule — a
// prefix-keeping proxy needs no rewrite rule.
func mountBoardRoutes(mux *http.ServeMux, b *boardSurface) {
	if b == nil {
		return
	}
	mux.Handle("GET /leaderboard", b.boardHandler())
	mux.Handle("POST /login", b.loginHandler())
	mux.Handle("POST /logout", b.logoutHandler())
	if b.prefix == "" {
		return
	}
	mux.Handle("GET "+b.prefix+"/leaderboard", b.boardHandler())
	mux.Handle("POST "+b.prefix+"/login", b.loginHandler())
	mux.Handle("POST "+b.prefix+"/logout", b.logoutHandler())
}

// mountTheBoard mounts the board's routes: the browser half when
// the hall can mint sessions (#437), the CLI's gate shape
// otherwise — the dev loop's --auth=false, or a hall with no
// ledger.
func mountTheBoard(
	mux *http.ServeMux, s *memberSurface, led *ledger.Store,
	nodes identity.Store, name, base, prefix string,
) {
	if b := boardSurfaceOf(s, led, nodes, name, base, prefix); b != nil {
		mountBoardRoutes(mux, b)
		return
	}
	mountLeaderboardRoute(mux, led, s, nodes)
}

// boardHandler serves GET /leaderboard. A Bearer header answers
// the member gate and the JSON board, byte-for-byte the CLI's
// reply (#267) — the cookie never competes with the header. A
// session cookie answers the board page. Neither, and a browser,
// gets the login page. Neither, and no browser, gets the member
// API's fixed 401.
func (b *boardSurface) boardHandler() http.Handler {
	jsonBoard := leaderboardHandler(b.led, b.nodes)
	gate := memberGateOf(b.member)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if _, ok := membertoken.Bearer(req); ok {
			gate(jsonBoard).ServeHTTP(w, req)
			return
		}
		if id, ok := boardCookieValue(req); ok {
			if member, ok := b.sessions.Lookup(req.Context(), id); ok {
				// The window rolls on use: the store's row slid at
				// Lookup, and the cookie's Max-Age slides with it —
				// a daily reader is never asked to log in again.
				setBoardCookie(w, id, b.cookiePath())
				b.renderBoard(w, req, member)
				return
			}
			// The cookie names nothing the store holds — spent,
			// expired, or someone else's. Clear it with the page
			// the login answer carries.
			clearBoardCookie(w, b.cookiePath())
		}
		if wantsBoardHTML(req) {
			board.RenderLogin(w, http.StatusOK, board.LoginData{
				Base: b.prefix, Name: b.name,
			})
			return
		}
		b.member.unauthorized(w)
	})
}

// loginHandler serves POST /login: the one paste. A good token
// mints a session, sets the cookie, and redirects to the board. A
// bad token gets the fixed sentence — the same text, the same
// status, the same silence about why.
func (b *boardSurface) loginHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST to log in", http.StatusMethodNotAllowed)
			return
		}
		if !b.sameOriginForm(w, req) {
			return
		}
		// A token is ~70 bytes; a body past that is not a login.
		req.Body = http.MaxBytesReader(w, req.Body, 4<<10)
		tok := strings.TrimSpace(req.PostFormValue("token"))
		member, ok := b.member.memberTokens.Lookup(req.Context(), tok)
		if !ok {
			b.member.unauthorized(w)
			return
		}
		id, err := b.sessions.Mint(req.Context(), member)
		if err != nil {
			http.Error(w, "the login could not mint a session",
				http.StatusInternalServerError)
			return
		}
		setBoardCookie(w, id, b.cookiePath())
		http.Redirect(w, req, b.boardPath(), http.StatusSeeOther)
	})
}

// logoutHandler serves POST /logout: the session's own end. The
// cookie names the session, the revoke takes that session alone,
// and the cleared cookie redirects to the board — which shows the
// login page again. This is the one verb the cookie drives; no
// member act answers it.
func (b *boardSurface) logoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "POST to log out", http.StatusMethodNotAllowed)
			return
		}
		if !b.sameOriginForm(w, req) {
			return
		}
		if id, ok := boardCookieValue(req); ok {
			err := b.sessions.Revoke(req.Context(), id)
			if err != nil && !errors.Is(err, session.ErrUnknown) {
				http.Error(w, "the logout could not reach the session store",
					http.StatusInternalServerError)
				return
			}
		}
		clearBoardCookie(w, b.cookiePath())
		http.Redirect(w, req, b.boardPath(), http.StatusSeeOther)
	})
}

// renderBoard gathers the board's own reads — the same reads the
// JSON handler serves — and renders the page for member. The
// page is member facts, so it never lands in a cache: no-store,
// the logout's promise on a shared machine.
func (b *boardSurface) renderBoard(
	w http.ResponseWriter, req *http.Request, member string,
) {
	w.Header().Set("Cache-Control", "no-store")
	now := time.Now().UTC()
	rows, err := b.led.Leaderboard(req.Context(), ledger.LeaderboardWindow, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	rel, err := reliabilityByMember(req.Context(), b.led, b.nodes, now)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	shown, notShown := cutLeaderboard(rows)
	out := make([]board.Row, 0, len(shown))
	for i, r := range shown {
		row := board.Row{
			Rank: i + 1, Member: r.Member, Released: r.Released,
			Own: r.Member == member,
		}
		if rl, ok := rel[r.Member]; ok {
			row.Reliability = formatReliability(rl)
		}
		out = append(out, row)
	}
	board.RenderBoard(w, http.StatusOK, board.BoardData{
		Base: b.prefix, Name: b.name, Member: member,
		WindowDays:      int(ledger.LeaderboardWindow / (24 * time.Hour)),
		ReliabilityDays: int(reliability.Window / (24 * time.Hour)),
		Rows:            out, NotShown: notShown,
	})
}

// cookiePath is the cookie's Path attribute: the mount prefix
// when the pages ride one, the host root otherwise.
func (b *boardSurface) cookiePath() string {
	if b.prefix == "" {
		return "/"
	}
	return b.prefix
}

// boardPath is the board's own URL, prefix included.
func (b *boardSurface) boardPath() string {
	return b.prefix + "/leaderboard"
}

// sameOriginForm is the login and logout forms' CSRF guard. A
// browser always sends Origin on a cross-origin POST; when the
// header is present and its host is neither the host the request
// hit nor the link base's own host, the form is not this hall's
// page and the answer is a plain refusal. The base's host is the
// proxy shape: the hall sits behind a prefix-keeping proxy that
// rewrites Host, and the forms still came from the origin the
// hall itself advertises. No Origin header — curl, the CLI's
// tests — is not a browser form: allowed. Hosts compare folded —
// Origin is always lowercase, a proxy may not be.
func (b *boardSurface) sameOriginForm(
	w http.ResponseWriter, req *http.Request,
) bool {
	origin := req.Header.Get("Origin")
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil {
		http.Error(w, "that form did not come from this hall",
			http.StatusForbidden)
		return false
	}
	host := strings.ToLower(u.Host)
	if host != "" &&
		(host == strings.ToLower(req.Host) ||
			(b.baseHost != "" && host == b.baseHost)) {
		return true
	}
	http.Error(w, "that form did not come from this hall",
		http.StatusForbidden)
	return false
}

// wantsBoardHTML is the browser test: the Accept header names
// text/html. The CLI and curl say otherwise and keep the fixed
// 401.
func wantsBoardHTML(req *http.Request) bool {
	return strings.Contains(req.Header.Get("Accept"), "text/html")
}

// setBoardCookie sets the session cookie: HttpOnly (no script
// reads it), Secure (it never travels plain HTTP — the browser
// login needs the hall's HTTPS origin; loopback counts as secure
// to Chrome and Firefox, but not to Safari), SameSite=Strict (it
// never leaves the hall's own pages), and the session's
// thirty-day window as Max-Age.
func setBoardCookie(w http.ResponseWriter, id, path string) {
	http.SetCookie(w, &http.Cookie{
		Name: boardCookieName, Value: id, Path: path,
		MaxAge:   int(session.TTL / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// clearBoardCookie ends the cookie at the browser.
func clearBoardCookie(w http.ResponseWriter, path string) {
	http.SetCookie(w, &http.Cookie{
		Name: boardCookieName, Value: "", Path: path, MaxAge: -1,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

// boardCookieValue reads the session cookie off the request.
func boardCookieValue(req *http.Request) (string, bool) {
	c, err := req.Cookie(boardCookieName)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}
