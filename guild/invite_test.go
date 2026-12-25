package main

// The invitation verbs' client tests (#191, ported from the
// guildhall CLI's loop test): the verbs drive the hall's
// invitation API with the member token on the Authorization header,
// post the draft's attested fields, print the attestation JSON,
// and refuse with the API's sentence. The server halves — the
// two-signature gate, the mint, the mail — are pinned in the
// guildhall package.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// inviteStub boots a capture server over the invitation routes and
// records the last call's method, path, body, and Bearer.
type inviteStub struct {
	srv    *httptest.Server
	method string
	path   string
	body   string
	bearer string
}

// newInviteStub answers every invitation route with reply at
// status.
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

// TestInviteDraftPostsAttestation pins the draft: --to, --name, and
// --reason land in the posted JSON, the member token rides the
// header, and the attestation prints on stdout.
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
	// A missing field is a usage error before any request.
	if code, _, _ := execGuild(t, "invite", "draft",
		"--to", "cy@example.com", "--name", "cy", "--hall", st.srv.URL,
	); code != 2 {
		t.Fatalf("reasonless draft exited %d, want 2", code)
	}
}

// TestInviteCosignShowList pins the other verbs' paths: cosign
// posts the second signature, show reads one attestation, and list
// reads the chain.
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

// TestInvitePending pins the queue verb (#321): the call is a GET
// on /invitations/pending with the member token, and the hall's
// JSON array prints on stdout as-is.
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

	// The queue takes no argument: an id is a usage error.
	if code, _, _ := execGuild(t, "invite", "pending", "1",
		"--hall", st.srv.URL); code != 2 {
		t.Fatalf("pending with an argument exited %d, want 2", code)
	}
}

// TestInviteRefusalKeepsSentence pins the refusal: the API's 403
// sentence reaches stderr and the verb exits 1.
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

// TestInviteBareRefuses pins the dispatch: a bare `guild invite`
// exits 2 before any request (the keyless memberToken path is the
// shared plumbing's, not this verb's).
func TestInviteBareRefuses(t *testing.T) {
	if code, _, _ := execGuild(t, "invite"); code != 2 {
		t.Fatalf("bare invite exited %d, want 2", code)
	}
}
