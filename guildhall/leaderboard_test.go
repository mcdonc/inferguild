package main

// The leaderboard's hall half (#267): the members' route (the
// handler here ungated, the gate through its own test) and the
// hand-run verb over a real ledger — the ranked places in board
// order, the cut at ten places, and the usage refusals. The
// window's math is the ledger file's; this file proves the
// surfaces read it whole.

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// seedBoard builds a small board: five members with alice
// releasing 40 to the box and bob releasing 10 to carol, so the
// whole board is under the cut and every member shows, the weak
// places at the bottom included.
func seedBoard(t *testing.T, path string) {
	t.Helper()
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "carol", "dave", "dev"} {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	// Earns are stamped now, so the acts land inside the rolling
	// window the route reads at time.Now().
	earnBoard := func(member string, groats int64) {
		t.Helper()
		if _, err := led.Append(ledger.Entry{
			Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
		}); err != nil {
			t.Fatalf("append earn %s: %v", member, err)
		}
	}
	earnBoard("alice", 100)
	earnBoard("bob", 30)
	if _, err := led.Gift(
		"alice", ledger.BoxMember, 40, "box", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if _, err := led.Gift("bob", "carol", 10, "thanks", -100); err != nil {
		t.Fatalf("gift to carol: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
}

// seedFullBoard builds a board past the cut: twelve members each
// releasing a distinct amount (member m01 releases 1, m02
// releases 2, and so on), plus dev at zero — thirteen rows, so
// the board shows ten and counts three beyond the cut.
func seedFullBoard(t *testing.T, path string) {
	t.Helper()
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("m%02d", i)
		if err := led.EnsureMember(name); err != nil {
			t.Fatalf("EnsureMember %s: %v", name, err)
		}
		earnBoardLedger(t, led, name, int64(i))
		if _, err := led.Gift(
			name, ledger.BoxMember, int64(i), "release", -100,
		); err != nil {
			t.Fatalf("gift into the box: %v", err)
		}
	}
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
}

// earnBoardLedger funds a member through the shared dev debit.
func earnBoardLedger(
	t *testing.T, led *ledger.Store, member string, groats int64,
) {
	t.Helper()
	if err := led.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if _, err := led.Append(ledger.Entry{
		Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn %s: %v", member, err)
	}
}

// TestLeaderboardRoute pins the handler's shape: the window, the
// places with their released groats in board order, the count
// beyond the cut, and the method refusal beside it.
func TestLeaderboardRoute(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()

	h := leaderboardHandler(led)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/leaderboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /leaderboard = %d, want 200", rec.Code)
	}
	var body struct {
		WindowDays int `json:"window_days"`
		Ranked     []struct {
			Member   string `json:"member"`
			Released int64  `json:"released"`
		} `json:"ranked"`
		NotShown int `json:"not_shown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /leaderboard: %v — body %q", err, rec.Body.String())
	}
	if body.WindowDays != 90 {
		t.Errorf("window_days = %d, want 90", body.WindowDays)
	}
	// Five rows, under the cut: alice 40, bob 10, then the weak
	// places at the bottom, in board order.
	want := []struct {
		Member   string
		Released int64
	}{
		{"alice", 40}, {"bob", 10}, {"dave", 0}, {"dev", 0}, {"carol", -10},
	}
	if len(body.Ranked) != len(want) {
		t.Fatalf("ranked has %d rows, want %d", len(body.Ranked), len(want))
	}
	for i := range want {
		if body.Ranked[i].Member != want[i].Member ||
			body.Ranked[i].Released != want[i].Released {
			t.Errorf("row %d = %+v, want %+v", i, body.Ranked[i], want[i])
		}
	}
	if body.NotShown != 0 {
		t.Errorf("not_shown = %d, want 0", body.NotShown)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/leaderboard", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /leaderboard = %d, want 405", rec.Code)
	}
}

// TestLeaderboardRouteCutsAtTen pins the cut: a board past ten
// rows shows ten places and counts the rest, in ranking order —
// the overtaken fall beyond the cut.
func TestLeaderboardRouteCutsAtTen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedFullBoard(t, path)
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()

	h := leaderboardHandler(led)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/leaderboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /leaderboard = %d, want 200", rec.Code)
	}
	var body struct {
		Ranked []struct {
			Member   string `json:"member"`
			Released int64  `json:"released"`
		} `json:"ranked"`
		NotShown int `json:"not_shown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /leaderboard: %v — body %q", err, rec.Body.String())
	}
	if len(body.Ranked) != 10 {
		t.Fatalf("ranked has %d rows, want 10", len(body.Ranked))
	}
	// The twelve releasers rank by their amounts: m12 releases 12
	// down through m03's 3. The 2, the 1, and dev's 0 are past
	// the cut.
	if body.Ranked[0].Member != "m12" || body.Ranked[0].Released != 12 {
		t.Errorf("first place = %+v, want m12 12", body.Ranked[0])
	}
	if body.Ranked[9].Member != "m03" || body.Ranked[9].Released != 3 {
		t.Errorf("tenth place = %+v, want m03 3", body.Ranked[9])
	}
	if body.NotShown != 3 {
		t.Errorf("not_shown = %d, want 3", body.NotShown)
	}
}

// TestLeaderboardCLI pins the verb end to end: the board prints —
// header, the places in board order, the count beyond the cut —
// and the usage refusals (no ledger, a stray word) are loud, not
// silent.
func TestLeaderboardCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)

	// No ledger named is a usage refusal.
	if exit := runLeaderboard([]string{}); exit != 2 {
		t.Fatalf("no-ledger leaderboard exit = %d, want 2", exit)
	}
	// A stray word is a usage refusal too: the verb takes no
	// positionals.
	if exit := runLeaderboard([]string{"extra", "--ledger", path}); exit != 2 {
		t.Fatalf("positional leaderboard exit = %d, want 2", exit)
	}

	out := captureOutput(t, func() {
		if exit := runLeaderboard([]string{"--ledger", path}); exit != 0 {
			t.Fatalf("leaderboard exit = %d, want 0", exit)
		}
	})
	for _, want := range []string{
		"the leaderboard — groats released, rolling 90 days",
		"1. alice — 40",
		"2. bob — 10",
		"5. carol — -10",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("leaderboard output %q lacks %q", out, want)
		}
	}
	if strings.Contains(out, "not shown") {
		t.Errorf("small board printed a not-shown line: %q", out)
	}
}

