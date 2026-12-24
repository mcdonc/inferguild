package main

// The read member verbs' shared skeleton (#285's memberGet): the
// tab's behavior the refactor preserved — the argv refusal's
// sentence and the --json verbatim contract — pinned as unit tests,
// so the preservation guarantee lives in `go test` and not only in
// the lane's grep. The leaderboard's equivalents live in
// leaderboard_test.go; this file's job is the shared path.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// jsonStub answers any path with a canned body and records the last
// call's path and Bearer.
type jsonStub struct {
	srv    *httptest.Server
	path   string
	bearer string
	body   string
}

// newJSONStub boots the capture server and closes it with the test.
func newJSONStub(t *testing.T, body string) *jsonStub {
	t.Helper()
	st := &jsonStub{body: body}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(st.body))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

// TestTabRefusalNamesTheRule pins the shared skeleton's argv
// refusal for tab: the sentence names the rule (#157's house rule),
// and the secret on argv never echoes back. The lane greps this
// text for "never"; the unit pins it whole.
func TestTabRefusalNamesTheRule(t *testing.T) {
	st := newJSONStub(t, `{}`)
	clearMemberEnv(t)

	got := captureVerbErr(t, func() int {
		return runTab(captureLog(), []string{"--hall", st.srv.URL, "mt_secret"})
	})
	if got.code != 2 {
		t.Fatalf("positional: exit = %d, want 2", got.code)
	}
	for _, want := range []string{
		"takes no arguments",
		"never rides argv",
	} {
		if !strings.Contains(got.err, want) {
			t.Fatalf("the refusal lacks %q:\n%s", want, got.err)
		}
	}
	if strings.Contains(got.err, "mt_secret") {
		t.Fatalf("the refusal echoed the secret:\n%s", got.err)
	}
}

// TestTabJSONVerbatim pins tab's --json contract: the hall's answer
// renders verbatim, the contract leaderboard shares.
func TestTabJSONVerbatim(t *testing.T) {
	body := `{"member":"cy","balance":-5,"floor":-100,"earnings":0}`
	st := newJSONStub(t, body)
	clearMemberEnv(t)

	out := captureVerb(t, func() int {
		return runTab(discardLog(), []string{"--json", "--hall", st.srv.URL})
	})
	if out.code != 0 {
		t.Fatalf("--json: exit %d, output %s", out.code, out.exit)
	}
	if strings.TrimSpace(out.exit) != body {
		t.Fatalf("--json did not render verbatim:\n%s", out.exit)
	}
	if st.path != "/account/tab" {
		t.Fatalf("tab hit %s, want /account/tab", st.path)
	}
}
