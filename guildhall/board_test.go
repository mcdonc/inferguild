package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/session"
)

// boardHall is the browser half's harness: a seeded ledger, the
// member surface, the board routes, and the member routes beside
// them — the routes the cookie must not open.
func boardHall(t *testing.T) (
	*httptest.Server,
	*ledger.Store,
	membertoken.Store,
	*credstore.Sessions,
) {
	ctx := context.Background()
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil, 0, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountMemberRoutes(mux, msurf)
	sessions := credstore.NewSessions(led)
	mountBoardRoutes(mux, boardSurfaceOf(
		msurf, led, credstore.NewNodeTokens(led), "testguild", "", ""))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, memberTokens, sessions
}

// browserDo is the browser's request shape: an Accept that names
// text/html, a cookie when one is held, and no redirect following
// (the login and logout answers are the 303s themselves).
func browserDo(
	t *testing.T, srv *httptest.Server, method, path, cookie, body string,
) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	if cookie != "" {
		req.AddCookie(&http.Cookie{Name: boardCookieName, Value: cookie})
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method == http.MethodPost && req.Header.Get("Origin") == "" {
		req.Header.Set("Origin", srv.URL)
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(b)
}

func boardCookieOf(t *testing.T, resp *http.Response) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == boardCookieName {
			return c
		}
	}
	return nil
}

func loginForm(token string) string {
	return "token=" + url.QueryEscape(token)
}

