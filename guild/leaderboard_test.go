package main

// The leaderboard verb's tests (#285): the board prints in ranking
// order with the window and the beyond-the-cut count, an empty board
// says so, --json renders the hall's answer verbatim, a refusal or a
// malformed answer fails honestly, and the token never goes through
// argv — the refusal names the rule.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// boardStub answers the leaderboard with a canned board and records
// the last call's path and Bearer. The status defaults to 200.
type boardStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
	status int
}

// newBoardStub boots the capture server and closes it with the test.
func newBoardStub(t *testing.T, body string, status int) *boardStub {
	t.Helper()
	if status == 0 {
		status = http.StatusOK
	}
	st := &boardStub{body: body, status: status}
	mux := http.NewServeMux()
	mux.HandleFunc("/leaderboard", func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(st.status)
		_, _ = w.Write([]byte(st.body))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

// clearMemberEnv points the verb at a world with no config file and
// a known token, so the test's resolution is the flags' alone.
func clearMemberEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_lb_test")
	t.Setenv("GUILD_HALL", "")
}

// TestLeaderboardPrint pins the board's shape: the window line, the
// ranked rows in order, and the beyond-the-cut count.
func TestLeaderboardPrint(t *testing.T) {
	st := newBoardStub(t, `{
		"window_days": 90,
		"ranked": [
			{"member": "alice", "released": 120},
			{"member": "bob", "released": 90}
		],
		"not_shown": 3
	}`, 0)
	clearMemberEnv(t)

	out := captureVerb(t, func() int {
		return runLeaderboard([]string{"--hall", st.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("leaderboard: exit %d, output %s", out.code, out.exit)
	}
	if st.path != "/leaderboard" {
		t.Fatalf("the verb did not read the board: hit %s", st.path)
	}
	if st.bearer != "Bearer mt_lb_test" {
		t.Fatalf("the key did not ride the header: %q", st.bearer)
	}
	for _, want := range []string{
		"the leaderboard — groats released, rolling 90 days",
		"1. alice — 120 groats",
		"2. bob — 90 groats",
		"not shown: 3 members beyond the cut",
	} {
		if !strings.Contains(out.exit, want) {
			t.Fatalf("output lacks %q:\n%s", want, out.exit)
		}
	}
	// The ranking order survives the print: alice stands before bob.
	if strings.Index(out.exit, "alice") > strings.Index(out.exit, "bob") {
		t.Fatalf("the board lost its ranking order:\n%s", out.exit)
	}
}

// TestLeaderboardEmpty pins the honest empty board: no rows, no
// beyond-the-cut line, and the sentence that says so.
func TestLeaderboardEmpty(t *testing.T) {
	st := newBoardStub(t, `{"window_days": 90, "ranked": [], "not_shown": 0}`, 0)
	clearMemberEnv(t)

	out := captureVerb(t, func() int {
		return runLeaderboard([]string{"--hall", st.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("empty board: exit %d, output %s", out.code, out.exit)
	}
	if !strings.Contains(out.exit, "no members — the board is empty") {
		t.Fatalf("the empty board does not say so:\n%s", out.exit)
	}
	if strings.Contains(out.exit, "not shown") {
		t.Fatalf("an empty board grew a beyond-the-cut line:\n%s", out.exit)
	}
}

// TestLeaderboardJSON pins the script's path: --json renders the
// hall's answer verbatim, the same contract as `guild tab --json`.
func TestLeaderboardJSON(t *testing.T) {
	body := `{"window_days":90,` +
		`"ranked":[{"member":"alice","released":120}],"not_shown":0}`
	st := newBoardStub(t, body, 0)
	clearMemberEnv(t)

	out := captureVerb(t, func() int {
		return runLeaderboard([]string{"--json", "--hall", st.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("--json: exit %d, output %s", out.code, out.exit)
	}
	if strings.TrimSpace(out.exit) != body {
		t.Fatalf("--json did not render the hall's answer verbatim:\n%s", out.exit)
	}
}

// TestLeaderboardRefused pins the refusal: a non-200 exits 1 and the
// sentence names the verb and the status.
func TestLeaderboardRefused(t *testing.T) {
	st := newBoardStub(t, `no`, http.StatusUnauthorized)
	clearMemberEnv(t)

	got := captureVerbErr(t, func() int {
		return runLeaderboard([]string{"--hall", st.srv.URL})
	})
	if got.code != 1 {
		t.Fatalf("refused: exit = %d, want 1", got.code)
	}
	if !strings.Contains(got.err, "guild: leaderboard refused:") {
		t.Fatalf("the refusal does not name the verb:\n%s", got.err)
	}
}

// TestLeaderboardPositional pins the token's rule: a secret on argv
// is refused, and the refusal names the rule.
func TestLeaderboardPositional(t *testing.T) {
	st := newBoardStub(t, `{}`, 0)
	clearMemberEnv(t)

	got := captureVerbErr(t, func() int {
		return runLeaderboard([]string{"--hall", st.srv.URL, "mt_secret"})
	})
	if got.code != 2 {
		t.Fatalf("positional: exit = %d, want 2", got.code)
	}
	if !strings.Contains(got.err, "never") {
		t.Fatalf("the refusal does not name the rule:\n%s", got.err)
	}
}

// TestLeaderboardNotABoard pins the malformed answer: a 200 that is
// not JSON exits 1 and says the answer is not a board.
func TestLeaderboardNotABoard(t *testing.T) {
	st := newBoardStub(t, `this is not json`, 0)
	clearMemberEnv(t)

	got := captureVerbErr(t, func() int {
		return runLeaderboard([]string{"--hall", st.srv.URL})
	})
	if got.code != 1 {
		t.Fatalf("malformed: exit = %d, want 1", got.code)
	}
	if !strings.Contains(got.err, "not a board") {
		t.Fatalf("the error does not name the fault:\n%s", got.err)
	}
}
