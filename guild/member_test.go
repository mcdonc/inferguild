package main

// The token verbs' founder halves' tests (#191): --member routes
// the mint to POST /members/{name}/tokens with the founder's
// Bearer, the member+label pair routes the revoke to
// /members/{name}/tokens/revoke, and a half pair (a member with no
// label) is a usage refusal. The hall-side halves — the gate, the
// store — are pinned in the guildhall package.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// tokenStub boots a capture server over the founder token routes
// and records the last call's path, body, and Bearer.
type tokenStub struct {
	srv    *httptest.Server
	path   string
	body   string
	bearer string
}

// newTokenStub answers the founder routes with reply at status.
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

// TestTokenIssueForMember pins the founder's mint: the label and
// the path name the target, the founder key rides the header, and
// the token prints once.
func TestTokenIssueForMember(t *testing.T) {
	st := newTokenStub(t,
		`{"member":"ada","label":"laptop-openai","token":"st_test"}`,
		http.StatusCreated)
	t.Setenv("GUILD_KEY", "mk_founder_test")

	out := captureVerb(t, func() int {
		return runTokenIssue([]string{
			"--member", "ada", "--label", "laptop-openai",
			"--hall", st.srv.URL,
		})
	})
	if out.code != 0 || !strings.Contains(out.exit, "st_test") {
		t.Fatalf("founder mint: exit %d, output %s", out.code, out.exit)
	}
	if st.path != "/members/ada/tokens" {
		t.Fatalf("founder mint hit %s", st.path)
	}
	if st.bearer != "Bearer mk_founder_test" {
		t.Fatalf("founder mint lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(st.body, "laptop-openai") {
		t.Fatalf("founder mint body lost the label: %s", st.body)
	}
}

// TestTokenRevokePair pins the founder's revoke: the pair rides
// the path and the label lands in the body.
func TestTokenRevokePair(t *testing.T) {
	st := newTokenStub(t,
		`{"status":"revoked","revoked":2,"member":"ada","label":"phone"}`,
		http.StatusOK)
	t.Setenv("GUILD_KEY", "mk_founder_test")

	out := captureVerb(t, func() int {
		return runTokenRevoke([]string{
			"ada", "phone", "--hall", st.srv.URL,
		})
	})
	if out.code != 0 || !strings.Contains(out.exit, "2") {
		t.Fatalf("founder revoke: exit %d, output %s", out.code, out.exit)
	}
	if st.path != "/members/ada/tokens/revoke" {
		t.Fatalf("founder revoke hit %s", st.path)
	}
	if st.bearer != "Bearer mk_founder_test" {
		t.Fatalf("founder revoke lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(st.body, "phone") {
		t.Fatalf("founder revoke body lost the label: %s", st.body)
	}
	// A half pair — a member with no label — is a usage refusal.
	if code := runTokenRevoke([]string{
		"ada", "--hall", st.srv.URL,
	}); code != 2 {
		t.Fatalf("half-pair revoke exited %d, want 2", code)
	}
}
