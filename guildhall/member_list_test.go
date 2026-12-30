package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func decodeMemberList(t *testing.T, body string) memberListReply {
	t.Helper()
	var r memberListReply
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("the list is not JSON: %v (%s)", err, body)
	}
	return r
}

func rowOf(t *testing.T, r memberListReply, name string) (
	sponsor, cosigner string,
) {
	t.Helper()
	for _, m := range r.Members {
		if m.Name == name {
			return m.Sponsor, m.Cosigner
		}
	}
	t.Fatalf("the roster lacks %s: %+v", name, r.Members)
	return "", ""
}

// TestMemberListRendersTheRoster pins GET /members (#509): every
// member reads the roster, a row carries the name and the
// invitation's word, a member the chain never vouched in carries no
// word, and the common box stays out.
func TestMemberListRendersTheRoster(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	// cy joins through a self-executed invitation: the founder's
	// own word, sponsor and cosigner the same name.
	inv := mintedInvitation(t, led, "cy", "inv_TESTCREW23")
	sc, body := memberDo(t, srv, adaToken, "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("redeem: %d %s, want 201", sc, body)
	}
	// zed holds a member row with no attested invitation.
	if err := led.EnsureMember(ctx, "zed"); err != nil {
		t.Fatalf("EnsureMember(zed): %v", err)
	}

	sc, _ = memberDo(t, srv, "", "GET", "/members", "")
	if sc != http.StatusUnauthorized {
		t.Fatalf("GET /members without a token: %d, want 401", sc)
	}

	sc, body = memberDo(t, srv, adaToken, "GET", "/members", "")
	if sc != http.StatusOK {
		t.Fatalf("list: %d %s, want 200", sc, body)
	}
	if strings.Contains(body, "common-box") {
		t.Fatalf("the roster carries the common box: %s", body)
	}
	r := decodeMemberList(t, body)
	for _, name := range []string{"ada", "cy", "founder", "zed"} {
		rowOf(t, r, name)
	}
	if sp, cs := rowOf(t, r, "cy"); sp != "founder" || cs != "founder" {
		t.Fatalf("cy's word = %q and %q, want the founder's own", sp, cs)
	}
	if sp, cs := rowOf(t, r, "ada"); sp != "" || cs != "" {
		t.Fatalf("ada grew a word: %q and %q", sp, cs)
	}
	if sp, cs := rowOf(t, r, "zed"); sp != "" || cs != "" {
		t.Fatalf("zed grew a word: %q and %q", sp, cs)
	}
	// The row carries no address, email, groats, or standing: the
	// wire shape is name and word, and nothing else.
	if strings.Contains(body, "email") || strings.Contains(body, "address") ||
		strings.Contains(body, "groats") || strings.Contains(body, "balance") {
		t.Fatalf("the roster carries more than name and word: %s", body)
	}
}
