package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The box verb's client tests (#582): the stub hall answers the
// member route, and the verb's job is the call's shape — the path,
// the GET, the member's Bearer — and the line the answer earns. The
// refusals, the usage errors, and the config's hall are the verb's
// own, the same shape as every other member verb.

type boxStub struct {
	srv    *httptest.Server
	path   string
	method string
	bearer string
}

func newBoxStub(t *testing.T, reply string, status int) *boxStub {
	t.Helper()
	st := &boxStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /box", func(
		w http.ResponseWriter, r *http.Request,
	) {
		st.path = r.URL.Path
		st.method = r.Method
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestBoxVerb(t *testing.T) {
	st := newBoxStub(t, `{"balance":400}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, out, _ := execGuild(t, "box", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "the common box — 400 groats") {
		t.Fatalf("box: exit %d, output %q", code, out)
	}
	if st.path != "/box" || st.method != "GET" {
		t.Fatalf("box hit %s %s", st.method, st.path)
	}
	if st.bearer != "Bearer mt_member_test" {
		t.Fatalf("box lost the Bearer: %q", st.bearer)
	}
}

func TestBoxVerbHallFromConfig(t *testing.T) {
	st := newBoxStub(t, `{"balance":7}`, http.StatusOK)
	// The config's hall fills the target and its token rides the
	// call, the way every member verb's does.
	writeMemberConfig(t, "hall: "+st.srv.URL+"\ntoken: mt_from_config\n")

	code, out, _ := execGuild(t, "box")
	if code != 0 || !strings.Contains(out, "the common box — 7 groats") {
		t.Fatalf("box from config: exit %d, output %q", code, out)
	}
	if st.bearer != "Bearer mt_from_config" {
		t.Fatalf("box lost the config's token: %q", st.bearer)
	}
}

func TestBoxVerbJSON(t *testing.T) {
	st := newBoxStub(t, `{"balance":400}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, out, _ := execGuild(t, "box", "--json", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, `"balance":400`) {
		t.Fatalf("box --json: exit %d, output %q", code, out)
	}
}

func TestBoxVerbFaults(t *testing.T) {
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	// The refusal: the hall answers a fault, the verb refuses.
	st := newBoxStub(t, "a bad or missing token",
		http.StatusUnauthorized)
	code, _, errOut := execGuild(t, "box", "--hall", st.srv.URL)
	if code != 1 || !strings.Contains(errOut, "Unauthorized") {
		t.Fatalf("box refusal: exit %d, stderr %s", code, errOut)
	}

	// The hall that is not there: the call fails.
	code, _, _ = execGuild(t, "box", "--hall", "http://127.0.0.1:1")
	if code != 1 {
		t.Fatalf("box to a dead hall: exit %d, want 1", code)
	}

	// The hall's answer that is not a depth: the verb refuses.
	st2 := newBoxStub(t, "not json", http.StatusOK)
	code, _, errOut = execGuild(t, "box", "--hall", st2.srv.URL)
	if code != 1 || !strings.Contains(errOut, "not a box depth") {
		t.Fatalf("box on a non-answer: exit %d, stderr %s", code, errOut)
	}

	// A malformed config: a usage error, the daemon's own rule.
	bad := writeMemberConfig(t, "bogus_key: 1\n")
	code, _, _ = execGuild(t, "box", "--config", bad)
	if code != 2 {
		t.Fatalf("box on a malformed config: exit %d, want 2", code)
	}

	// The verb takes no arguments.
	code, _, _ = execGuild(t, "box", "extra")
	if code != 2 {
		t.Fatalf("box with an argument: exit %d, want 2", code)
	}
}
