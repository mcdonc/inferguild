package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/reliability"
)

func seedBoard(t *testing.T, path string) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for _, m := range []string{"alice", "bob", "carol", "dave", "dev"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}

	earnBoard := func(member string, groats int64) {
		t.Helper()
		if _, err := led.Append(ctx, ledger.Entry{
			Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
		}); err != nil {
			t.Fatalf("append earn %s: %v", member, err)
		}
	}
	earnBoard("alice", 100)
	earnBoard("bob", 30)
	if _, err := led.Gift(ctx,
		"alice", ledger.BoxMember, 40, "box", -100,
	); err != nil {
		t.Fatalf("gift into the box: %v", err)
	}
	if _, err := led.Gift(ctx, "bob", "carol", 10, "thanks", -100); err != nil {
		t.Fatalf("gift to carol: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
}

func seedFullBoard(t *testing.T, path string) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("open ledger: %v", err)
	}
	for i := 1; i <= 12; i++ {
		name := fmt.Sprintf("m%02d", i)
		if err := led.EnsureMember(ctx, name); err != nil {
			t.Fatalf("EnsureMember %s: %v", name, err)
		}
		earnBoardLedger(t, led, name, int64(i))
		if _, err := led.Gift(ctx,
			name, ledger.BoxMember, int64(i), "release", -100,
		); err != nil {
			t.Fatalf("gift into the box: %v", err)
		}
	}
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
}

func earnBoardLedger(
	t *testing.T, led *ledger.Store, member string, groats int64,
) {
	ctx := context.Background()
	t.Helper()
	if err := led.EnsureMember(ctx, "dev"); err != nil {
		t.Fatalf("EnsureMember dev: %v", err)
	}
	if _, err := led.Append(ctx, ledger.Entry{
		Debit: "dev", Credit: member, Groats: groats, Kind: "earn",
	}); err != nil {
		t.Fatalf("append earn %s: %v", member, err)
	}
}

func TestLeaderboardRoute(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()

	h := leaderboardHandler(led, credstore.NewNodeTokens(led))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/leaderboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /leaderboard = %d, want 200", rec.Code)
	}
	var body struct {
		WindowDays            int `json:"window_days"`
		ReliabilityWindowDays int `json:"reliability_window_days"`
		Ranked                []struct {
			Member      string `json:"member"`
			Released    int64  `json:"released"`
			Reliability *struct {
				UptimeBP    *int  `json:"uptime_bp"`
				Completed   int64 `json:"completed"`
				Interrupted int64 `json:"interrupted"`
			} `json:"reliability"`
		} `json:"ranked"`
		NotShown int `json:"not_shown"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /leaderboard: %v — body %q", err, rec.Body.String())
	}
	if body.WindowDays != 90 {
		t.Errorf("window_days = %d, want 90", body.WindowDays)
	}
	if body.ReliabilityWindowDays != 30 {
		t.Errorf("reliability_window_days = %d, want 30",
			body.ReliabilityWindowDays)
	}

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
		if body.Ranked[i].Reliability != nil {
			t.Errorf("row %d (%s) carries a side column with no bindings",
				i, body.Ranked[i].Member)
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

func TestLeaderboardRouteCutsAtTen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedFullBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()

	h := leaderboardHandler(led, credstore.NewNodeTokens(led))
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

func TestLeaderboardCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)

	if code, _, _ := execGuildhall(t, "leaderboard"); code != 2 {
		t.Fatalf("no-ledger leaderboard exit = %d, want 2", code)
	}

	if code, _, _ := execGuildhall(
		t, "leaderboard", "extra", "--ledger", path,
	); code != 2 {
		t.Fatalf("positional leaderboard exit = %d, want 2", code)
	}

	code, out, _ := execGuildhall(t, "leaderboard", "--ledger", path)
	if code != 0 {
		t.Fatalf("leaderboard exit = %d, want 0", code)
	}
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

func TestLeaderboardCLICutsAtTen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedFullBoard(t, path)

	code, out, _ := execGuildhall(t, "leaderboard", "--ledger", path)
	if code != 0 {
		t.Fatalf("leaderboard exit = %d, want 0", code)
	}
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

func TestLeaderboardCLIEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	code, out, _ := execGuildhall(t, "leaderboard", "--ledger", path)
	if code != 0 {
		t.Fatalf("empty leaderboard exit = %d, want 0", code)
	}
	if !strings.Contains(out, "no members") {
		t.Errorf("empty board output %q lacks the no-members line", out)
	}
}

func TestLeaderboardRouteIsMembersOnly(t *testing.T) {
	ctx := context.Background()
	if memberGateOf(nil) != nil {
		t.Error("memberGateOf(nil) is a gate, want nil (dev loop posture)")
	}
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()
	memberTokens := credstore.NewMemberTokens(led)
	toks := credstore.NewAPIKeys(led)
	msurf := memberWiringOf(memberTokens, toks, led, "", -100, nil, 0, nil,
		slog.New(slog.NewTextHandler(io.Discard, nil)))

	mux := http.NewServeMux()
	mountLeaderboardRoute(mux, led, msurf, credstore.NewNodeTokens(led))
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

func seedSideColumn(t *testing.T, led *ledger.Store) {
	ctx := context.Background()
	t.Helper()
	nodes := credstore.NewNodeTokens(led)
	for _, bd := range []struct{ node, member string }{
		{"n1", "alice"}, {"n2", "alice"}, {"n3", "bob"},
	} {
		if err := nodes.MintBound(ctx,
			bd.node, "ntok_"+bd.node+"_secret", bd.member, "",
		); err != nil {
			t.Fatalf("MintBound %s: %v", bd.node, err)
		}
	}
	start := time.Now().UTC().Truncate(time.Hour)
	for _, b := range []reliability.Bucket{
		{Node: "n1", Start: start,
			AdvertisedMs: 1_000_000, OfferedMs: 900_000,
			Completed: 5, Interrupted: 1, Transitions: 3},
		{Node: "n2", Start: start,
			AdvertisedMs: 500_000, OfferedMs: 500_000,
			Completed: 2, Interrupted: 0, Transitions: 1},
		{Node: "n3", Start: start,
			AdvertisedMs: 200_000, OfferedMs: 100_000,
			Completed: 0, Interrupted: 2, Transitions: 2},
		{Node: "n9", Start: start,
			AdvertisedMs: 100_000, OfferedMs: 100_000,
			Completed: 9, Interrupted: 9, Transitions: 1},
	} {
		if err := led.ReliabilitySave(ctx, b); err != nil {
			t.Fatalf("ReliabilitySave %s: %v", b.Node, err)
		}
	}
}

func TestLeaderboardRouteSideColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer led.Close()
	seedSideColumn(t, led)

	h := leaderboardHandler(led, credstore.NewNodeTokens(led))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/leaderboard", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /leaderboard = %d, want 200", rec.Code)
	}
	var body struct {
		Ranked []struct {
			Member      string `json:"member"`
			Released    int64  `json:"released"`
			Reliability *struct {
				UptimeBP    *int  `json:"uptime_bp"`
				Completed   int64 `json:"completed"`
				Interrupted int64 `json:"interrupted"`
			} `json:"reliability"`
		} `json:"ranked"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /leaderboard: %v — body %q", err, rec.Body.String())
	}
	byMember := make(map[string]*struct {
		UptimeBP    *int  `json:"uptime_bp"`
		Completed   int64 `json:"completed"`
		Interrupted int64 `json:"interrupted"`
	})
	for i := range body.Ranked {
		byMember[body.Ranked[i].Member] = body.Ranked[i].Reliability
	}
	alice := byMember["alice"]
	if alice == nil || alice.UptimeBP == nil {
		t.Fatalf("alice carries no uptime: %+v", alice)
	}
	if *alice.UptimeBP != 9333 || alice.Completed != 7 ||
		alice.Interrupted != 1 {
		t.Errorf("alice's side column = %+v, want 9333bp, 7/1", alice)
	}
	bob := byMember["bob"]
	if bob == nil || bob.UptimeBP == nil || *bob.UptimeBP != 5000 ||
		bob.Completed != 0 || bob.Interrupted != 2 {
		t.Errorf("bob's side column = %+v, want 5000bp, 0/2", bob)
	}
	for _, m := range []string{"carol", "dave", "dev"} {
		if byMember[m] != nil {
			t.Errorf("%s carries a side column with no bindings", m)
		}
	}

	for m, rl := range byMember {
		if rl != nil && rl.Completed >= 9 {
			t.Errorf("%s carries the unbound node's jobs", m)
		}
	}
}

