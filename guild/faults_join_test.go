package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// joinHall answers the join flow's two routes: the attestation read
// and the redeem mint.
type joinHall struct {
	srv *httptest.Server
}

func (j *joinHall) URL() string { return j.srv.URL }

func (j *joinHall) kill() { j.srv.Close() }

func joinStub(
	t *testing.T, att string, attStatus int,
	redeem string, redeemStatus int,
) *joinHall {
	t.Helper()
	mux := http.NewServeMux()
	seen := func(reply string, status int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(reply))
		}
	}
	mux.HandleFunc("GET /invite/{code}", seen(att, attStatus))
	mux.HandleFunc("POST /invite/{code}/redeem", seen(redeem, redeemStatus))
	j := &joinHall{srv: httptest.NewServer(mux)}
	t.Cleanup(j.kill)
	return j
}

func TestJoinFaults(t *testing.T) {
	clearBareEnv(t)
	// No code: a usage error.
	if code, _, _ := execGuild(t, "join"); code != 2 {
		t.Fatalf("join no code: exit %d, want 2", code)
	}
	// A broken member config refuses before the call.
	cfg := writeMemberConfig(t, "bogus_key: 1\n")
	if code, _, _ := execGuild(t, "join", "inv_X",
		"--config", cfg); code != 2 {
		t.Fatalf("join bad config: exit %d, want 2", code)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	attOK := `{"invitee":"cy","email":"cy@example.com","sponsor":"ada",
		"cosigner":"bea","reason":"climbing partner",
		"expires":"2026-12-31"}`
	// The attestation read fails.
	st := joinStub(t, attOK, http.StatusOK, "{}", http.StatusCreated)
	code, _, errOut := execGuildStdin(t, "", "join", "inv_X",
		"--hall", st.URL())
	if code != 0 {
		t.Fatalf("join happy: exit %d, want 0 (%s)", code, errOut)
	}
	// The name mismatch refuses the mint.
	code, _, errOut = execGuildStdin(t, "",
		"join", "inv_X", "--name", "not-cy", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join name mismatch: exit %d (%s)", code, errOut)
	}
	// A typed display name equal to the invitee passes the gate.
	st = joinStub(t, attOK, http.StatusOK, "{}", http.StatusCreated)
	code, _, errOut = execGuildStdin(t, "cy\n",
		"join", "inv_X", "--hall", st.URL())
	if code != 0 {
		t.Fatalf("join piped name: exit %d (%s)", code, errOut)
	}
	// The attestation call fails on the wire.
	st = joinStub(t, "no", http.StatusOK, "{}", http.StatusCreated)
	st.kill()
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join unreachable: exit %d, want 1", code)
	}
	// The attestation is refused.
	st = joinStub(t, "spent", http.StatusForbidden, "{}", http.StatusCreated)
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join refused: exit %d, want 1", code)
	}
	// The attestation is not JSON.
	st = joinStub(t, "not json", http.StatusOK, "{}", http.StatusCreated)
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join corrupt attestation: exit %d, want 1", code)
	}
	// The redeem call fails on the wire.
	st = joinStub(t, attOK, http.StatusOK, "{}", http.StatusCreated)
	st.kill()
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join redeem unreachable: exit %d, want 1", code)
	}
	// The redeem is refused.
	st = joinStub(t, attOK, http.StatusOK, "no", http.StatusConflict)
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join redeem refused: exit %d, want 1", code)
	}
	// The redeem reply is corrupt.
	st = joinStub(t, attOK, http.StatusOK, "not json", http.StatusCreated)
	code, _, _ = execGuild(t, "join", "inv_X", "--hall", st.URL())
	if code != 1 {
		t.Fatalf("join corrupt redeem: exit %d, want 1", code)
	}
	// The attestation's vouched-by line names the cosigner.
	st = joinStub(t, attOK, http.StatusOK, `{"member":"cy","token":"t"}`,
		http.StatusCreated)
	_, out, _ := execGuildStdin(t, "", "join", "inv_X", "--hall", st.URL())
	if !strings.Contains(out, "ada and bea") {
		t.Fatalf("join cosigner line missing: %q", out)
	}
}

