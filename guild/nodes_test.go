package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type nodesStub struct {
	srv    *httptest.Server
	method string
	path   string
	bearer string
	body   string
}

func newNodesStub(t *testing.T, reply string, status int) *nodesStub {
	t.Helper()
	st := &nodesStub{}
	seen := func(w http.ResponseWriter, r *http.Request) {
		st.method = r.Method
		st.path = r.URL.Path
		st.bearer = r.Header.Get("Authorization")
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		st.body = string(buf[:n])
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /nodes", seen)
	mux.HandleFunc("POST /nodes/{id}/revoke", seen)
	st.srv = httptest.NewServer(mux)
	t.Cleanup(st.srv.Close)
	return st
}

func TestNodesListRenders(t *testing.T) {
	st := newNodesStub(t, `{
	  "member": "ada",
	  "nodes": [
	    {"node_id": "n_aaaa", "issued": "2025-06-01T12:00:00Z",
	     "last_seen": "2025-06-02T08:30:00Z"},
	    {"node_id": "n_bbbb", "issued": "2025-06-03T09:00:00Z"}
	  ],
	  "quota": 5
	}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, out, _ := execGuild(t, "nodes", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("nodes: exit %d", code)
	}
	if st.method != "GET" || st.path != "/nodes" {
		t.Fatalf("nodes hit %s %s", st.method, st.path)
	}
	if st.bearer != "Bearer mt_nodes_test" {
		t.Fatalf("nodes lost the Bearer: %q", st.bearer)
	}
	for _, want := range []string{
		"member: ada",
		"nodes:  2 of 5 live",
		"n_aaaa  issued 2025-06-01T12:00:00Z  last seen 2025-06-02T08:30:00Z",
		"n_bbbb  issued 2025-06-03T09:00:00Z  (never seen)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the list lacks %q:\n%s", want, out)
		}
	}
}

func TestNodesListEmpty(t *testing.T) {
	st := newNodesStub(t,
		`{"member": "ada", "nodes": [], "quota": 5}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, out, _ := execGuild(t, "nodes", "--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("nodes: exit %d", code)
	}
	if !strings.Contains(out, "none of 5") ||
		!strings.Contains(out, "guild attach") {
		t.Fatalf("the empty list lost its shape:\n%s", out)
	}
}

func TestNodesListJSON(t *testing.T) {
	reply := `{"member":"ada","nodes":[],"quota":5}`
	st := newNodesStub(t, reply, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, out, _ := execGuild(t, "nodes", "--json", "--hall", st.srv.URL)
	if code != 0 || strings.TrimSpace(out) != reply {
		t.Fatalf("--json: exit %d, output %s", code, out)
	}
}

func TestNodesRevokeVerb(t *testing.T) {
	st := newNodesStub(t,
		`{"status": "revoked", "node_id": "n_aaaa"}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, out, _ := execGuild(t, "nodes", "revoke", "n_aaaa",
		"--hall", st.srv.URL)
	if code != 0 {
		t.Fatalf("revoke: exit %d, output %s", code, out)
	}
	if st.method != "POST" || st.path != "/nodes/n_aaaa/revoke" {
		t.Fatalf("revoke hit %s %s", st.method, st.path)
	}
	if st.bearer != "Bearer mt_nodes_test" {
		t.Fatalf("revoke lost the Bearer: %q", st.bearer)
	}
	if !strings.Contains(out, "revoked n_aaaa") ||
		!strings.Contains(out, "guild attach") {
		t.Fatalf("the success line lost its shape:\n%s", out)
	}
}

func TestNodesRevokeRefusal(t *testing.T) {
	st := newNodesStub(t, "no such node on your account\n",
		http.StatusNotFound)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, _, errOut := execGuild(t, "nodes", "revoke", "n_ghost",
		"--hall", st.srv.URL)
	if code != 1 {
		t.Fatalf("refused revoke: exit %d, want 1", code)
	}
	if !strings.Contains(errOut, "no such node on your account") {
		t.Fatalf("the refusal lost the hall's sentence:\n%s", errOut)
	}
}

func TestNodesRevokeArgCount(t *testing.T) {
	st := newNodesStub(t, `{}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	if code, _, _ := execGuild(t, "nodes", "revoke",
		"--hall", st.srv.URL); code != 2 {
		t.Fatalf("revoke with no id exited %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "nodes", "revoke", "n_a", "n_b",
		"--hall", st.srv.URL); code != 2 {
		t.Fatalf("revoke with two ids exited %d, want 2", code)
	}
}

func TestNodesUnknownWord(t *testing.T) {
	st := newNodesStub(t, `{}`, http.StatusOK)
	t.Setenv("GUILD_TOKEN", "mt_nodes_test")

	code, _, errOut := execGuild(t, "nodes", "bogus",
		"--hall", st.srv.URL)
	if code != 2 {
		t.Fatalf("unknown word exited %d, want 2", code)
	}
	if !strings.Contains(errOut, "unknown command") ||
		!strings.Contains(errOut, "revoke") {
		t.Fatalf("the refusal does not name the valid set:\n%s", errOut)
	}
}