func TestLeaderboardCLISideColumn(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	seedSideColumn(t, led)
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}

	code, out, _ := execGuildhall(t, "leaderboard", "--ledger", path)
	if code != 0 {
		t.Fatalf("leaderboard exit = %d, want 0", code)
	}
	for _, want := range []string{
		"reliability: uptime while advertised and interrupted jobs, rolling 30 days",
		"1. alice — 40  (uptime 93.33%, 1 of 8 jobs interrupted)",
		"2. bob — 10  (uptime 50.00%, 2 of 2 jobs interrupted)",
		"5. carol — -10\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("leaderboard output %q lacks %q", out, want)
		}
	}

	if strings.Contains(out, "never advertised") {
		t.Errorf("board printed a column for a member without nodes: %q", out)
	}
}

func TestLeaderboardCLINeverAdvertisedWithJobs(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ledger.db")
	seedBoard(t, path)
	led, err := ledger.Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	if err := led.EnsureMember(ctx, "erin"); err != nil {
		t.Fatalf("EnsureMember erin: %v", err)
	}
	nodes := credstore.NewNodeTokens(led)
	if err := nodes.MintBound(
		ctx,
		"n5",
		"ntok_n5_secret",
		"erin",
		"",
	); err != nil {
		t.Fatalf("MintBound n5: %v", err)
	}
	start := time.Now().UTC().Truncate(time.Hour)
	if err := led.ReliabilitySave(ctx, reliability.Bucket{
		Node: "n5", Start: start,
		AdvertisedMs: 0, OfferedMs: 0,
		Completed: 2, Interrupted: 1, Transitions: 1,
	}); err != nil {
		t.Fatalf("ReliabilitySave n5: %v", err)
	}
	if err := led.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}

	code, out, _ := execGuildhall(t, "leaderboard", "--ledger", path)
	if code != 0 {
		t.Fatalf("leaderboard exit = %d, want 0", code)
	}
	if !strings.Contains(out, "(never advertised, 1 of 3 jobs interrupted)") {
		t.Errorf("leaderboard output %q lacks erin's never-advertised column",
			out)
	}
}
