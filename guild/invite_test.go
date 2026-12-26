package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type inviteStub struct {
	srv    *httptest.Server
	method string
	path   string
	body   string
	bearer string
}

func newInviteStub(t *testing.T, reply string, status int) *inviteStub {
	t.Helper()
	st := &inviteStub{}
	mux := http.NewServeMux()
	seen := func(w http.ResponseWriter, r *http.Request) {
		st.method, st.path = r.Method, r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		st.body = string(buf[:n])
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}
	mux.HandleFunc("POST /invitations", seen)
	mux.HandleFunc("POST /invitations/{id}/cosign", seen)
	mux.HandleFunc("GET /invitations", seen)
	mux.HandleFunc("GET /invitations/pending", seen)
	mux.HandleFunc("GET /invitations/{id}", seen)
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestInviteDraftPostsAttestation(t *testing.T) {
	st := newInviteStub(t,
		`{"status":"drafted","invitee":"cy"}`, http.StatusCreated)
	t.Setenv("GUILD_TOKEN", "mt_ada_test")

	code, out, _ := execGuild(t, "invite", "draft", "--to", "cy@example.com",
		"--name", "cy", "--reason", "climbing partner",
		"--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "drafted") {
		t.Fatalf("draft: exit %d, output %s", code, out)
	}
	if st.bearer != "Bearer mt_ada_test" {
		t.Fatalf("draft lost the member token: %q", st.bearer)
	}
	for _, field := range []string{
		"cy@example.com", "cy", "climbing partner",
	} {
		if !strings.Contains(st.body, field) {
			t.Fatalf("draft body lost %q: %s", field, st.body)
		}
	}

	if code, _, _ := execGuild(t, "invite", "draft",
		"--to", "cy@example.com", "--name", "cy", "--hall", st.srv.URL,
	); code != 2 {
		t.Fatalf("reasonless draft exited %d, want 2", code)
	}
}

func TestInviteCosignShowList(t *testing.T) {
	st := newInviteStub(t, `{"code":"inv_ABC123DEFG"}`,
		http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_ada_test")

	code, out, _ := execGuild(t, "invite", "cosign", "1", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "inv_") {
		t.Fatalf("cosign: exit %d, output %s", code, out)
	}
	if st.method != http.MethodPost || st.path != "/invitations/1/cosign" {
		t.Fatalf("cosign hit %s %s", st.method, st.path)
	}

	code, out, _ = execGuild(t, "invite", "show", "1", "--hall", st.srv.URL)
	if code != 0 || !strings.Contains(out, "inv_") {
		t.Fatalf("show: exit %d, output %s", code, out)
	}
	if st.method != http.MethodGet || st.path != "/invitations/1" {
		t.Fatalf("show hit %s %s", st.method, st.path)
	}

	code, out, _ = execGuild(t, "invite", "list", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("list: exit %d, output %s", code, out)
	}
	if st.method != http.MethodGet || st.path != "/invitations" {
		t.Fatalf("list hit %s %s", st.method, st.path)
	}
}

func TestInvitePending(t *testing.T) {
	st := newInviteStub(t, `[]`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_ada_test")

	code, out, _ := execGuild(t, "invite", "pending", "--hall", st.srv.URL)
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("pending: exit %d, output %s", code, out)
	}
	if st.method != http.MethodGet || st.path != "/invitations/pending" {
		t.Fatalf("pending hit %s %s", st.method, st.path)
	}
	if st.bearer != "Bearer mt_ada_test" {
		t.Fatalf("pending lost the member token: %q", st.bearer)
	}

	if code, _, _ := execGuild(t, "invite", "pending", "1",
		"--hall", st.srv.URL); code != 2 {
		t.Fatalf("pending with an argument exited %d, want 2", code)
	}
}

func TestInviteRefusalKeepsSentence(t *testing.T) {
	st := newInviteStub(t, "tenure: the guild is too young",
		http.StatusForbidden)
	t.Setenv("GUILD_TOKEN", "mt_ada_test")

	code, _, errOut := execGuild(t, "invite", "draft", "--to", "x@y.io",
		"--name", "x", "--reason", "why", "--hall", st.srv.URL)
	if code != 1 || !strings.Contains(errOut, "tenure") {
		t.Fatalf("refused draft: exit %d, stderr %s", code, errOut)
	}
}

func TestInviteBareRefuses(t *testing.T) {
	if code, _, _ := execGuild(t, "invite"); code != 2 {
		t.Fatalf("bare invite exited %d, want 2", code)
	}
}