// TestBoardBrowserWithoutSessionGetsLoginPage is acceptance 1: a
// browser, no session, the login page — not a bare 401.
func TestBoardBrowserWithoutSessionGetsLoginPage(t *testing.T) {
	srv, _, _, _ := boardHall(t)
	resp, body := browserDo(t, srv, http.MethodGet, "/leaderboard", "", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("browser GET /leaderboard = %d %s, want 200", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("login page content type = %q, want text/html", ct)
	}
	for _, want := range []string{
		"log in to testguild",
		`action="/login"`,
		`type="password" name="token"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("login page lacks %q", want)
		}
	}
}

// TestBoardNonBrowserGetsFixed401: no cookie, no browser Accept —
// the member API's own sentence, not a page.
func TestBoardNonBrowserGetsFixed401(t *testing.T) {
	srv, _, _, _ := boardHall(t)
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/leaderboard", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("plain GET /leaderboard = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(string(b), "invalid or missing member token") {
		t.Errorf("plain GET body = %q, want the fixed sentence", string(b))
	}
}

// TestLoginGoodTokenMintsSessionCookie is acceptance 2: the good
// paste redirects to the board and sets the flagged cookie. The
// member token is in neither the cookie nor the reply.
func TestLoginGoodTokenMintsSessionCookie(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	resp, body := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm(alice))
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /login = %d %s, want 303", resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/leaderboard" {
		t.Errorf("login redirect = %q, want /leaderboard", loc)
	}
	c := boardCookieOf(t, resp)
	if c == nil || c.Value == "" {
		t.Fatalf("login set no session cookie: %v", resp.Header)
	}
	if c.Value == alice || strings.Contains(c.Value, alice) {
		t.Fatalf("the cookie carries the member token: %q", c.Value)
	}
	if strings.Contains(body, alice) {
		t.Errorf("the reply body carries the member token: %q", body)
	}
	if !strings.HasPrefix(c.Value, session.Prefix) {
		t.Errorf("session id %q lacks the %s prefix", c.Value, session.Prefix)
	}
	if !c.HttpOnly {
		t.Error("the session cookie is not HttpOnly")
	}
	if !c.Secure {
		t.Error("the session cookie is not Secure")
	}
	if c.SameSite != http.SameSiteStrictMode {
		t.Errorf("the session cookie SameSite = %v, want Strict", c.SameSite)
	}
	if c.Path != "/" {
		t.Errorf("the session cookie Path = %q, want /", c.Path)
	}
	if want := int(session.TTL / time.Second); c.MaxAge != want {
		t.Errorf("the session cookie Max-Age = %d, want %d", c.MaxAge, want)
	}
}

// TestLoginBadTokenFixed401 is acceptance 3: the bad paste, the
// same fixed sentence, no cookie, no oracle.
func TestLoginBadTokenFixed401(t *testing.T) {
	srv, _, _, _ := boardHall(t)
	resp, body := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm("mt_nope"))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /login with a bad token = %d %s, want 401",
			resp.StatusCode, body)
	}
	if !strings.Contains(body, "invalid or missing member token") {
		t.Errorf("bad-token body = %q, want the fixed sentence", body)
	}
	if boardCookieOf(t, resp) != nil {
		t.Error("a refused login set a cookie")
	}
}

// TestLoginCrossOriginFormRefused: a form posted from another site
// does not log a member in.
func TestLoginCrossOriginFormRefused(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/login", strings.NewReader(loginForm(alice)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST /login = %d, want 403", resp.StatusCode)
	}
	if boardCookieOf(t, resp) != nil {
		t.Error("a cross-origin login set a cookie")
	}
}

// TestCookieReadsBoardPage is acceptance 4: the cookie reads the
// board page, the reader's own row marked.
func TestCookieReadsBoardPage(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	resp, _ := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm(alice))
	c := boardCookieOf(t, resp)
	if c == nil {
		t.Fatal("no session cookie to read the board with")
	}
	resp, body := browserDo(t, srv, http.MethodGet,
		"/leaderboard", c.Value, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cookie GET /leaderboard = %d %s, want 200",
			resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("board page content type = %q, want text/html", ct)
	}
	for _, want := range []string{
		"the board",
		"<strong>alice</strong>",
		"<td>40</td>",
		"Reading as <strong>alice</strong>",
		"log out",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("board page lacks %q", want)
		}
	}
}

// TestCookieSlidesOnUse: the window rolls on use — the board
// render re-sets the cookie's Max-Age, the store's row slide and
// the browser's cookie agreeing. A daily reader is never asked to
// log in again.
func TestCookieSlidesOnUse(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	resp, _ := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm(alice))
	c := boardCookieOf(t, resp)
	if c == nil {
		t.Fatal("no session cookie to read the board with")
	}
	resp, _ = browserDo(t, srv, http.MethodGet,
		"/leaderboard", c.Value, "")
	slid := boardCookieOf(t, resp)
	if slid == nil || slid.Value != c.Value {
		t.Fatalf("the board render did not re-set the cookie: %+v", slid)
	}
	if want := int(session.TTL / time.Second); slid.MaxAge != want {
		t.Errorf("the slid cookie Max-Age = %d, want %d", slid.MaxAge, want)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("board page Cache-Control = %q, want no-store", cc)
	}
}

// TestLoginFormOriginThroughProxy: behind a prefix-keeping proxy
// that rewrites Host, the form's Origin still names the hall the
// link base advertises — the login answers.
func TestLoginFormOriginThroughProxy(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	msurf := memberWiringOf(memberTokens, credstore.NewAPIKeys(led), led,
		"", -100, nil, 0, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountBoardRoutes(mux, boardSurfaceOf(msurf, led,
		credstore.NewNodeTokens(led), "testguild",
		"https://guild.example.com", ""))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	alice := mustMemberToken(t, memberTokens, "alice")
	req, err := http.NewRequest(http.MethodPost,
		srv.URL+"/login", strings.NewReader(loginForm(alice)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// The proxy shape: Origin names the public host the link base
	// advertises; req.Host is the upstream the proxy dialed.
	req.Header.Set("Origin", "https://guild.example.com")
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("proxied-origin POST /login = %d, want 303",
			resp.StatusCode)
	}
	if boardCookieOf(t, resp) == nil {
		t.Error("the proxied-origin login set no cookie")
	}
}

// TestBearerStillAnswersJSON is acceptance 6: the Bearer header
// answers the member gate and the JSON board, even when the same
// request could take HTML.
func TestBearerStillAnswersJSON(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	ada := mustMemberToken(t, memberTokens, "ada")
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/leaderboard", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+ada)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Bearer GET /leaderboard = %d %s, want 200",
			resp.StatusCode, string(b))
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Fatalf("Bearer content type = %q, want application/json", ct)
	}
	var got struct {
		Ranked []struct {
			Member   string `json:"member"`
			Released int64  `json:"released"`
		} `json:"ranked"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("decode Bearer board: %v — %q", err, string(b))
	}
	if len(got.Ranked) != 5 || got.Ranked[0].Member != "alice" ||
		got.Ranked[0].Released != 40 {
		t.Fatalf("Bearer board = %+v, want five rows, alice 40 first", got.Ranked)
	}
}

// TestStaleCookieClearsToLoginPage: a cookie the store does not
// know clears with the login page.
func TestStaleCookieClearsToLoginPage(t *testing.T) {
	srv, _, _, _ := boardHall(t)
	resp, body := browserDo(t, srv, http.MethodGet,
		"/leaderboard", "gs_deadbeef", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stale-cookie GET /leaderboard = %d %s, want 200",
			resp.StatusCode, body)
	}
	if !strings.Contains(body, "log in to testguild") {
		t.Errorf("stale-cookie page = %q, want the login page", body)
	}
	c := boardCookieOf(t, resp)
	if c == nil || c.MaxAge >= 0 {
		t.Fatalf("the stale cookie was not cleared: %+v", c)
	}
}

// TestExpiredSessionShowsLoginPage is acceptance 5: an expired
// session is the login page again. The row's expiry is aged by
// hand here; the store's own window is thirty days.
func TestExpiredSessionShowsLoginPage(t *testing.T) {
	srv, led, _, _ := boardHall(t)
	ctx := context.Background()
	id, err := credstore.NewSessions(led).Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("mint session: %v", err)
	}
	if _, err := led.DB().Exec(
		"UPDATE sessions SET expires = ? WHERE id_hash = ?",
		"2000-01-01T00:00:00.000000000Z", session.Fingerprint(id),
	); err != nil {
		t.Fatalf("age the session row: %v", err)
	}
	resp, body := browserDo(t, srv, http.MethodGet, "/leaderboard", id, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expired-session GET /leaderboard = %d %s, want 200",
			resp.StatusCode, body)
	}
	if !strings.Contains(body, "log in to testguild") {
		t.Errorf("expired-session page = %q, want the login page", body)
	}
}

