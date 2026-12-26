package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type tokenStub struct {
	srv    *httptest.Server
	path   string
	body   string
	bearer string
}

func newTokenStub(t *testing.T, reply string, status int) *tokenStub {
	t.Helper()
	st := &tokenStub{}
	seen := func(w http.ResponseWriter, r *http.Request) {
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		st.body = string(buf[:n])
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /members/{name}/tokens", seen)
	mux.HandleFunc("POST /members/{name}/tokens/revoke", seen)
	mux.HandleFunc("POST /tokens", seen)
	mux.HandleFunc("POST /tokens/revoke", seen)
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestIssueForMember(t *testing.T) {
	st := newTokenStub(t,
		`{"member":"ada","label":"laptop-openai","token":"sk_test"}`,
		http.StatusCreated)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, errOut := execGuild(t, "issue", "--member", "ada",
		"--label", "laptop-openai", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "sk_test") {
		t.Fatalf("founder mint: exit %d, output %s", code, out)
	}
	if !strings.Contains(errOut, "shown once") ||
		!strings.Contains(errOut, "store it now") ||
		!strings.Contains(errOut, "guild revoke ada laptop-openai") {
		t.Errorf("founder mint lost the notice:\n%s", errOut)
	}
	if strings.Contains(errOut, "level=") {
		t.Errorf("the notice is still a log record:\n%s", errOut)
	}
	if st.path != "/members/ada/tokens" {
		t.Fatalf("founder mint hit %s", st.path)
	}
	if st.bearer != "Bearer mt_founder_test" {
		t.Fatalf("founder mint lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(st.body, "laptop-openai") {
		t.Fatalf("founder mint body lost the label: %s", st.body)
	}
}

func TestIssueOwnMember(t *testing.T) {
	st := newTokenStub(t,
		`{"member":"ada","label":"laptop-openai","token":"sk_test"}`,
		http.StatusCreated)
	t.Setenv("GUILD_TOKEN", "mt_member_test")

	code, out, errOut := execGuild(t, "issue",
		"--label", "laptop-openai", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("own mint: exit %d, stderr %s", code, errOut)
	}
	if out != "sk_test\n" {
		t.Errorf("stdout = %q; the key is the only thing on it", out)
	}
	if !strings.Contains(errOut, "shown once") ||
		!strings.Contains(errOut, "store it now") ||
		!strings.Contains(errOut, "if it leaks: guild revoke\n") {
		t.Errorf("own mint lost the generic revoke hint:\n%s", errOut)
	}
	if strings.Contains(errOut, "revoke ada") {
		t.Errorf("own mint points at the founder's revoke:\n%s", errOut)
	}
	if strings.Contains(errOut, "level=") {
		t.Errorf("the notice is still a log record:\n%s", errOut)
	}
}

func TestIssueForMemberOmittingMember(t *testing.T) {
	st := newTokenStub(t,
		`{"label":"laptop-openai","token":"sk_test"}`,
		http.StatusCreated)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, errOut := execGuild(t, "issue", "--member", "ada",
		"--label", "laptop-openai", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "sk_test") {
		t.Fatalf("founder mint: exit %d, output %s", code, out)
	}
	if !strings.Contains(errOut, "guild revoke ada laptop-openai") {
		t.Errorf("the hint lost the flag's member:\n%s", errOut)
	}
}

func TestRevokePair(t *testing.T) {
	st := newTokenStub(t,
		`{"status":"revoked","revoked":2,"member":"ada","label":"phone"}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_founder_test")

	code, out, _ := execGuild(t, "revoke", "ada", "phone", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "2") {
		t.Fatalf("founder revoke: exit %d, output %s", code, out)
	}
	if st.path != "/members/ada/tokens/revoke" {
		t.Fatalf("founder revoke hit %s", st.path)
	}
	if st.bearer != "Bearer mt_founder_test" {
		t.Fatalf("founder revoke lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(st.body, "phone") {
		t.Fatalf("founder revoke body lost the label: %s", st.body)
	}

	if code, _, _ := execGuild(t, "revoke",
		"ada", "--hall", st.srv.URL,
	); code != 2 {
		t.Fatalf("half-pair revoke exited %d, want 2", code)
	}
}