func TestInviteFaults(t *testing.T) {
	clearBareEnv(t)
	t.Setenv("GUILD_TOKEN", "mt_ada")
	// The draft's shape: missing flags, stray args.
	if code, _, _ := execGuild(t, "invite", "draft", "--to",
		"x@example.com", "--name", "x"); code != 2 {
		t.Fatalf("draft missing reason: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "invite", "draft", "--to",
		"x@example.com", "--name", "x", "--reason", "r",
		"stray"); code != 2 {
		t.Fatalf("draft stray arg: exit %d, want 2", code)
	}
	// The member token is missing.
	t.Setenv("GUILD_TOKEN", "")
	cfg := writeMemberConfig(t, "tokenfile: /nonexistent.tok\n")
	if code, _, _ := execGuild(t, "invite", "draft", "--to",
		"x@example.com", "--name", "x", "--reason", "r",
		"--config", cfg); code != 2 {
		t.Fatalf("draft missing token: exit %d, want 2", code)
	}
	t.Setenv("GUILD_TOKEN", "mt_ada")
	st := newInviteStub(t, "{}", http.StatusCreated)
	// The wire fails.
	url := st.srv.URL
	st.srv.Close()
	if code, _, _ := execGuild(t, "invite", "draft", "--to",
		"x@example.com", "--name", "x", "--reason", "r",
		"--hall", url); code != 1 {
		t.Fatalf("draft unreachable: exit %d, want 1", code)
	}
	// The draft's answer is corrupt.
	st = newInviteStub(t, "not json", http.StatusCreated)
	if code, _, _ := execGuild(t, "invite", "draft", "--to",
		"x@example.com", "--name", "x", "--reason", "r",
		"--hall", st.srv.URL); code != 1 {
		t.Fatalf("draft corrupt: exit %d, want 1", code)
	}
	// The cosign's shape.
	if code, _, _ := execGuild(t, "invite", "cosign"); code != 2 {
		t.Fatalf("cosign no id: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "invite", "cosign", "i1",
		"extra"); code != 2 {
		t.Fatalf("cosign stray arg: exit %d, want 2", code)
	}
	// The show's shape.
	if code, _, _ := execGuild(t, "invite", "show"); code != 2 {
		t.Fatalf("show no id: exit %d, want 2", code)
	}
	// The list verbs' shape and wire faults.
	if code, _, _ := execGuild(t, "invite", "list",
		"stray"); code != 2 {
		t.Fatalf("list stray arg: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "invite", "pending",
		"stray"); code != 2 {
		t.Fatalf("pending stray arg: exit %d, want 2", code)
	}
	// The member token is missing for the list verbs too.
	t.Setenv("GUILD_TOKEN", "")
	if code, _, _ := execGuild(t, "invite", "list",
		"--config", cfg); code != 2 {
		t.Fatalf("list bad config: exit %d, want 2", code)
	}
	if code, _, _ := execGuild(t, "invite", "pending",
		"--config", cfg); code != 2 {
		t.Fatalf("pending bad config: exit %d, want 2", code)
	}
	// The list call fails on the wire.
	t.Setenv("GUILD_TOKEN", "mt_ada")
	st = newInviteStub(t, "[]", http.StatusOK)
	url = st.srv.URL
	st.srv.Close()
	if code, _, _ := execGuild(t, "invite", "list",
		"--hall", url); code != 1 {
		t.Fatalf("list unreachable: exit %d, want 1", code)
	}
	// The cosign wire fails.
	if code, _, _ := execGuild(t, "invite", "cosign", "i1",
		"--hall", url); code != 1 {
		t.Fatalf("cosign unreachable: exit %d, want 1", code)
	}
	// The show wire fails.
	if code, _, _ := execGuild(t, "invite", "show", "i1",
		"--hall", url); code != 1 {
		t.Fatalf("show unreachable: exit %d, want 1", code)
	}
	// The member token is missing for the show verb too.
	t.Setenv("GUILD_TOKEN", "")
	if code, _, _ := execGuild(t, "invite", "show", "i1",
		"--config", cfg); code != 2 {
		t.Fatalf("show bad config: exit %d, want 2", code)
	}
}
