package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type membersStub struct {
	srv    *httptest.Server
	method string
	path   string
	bearer string
}

func newMembersStub(t *testing.T, reply string, status int) *membersStub {
	t.Helper()
	st := &membersStub{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /members", func(
		w http.ResponseWriter, r *http.Request,
	) {
		st.method = r.Method
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	})
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestMembersListRenders(t *testing.T) {
	st := newMembersStub(t, `{
	  "members": [
	    {"name": "ada"},
	    {"name": "cy", "sponsor": "founder", "cosigner": "founder"},
	    {"name": "zed", "sponsor": "ada", "cosigner": "bob"}
	  ]
	}`, http.StatusOK)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, out, _ := execGuild(t, "members", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("members: exit %d", code)
	}
	if st.method != "GET" || st.path != "/members" {
		t.Fatalf("members hit %s %s", st.method, st.path)
	}
	if st.bearer != "Bearer mt_members_test" {
		t.Fatalf("members lost the Bearer: %q", st.bearer)
	}
	for _, want := range []string{
		"members:  3",
		"ada\tno attested invitation (founder mint or token issue)",
		"cy\tinvited by founder (the founder's own invitation)",
		"zed\tinvited by ada and bob",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the list lacks %q:\n%s", want, out)
		}
	}
}

func TestMembersListEmpty(t *testing.T) {
	st := newMembersStub(t, `{"members": []}`, http.StatusOK)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, out, _ := execGuild(t, "members", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("members: exit %d", code)
	}
	if !strings.Contains(out, "members:  none") {
		t.Fatalf("the empty list lost its sentence:\n%s", out)
	}
}

func TestMembersListJSON(t *testing.T) {
	reply := `{"members": [{"name": "ada"}]}`
	st := newMembersStub(t, reply, http.StatusOK)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, out, _ := execGuild(t, "members", "--json", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("members --json: exit %d", code)
	}
	if strings.TrimSpace(out) != reply {
		t.Fatalf("members --json printed %q, want the verbatim body", out)
	}
}

func TestMembersListRefusesAMalformedAnswer(t *testing.T) {
	st := newMembersStub(t, `not json`, http.StatusOK)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, _, errOut := execGuild(t, "members", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("members: exit %d, want 1", code)
	}
	if !strings.Contains(errOut, "not a list") {
		t.Fatalf("the refusal lost its sentence: %s", errOut)
	}
}

func TestMembersListRefusesAnInvalidToken(t *testing.T) {
	st := newMembersStub(t, `{}`, http.StatusUnauthorized)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, _, errOut := execGuild(t, "members", "--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("members: exit %d, want 1", code)
	}
	if !strings.Contains(errOut, "refused") {
		t.Fatalf("the refusal lost its sentence: %s", errOut)
	}
}

func TestMembersRefusesArguments(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GUILD_TOKEN", "mt_members_test")

	code, _, errOut := execGuild(t, "members", "extra")
	if code != 2 {
		t.Fatalf("members extra: exit %d, want 2", code)
	}
	if !strings.Contains(errOut, "unknown command") {
		t.Fatalf("the refusal lost its sentence: %s", errOut)
	}
}
