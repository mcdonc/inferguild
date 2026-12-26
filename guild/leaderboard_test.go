package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type boardStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
	status int
}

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

func clearMemberEnv(t *testing.T) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	// A developer's real ~/.config/guild/config.yaml must not leak in:
	// it would fire the misplaced-config warning (#324) and make
	// stderr depend on the home the run happens under. HOME is the
	// Unix variable, USERPROFILE the Windows one; Go's UserHomeDir
	// reads each on its platform.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GUILD_TOKEN", "mt_lb_test")
	t.Setenv("GUILD_HALL", "")
}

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

	code, out, _ := execGuild(t, "leaderboard", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("leaderboard: exit %d, output %s", code, out)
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
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}

	if strings.Index(out, "alice") > strings.Index(out, "bob") {
		t.Fatalf("the board lost its ranking order:\n%s", out)
	}
}

func TestLeaderboardEmpty(t *testing.T) {
	st := newBoardStub(t, `{"window_days": 90, "ranked": [], "not_shown": 0}`, 0)
	clearMemberEnv(t)

	code, out, _ := execGuild(t, "leaderboard", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("empty board: exit %d, output %s", code, out)
	}
	if !strings.Contains(out, "no members — the board is empty") {
		t.Fatalf("the empty board does not say so:\n%s", out)
	}
	if strings.Contains(out, "not shown") {
		t.Fatalf("an empty board grew a beyond-the-cut line:\n%s", out)
	}
}

func TestLeaderboardJSON(t *testing.T) {
	body := `{"window_days":90,` +
		`"ranked":[{"member":"alice","released":120}],"not_shown":0}`
	st := newBoardStub(t, body, 0)
	clearMemberEnv(t)

	code, out, _ := execGuild(t, "leaderboard", "--json", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("--json: exit %d, output %s", code, out)
	}
	if strings.TrimSpace(out) != body {
		t.Fatalf("--json did not render the hall's answer verbatim:\n%s", out)
	}
}

func TestLeaderboardRefused(t *testing.T) {
	st := newBoardStub(t, `no`, http.StatusUnauthorized)
	clearMemberEnv(t)

	code, _, errOut := execGuild(t, "leaderboard", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("refused: exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "refused") ||
		!strings.Contains(errOut, "leaderboard") {
		t.Fatalf("the refusal does not name the verb:\n%s", errOut)
	}
}

func TestLeaderboardPositional(t *testing.T) {
	st := newBoardStub(t, `{}`, 0)
	clearMemberEnv(t)

	code, _, errOut := execGuild(t, "leaderboard", "--hall", st.srv.URL,
		"mt_secret")
	if code != 2 {
		t.Fatalf("positional: exit = %d, want 2", code)
	}
	if !strings.Contains(errOut, "never") {
		t.Fatalf("the refusal does not name the rule:\n%s", errOut)
	}
	if strings.Contains(errOut, "mt_secret") {
		t.Fatalf("the refusal echoed the secret:\n%s", errOut)
	}
}

func TestLeaderboardTokenfile(t *testing.T) {
	st := newBoardStub(t, `{"window_days":90,"ranked":[],"not_shown":0}`, 0)
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "mtok")
	if err := os.WriteFile(keyPath, []byte("mt_lb_file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := "hall: " + st.srv.URL + "\ntokenfile: " + keyPath + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "")
	t.Setenv("GUILD_HALL", "")

	code, out, _ := execGuild(t, "leaderboard", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("tokenfile run: exit %d, output %s", code, out)
	}
	if st.bearer != "Bearer mt_lb_file" {
		t.Fatalf("the tokenfile key did not ride the header: %q", st.bearer)
	}
}

func TestLeaderboardTokenRefusal(t *testing.T) {
	st := newBoardStub(t, `{}`, 0)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	cfgBody := "hall: " + st.srv.URL +
		"\ntokenfile: " + filepath.Join(dir, "nope") + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfgBody), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "")
	t.Setenv("GUILD_HALL", "")

	code, _, errOut := execGuild(t, "leaderboard", "--config", cfgPath)
	if code != 2 {
		t.Fatalf("token refusal: exit = %d, want 2", code)
	}
	if !strings.Contains(errOut, "leaderboard") {
		t.Fatalf("the error does not name the verb:\n%s", errOut)
	}
	if !strings.Contains(errOut, "reading the token file") {
		t.Fatalf("the error does not name the fault:\n%s", errOut)
	}
}

func TestLeaderboardNotABoard(t *testing.T) {
	st := newBoardStub(t, `this is not json`, 0)
	clearMemberEnv(t)

	code, _, errOut := execGuild(t, "leaderboard", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("malformed: exit = %d, want 1", code)
	}
	if !strings.Contains(errOut, "not a board") {
		t.Fatalf("the error does not name the fault:\n%s", errOut)
	}
}