// TestLeaderboardCLICutsAtTen pins the verb's cut: ten places
// print, the overtaken do not, and the count names how many
// stand beyond.
func TestLeaderboardCLICutsAtTen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedFullBoard(t, path)

	out := captureOutput(t, func() {
		if exit := runLeaderboard([]string{"--ledger", path}); exit != 0 {
			t.Fatalf("leaderboard exit = %d, want 0", exit)
		}
	})
	for _, want := range []string{
		"1. m12 — 12",
		"10. m03 — 3",
		"not shown: 3 members beyond the cut",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("leaderboard output %q lacks %q", out, want)
		}
	}
	if strings.Contains(out, "m01") || strings.Contains(out, "m02") {
		t.Errorf("board printed a member past the cut: %q", out)
	}
}

// TestLeaderboardCLIEmpty pins the fresh guild's board: no
// members, the header and the empty line — not a crash, not
// silence.
func TestLeaderboardCLIEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	out := captureOutput(t, func() {
		if exit := runLeaderboard([]string{"--ledger", path}); exit != 0 {
			t.Fatalf("empty leaderboard exit = %d, want 0", exit)
		}
	})
	if !strings.Contains(out, "no members") {
		t.Errorf("empty board output %q lacks the no-members line", out)
	}
}

// TestLeaderboardRouteIsMembersOnly pins the gate: the board is
// the members' read — a token opens it, not the URL. No token and
// a bad token get the fixed 401; any member's token gets the
// board. The nil surface (the dev loop's --auth=false) answers a
// nil gate, and the route keeps the phase-0 posture.
func TestLeaderboardRouteIsMembersOnly(t *testing.T) {
	if memberGateOf(nil) != nil {
		t.Error("memberGateOf(nil) is a gate, want nil (dev loop posture)")
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	// The production mount path, not a hand-copy of it: the gate
	// this test proves is the one runServer mounts.
	mux := http.NewServeMux()
	mountLeaderboardRoute(mux, led, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	adaToken := mustMemberToken(t, memberTokens, "ada")
	sc, body := memberDo(t, srv, "", "GET", "/leaderboard", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("no-token GET /leaderboard = %d %s, want 401", sc, body)
	}
	sc, body = memberDo(t, srv, "not-a-token", "GET", "/leaderboard", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("bad-token GET /leaderboard = %d %s, want 401", sc, body)
	}
	sc, body = memberDo(t, srv, adaToken, "GET", "/leaderboard", "")
	if sc == http.StatusUnauthorized {
		t.Fatalf("member GET /leaderboard = 401 %s", body)
	}
	if sc != http.StatusOK {
		t.Fatalf("member GET /leaderboard = %d %s, want 200", sc, body)
	}
	var got struct {
		Ranked []struct {
			Member   string `json:"member"`
			Released int64  `json:"released"`
		} `json:"ranked"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode gated body: %v — %q", err, body)
	}
	if len(got.Ranked) != 5 || got.Ranked[0].Member != "alice" ||
		got.Ranked[0].Released != 40 {
		t.Fatalf("gated board = %+v, want five rows, alice 40 first", got.Ranked)
	}
}
