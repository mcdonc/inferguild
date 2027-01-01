package main

// The board's browser-half fault paths: the arms the healthy flow
// cannot reach — a non-POST past the mux, a store that mints or
// revokes badly, an Origin the guard refuses, and a ledger read
// that fails under a live session. Each fault is installed on a
// seeded hall, and the handler reports it.

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/membertoken"
	"github.com/mcdonc/inferguild/internal/session"
)

// failingSessions is the session store the login and logout fault
// tests swap in: the mint and the revoke answer errors, and the
// handler must report them instead of pretending.
type failingSessions struct{ session.Store }

func (failingSessions) Mint(context.Context, string) (string, error) {
	return "", errors.New("fault: mint refused")
}

func (failingSessions) Revoke(context.Context, string) error {
	return errors.New("fault: revoke refused")
}

// storeFaultHall is the board surface over a seeded ledger with the
// session store the test names. The member wiring is the board's
// own: the login's token lookup rides it.
func storeFaultHall(
	t *testing.T, sessions session.Store,
) (*httptest.Server, membertoken.Store) {
	t.Helper()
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
	b := &boardSurface{
		member: msurf, sessions: sessions, led: led,
		nodes: credstore.NewNodeTokens(led), name: "testguild",
	}
	mux := http.NewServeMux()
	mountBoardRoutes(mux, b)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, memberTokens
}

// originPost is the browser's POST shape: the form content type
// and an Origin the guard accepts.
func originPost(t *testing.T, url, origin, body string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, url,
		strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type",
		"application/x-www-form-urlencoded")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	return req
}

// formDo sends the request without following redirects — the
// login and logout answers are the 303s themselves.
func formDo(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	client := &http.Client{
		CheckRedirect: func(*http.Request,
			[]*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// TestLoginHandlerRefusesANonPost: past the mux, which only routes
// POST /login, the handler's own guard answers a GET with the
// Allow header.
func TestLoginHandlerRefusesANonPost(t *testing.T) {
	h := (&boardSurface{}).loginHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /login = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Errorf("Allow = %q, want POST", allow)
	}
}

// TestLogoutHandlerRefusesANonPost: the logout's own guard, same
// shape.
func TestLogoutHandlerRefusesANonPost(t *testing.T) {
	h := (&boardSurface{}).logoutHandler()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec,
		httptest.NewRequest(http.MethodGet, "/logout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /logout = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Errorf("Allow = %q, want POST", allow)
	}
}

// TestLoginRefusesAMintThatFails: the session store mints badly;
// the login reports the fault instead of setting a cookie.
func TestLoginRefusesAMintThatFails(t *testing.T) {
	srv, memberTokens := storeFaultHall(t, failingSessions{})
	alice := mustMemberToken(t, memberTokens, "alice")
	req := originPost(t, srv.URL+"/login", srv.URL, loginForm(alice))
	resp := formDo(t, req)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("login over a failing mint = %d %s, want 500",
			resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "could not mint a session") {
		t.Errorf("body = %q, want the mint fault", body)
	}
	if boardCookieOf(t, resp) != nil {
		t.Error("a refused login set a cookie")
	}
}

// TestLogoutRefusesARevokeThatFails: the session store revokes
// badly; the logout reports the fault instead of clearing.
func TestLogoutRefusesARevokeThatFails(t *testing.T) {
	srv, _ := storeFaultHall(t, failingSessions{})
	req := originPost(t, srv.URL+"/logout", srv.URL, "")
	req.AddCookie(&http.Cookie{
		Name: boardCookieName, Value: "gs_whatever",
	})
	resp := formDo(t, req)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("logout over a failing revoke = %d %s, want 500",
			resp.StatusCode, body)
	}
	if !strings.Contains(string(body),
		"could not reach the session store") {
		t.Errorf("body = %q, want the revoke fault", body)
	}
}

// TestLogoutRefusesACrossOriginForm: the logout's CSRF guard — a
// form from another site gets the plain refusal.
func TestLogoutRefusesACrossOriginForm(t *testing.T) {
	srv, _, _, _ := boardHall(t)
	req := originPost(t, srv.URL+"/logout", "http://evil.example", "")
	resp := formDo(t, req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST /logout = %d, want 403",
			resp.StatusCode)
	}
}

// TestLoginFormWithoutOriginIsAllowed: no Origin header — curl,
// the CLI's tests — is not a browser form: the login proceeds.
func TestLoginFormWithoutOriginIsAllowed(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	req := originPost(t, srv.URL+"/login", "", loginForm(alice))
	resp := formDo(t, req)
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("origin-less POST /login = %d, want 303",
			resp.StatusCode)
	}
	if boardCookieOf(t, resp) == nil {
		t.Error("the origin-less login set no cookie")
	}
}

// TestLoginFormRefusesABrokenOrigin: an Origin that is not a URL
// gets the plain refusal.
func TestLoginFormRefusesABrokenOrigin(t *testing.T) {
	srv, _, memberTokens, _ := boardHall(t)
	alice := mustMemberToken(t, memberTokens, "alice")
	req := originPost(t, srv.URL+"/login", "://not a url",
		loginForm(alice))
	resp := formDo(t, req)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("broken-origin POST /login = %d, want 403",
			resp.StatusCode)
	}
	if boardCookieOf(t, resp) != nil {
		t.Error("a broken-origin login set a cookie")
	}
}

// TestBoardRefusesABrokenLeaderboardRead: the session is live but
// the leaderboard read fails under it — the board reports the
// fault instead of rendering.
func TestBoardRefusesABrokenLeaderboardRead(t *testing.T) {
	srv, led, _, sessions := boardHall(t)
	ctx := context.Background()
	id, err := sessions.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := led.DB().Exec("DROP TABLE journal"); err != nil {
		t.Fatalf("drop journal: %v", err)
	}
	resp, body := browserDo(t, srv, http.MethodGet,
		"/leaderboard", id, "")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("board over a broken journal = %d %s, want 500",
			resp.StatusCode, body)
	}
}

// TestBoardRefusesABrokenReliabilityRead: the same shape with the
// reliability read failing instead.
func TestBoardRefusesABrokenReliabilityRead(t *testing.T) {
	srv, led, _, sessions := boardHall(t)
	ctx := context.Background()
	id, err := sessions.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := led.DB().Exec(
		"DROP TABLE node_reliability",
	); err != nil {
		t.Fatalf("drop node_reliability: %v", err)
	}
	resp, body := browserDo(t, srv, http.MethodGet,
		"/leaderboard", id, "")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("board over a broken reliability table = %d %s,"+
			" want 500", resp.StatusCode, body)
	}
}

// TestBoardRendersTheReliabilityColumn: a member with node
// bindings and reliability buckets reads the column the row's
// reliability fills.
func TestBoardRendersTheReliabilityColumn(t *testing.T) {
	srv, led, _, sessions := boardHall(t)
	seedSideColumn(t, led)
	ctx := context.Background()
	id, err := sessions.Mint(ctx, "alice")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	resp, body := browserDo(t, srv, http.MethodGet,
		"/leaderboard", id, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("board with reliability = %d %s, want 200",
			resp.StatusCode, body)
	}
	if !strings.Contains(body, "uptime 93.33%") {
		t.Errorf("board page lacks alice's reliability: %q", body)
	}
}
