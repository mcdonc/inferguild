package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/memberapi"
)

func decodeMemberList(t *testing.T, body string) memberapi.MembersView {
	t.Helper()
	var r memberapi.MembersView
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("the list is not JSON: %v (%s)", err, body)
	}
	return r
}

func rowOf(t *testing.T, r memberapi.MembersView, name string) (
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

// TestMemberListPinsReAdmissionProvenance pins the roster's
// newest-grant-wins semantics (#509): a member who joined through
// invitation A, was disabled, and re-admitted through invitation B
// carries B's word — the standing grant is the one the roster
// shows. The two-signature grant (sponsor and cosigner distinct)
// also pins the wire mapping end-to-end.
func TestMemberListPinsReAdmissionProvenance(t *testing.T) {
	ctx := context.Background()
	srv, led, memberTokens, _ := memberHall(t)
	adaToken := mustMemberToken(t, memberTokens, "ada")

	// cy joins through a self-executed invitation: the founder's
	// own word.
	invA := mintedInvitation(t, led, "cy", "inv_TESTCREW23")
	sc, body := memberDo(t, srv, adaToken, "POST",
		"/invite/"+invA.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("first redeem: %d %s, want 201", sc, body)
	}
	// The disable marks cy: the redeem minted a member token, so
	// the sweep has a credential to take and the mark lands.
	if _, _, _, _, err := led.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}

	// zed drafts an invitation for cy and bob cosigns: a
	// two-signature row with a word distinct from the founder's.
	// Both need member rows — the attestation's foreign keys.
	for _, m := range []string{"zed", "bob"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	draft, err := led.DraftInvitation(ctx, "cy", "cy@example.com",
		"a second word", "zed")
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := led.CosignInvitation(ctx, draft.ID, "bob"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := led.MintInvitation(ctx, draft.ID, "inv_TESTCREW24",
		time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	// The redeem re-admits cy and grants the second invitation.
	sc, body = memberDo(t, srv, adaToken, "POST",
		"/invite/inv_TESTCREW24/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("second redeem: %d %s, want 201", sc, body)
	}

	sc, body = memberDo(t, srv, adaToken, "GET", "/members", "")
	if sc != http.StatusOK {
		t.Fatalf("list: %d %s, want 200", sc, body)
	}
	r := decodeMemberList(t, body)
	if sp, cs := rowOf(t, r, "cy"); sp != "zed" || cs != "bob" {
		t.Fatalf("cy's word = %q and %q, want the newest grant's "+
			"zed and bob", sp, cs)
	}
}