// TestLogoutRevokesSession: the logout ends the session, the
// cookie with it, and the board answers the login page after.
func TestLogoutRevokesSession(t *testing.T) {
	srv, _, memberTokens, sessions := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	resp, _ := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm(alice))
	c := boardCookieOf(t, resp)
	if c == nil {
		t.Fatal("no session cookie to log out with")
	}
	resp, _ = browserDo(t, srv, http.MethodPost,
		"/logout", c.Value, "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("POST /logout = %d, want 303", resp.StatusCode)
	}
	if _, ok := sessions.Lookup(context.Background(), c.Value); ok {
		t.Error("the logout left the session alive")
	}
	clear := boardCookieOf(t, resp)
	if clear == nil || clear.MaxAge >= 0 {
		t.Fatalf("the logout did not clear the cookie: %+v", clear)
	}
	_, body := browserDo(t, srv, http.MethodGet, "/leaderboard", c.Value, "")
	if !strings.Contains(body, "log in to testguild") {
		t.Errorf("board after logout = %q, want the login page", body)
	}
	// A logout with no cookie is not an error: the board shows the
	// login page either way.
	resp, _ = browserDo(t, srv, http.MethodPost, "/logout", "", "")
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("cookie-less POST /logout = %d %s, want 303",
			resp.StatusCode, body)
	}
}

// TestNoOtherRouteAcceptsTheCookie is acceptance 7: the cookie
// opens the board page and nothing else. The member API's routes
// keep their Bearer gate.
func TestNoOtherRouteAcceptsTheCookie(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	resp, _ := browserDo(t, srv, http.MethodPost,
		"/login", "", loginForm(alice))
	c := boardCookieOf(t, resp)
	if c == nil {
		t.Fatal("no session cookie to probe the member API with")
	}
	for _, probe := range []struct{ method, path, body string }{
		{http.MethodGet, "/account/tab", ""},
		{http.MethodPost, "/tokens", `{"label":"probe"}`},
		{http.MethodGet, "/nodes", ""},
	} {
		resp, body := browserDo(t, srv, probe.method, probe.path,
			c.Value, probe.body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s with the session cookie = %d %s, want 401",
				probe.method, probe.path, resp.StatusCode, body)
		}
	}
}

// TestBoardPrefixMounts: the browser half follows the foyer's
// prefix rule — a prefix-keeping proxy needs no rewrite rule, and
// the cookie rides the prefix.
func TestBoardPrefixMounts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	msurf := memberWiringOf(memberTokens, credstore.NewAPIKeys(led), led,
		"", -100, nil, 0, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	mux := http.NewServeMux()
	mountBoardRoutes(mux, boardSurfaceOf(
		msurf, led, credstore.NewNodeTokens(led), "testguild", "",
		"/hall"))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	alice := mustMemberToken(t, memberTokens, "alice")
	resp, body := browserDo(t, srv, http.MethodGet, "/hall/leaderboard", "", "")
	if resp.StatusCode != http.StatusOK ||
		!strings.Contains(body, "log in to testguild") {
		t.Fatalf("prefixed GET = %d %q, want the login page",
			resp.StatusCode, body)
	}
	if !strings.Contains(body, `action="/hall/login"`) {
		t.Errorf("login form action misses the prefix: %q", body)
	}
	resp, body = browserDo(t, srv, http.MethodPost,
		"/hall/login", "", loginForm(alice))
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("prefixed POST /login = %d %s, want 303",
			resp.StatusCode, body)
	}
	if loc := resp.Header.Get("Location"); loc != "/hall/leaderboard" {
		t.Errorf("prefixed redirect = %q, want /hall/leaderboard", loc)
	}
	c := boardCookieOf(t, resp)
	if c == nil || c.Path != "/hall" {
		t.Fatalf("prefixed cookie = %+v, want Path /hall", c)
	}
	_, body = browserDo(t, srv, http.MethodGet,
		"/hall/leaderboard", c.Value, "")
	if !strings.Contains(body, "Reading as <strong>alice</strong>") {
		t.Errorf("prefixed board = %q, want the page", body)
	}
}

// TestBoardSurfaceNilKeepsCLIBoard: the nil surface (the dev
// loop's --auth=false) mounts nothing — the plain route answers
// the open JSON read the lanes run on.
func TestBoardSurfaceNilKeepsCLIBoard(t *testing.T) {
	mux := http.NewServeMux()
	mountBoardRoutes(mux, nil)
	req := httptest.NewRequest(http.MethodGet, "/leaderboard", nil)
	h, _ := mux.Handler(req)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("nil board surface: GET /leaderboard = %d, want the mux's 404",
			resp.Code)
	}
}
