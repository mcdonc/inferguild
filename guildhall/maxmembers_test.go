package main

// The member cap (#280) end to end: the draft gate binds everyone,
// the founder included; the two mint doors refuse a growth at the
// cap and keep the code live; a disable frees the slot; the
// re-admission at a full guild refuses; and the tab's invite badge
// says the API's word while the cosign badge stands untouched.

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/foyer"
	"github.com/mcdonc/inferguild/internal/invite"
	"github.com/mcdonc/inferguild/internal/ledger"
)

// capHall wires the whole invitation world over a fresh ledger: the
// invitation surface, the member routes, and the signup page — with
// ledger-backed member tokens, because the disable sweep reads the
// ledger's credential tables and the cap reads the ledger's member
// rows. founder and members are seeded with member tokens; the
// tenure limits are the generous ones (10% of a young guild), and
// the cap under test rides both surfaces.
func capHall(
	t *testing.T, maxMembers int, founder string, members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	t.Helper()
	led, err := ledger.Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	names := append([]string{founder}, members...)
	keyBy := map[string]string{}
	for _, m := range names {
		if err := led.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	// The tenure gate is a percentage of the hall's lifetime, and
	// the fixture's members are born microseconds after the ledger
	// opened — wait the setup window out the way inviteHall does,
	// so the badge test's cosign leg is deterministic.
	genesis, err := led.Genesis()
	if err != nil {
		t.Fatalf("Genesis: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tenured := true
		for _, m := range names {
			joined, _, _, err := led.MemberFacts(m)
			if err != nil {
				t.Fatalf("MemberFacts(%s): %v", m, err)
			}
			if time.Since(joined) <
				invite.Threshold(10, time.Since(genesis), 0) {
				tenured = false
				break
			}
		}
		if tenured {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the fixture's members never cleared the 10% gate")
		}
		time.Sleep(2 * time.Millisecond)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	isurf := &inviteSurface{
		memberTokens: memberTokens, led: led, base: "http://hall.example",
		guild: "Longhall",
		limits: invite.Limits{
			SponsorPct: 10, CosignerPct: 10, MaxMembers: maxMembers,
		},
		founder: founder, mailOff: "--smtp-addr",
		log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led),
		Signup:       signupOf(isurf),
	}, "")
	msurf := memberWiringOf(memberTokens, apiKeys, led,
		founder, -100, isurf.badgesOf, maxMembers, log)
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keyBy
}

// TestMaxMembersDraftRefusedAtCap pins the draft gate: at the cap
// no new draft is offered, and the founder is bound — the cap is a
// capacity rule, not a trust rule. The refusal is the rulebook's
// sentence at 403, and nothing is written.
func TestMaxMembersDraftRefusedAtCap(t *testing.T) {
	srv, led, keyBy := capHall(t, 2, "founder", "ada")
	if n, err := led.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount = %d, %v; want 2", n, err)
	}
	for _, who := range []string{"founder", "ada"} {
		sc, body := inviteDo(t, srv, keyBy[who], "POST", "/invitations",
			`{"invitee":"cy","email":"cy@example.com",`+
				`"reason":"climbing partner"}`)
		if sc != http.StatusForbidden ||
			!strings.Contains(body, "closed at 2 members") {
			t.Errorf("%s draft at the cap: %d %s", who, sc, body)
		}
	}
	if inv, err := led.Invitations(); err != nil || len(inv) != 0 {
		t.Errorf("the refused drafts wrote rows: %+v, %v", inv, err)
	}
}

// TestMaxMembersDraftPassesBelowCap pins the other side: below the
// cap the draft lands as it always did — the founder's
// self-execution included.
func TestMaxMembersDraftPassesBelowCap(t *testing.T) {
	srv, led, keyBy := capHall(t, 3, "founder", "ada")
	sc, body := inviteDo(t, srv, keyBy["founder"], "POST", "/invitations",
		`{"invitee":"cy","email":"cy@example.com",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusCreated {
		t.Fatalf("draft below the cap: %d %s", sc, body)
	}
	if inv, err := led.Invitations(); err != nil || len(inv) != 1 ||
		inv[0].Status != ledger.StatusMinted {
		t.Fatalf("the founder's draft did not self-execute: %+v, %v",
			inv, err)
	}
}

// TestMaxMembersRedeemRefusedAtCap pins the redemption backstop: a
// code minted before the cap was hit refuses at the cap with the
// rulebook's sentence, the code is not burned, and a slot opening
// lets the same code through.
func TestMaxMembersRedeemRefusedAtCap(t *testing.T) {
	srv, led, _ := capHall(t, 2, "founder", "ada")
	inv := mintedInvitation(t, led, "cy", "inv_REDEEMCAP2")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusConflict ||
		!strings.Contains(body, "closed at 2 members") {
		t.Fatalf("redeem at the cap: %d %s", sc, body)
	}
	// The code is not burned: still minted, still unspent.
	back, err := led.InvitationByCode(inv.Code)
	if err != nil || back == nil || back.Status != ledger.StatusMinted ||
		back.GrantedAt != "" {
		t.Fatalf("the refused code changed: %+v, %v", back, err)
	}
	// A disable frees a slot — and the same code lands.
	mt, ak, nt, err := led.DisableMember("ada")
	if err != nil || mt+ak+nt == 0 {
		t.Fatalf("DisableMember(ada): %d %d %d, %v", mt, ak, nt, err)
	}
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("redeem after the slot opened: %d %s", sc, body)
	}
	if n, err := led.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after cy joined = %d, %v; want 2", n, err)
	}
}

// TestMaxMembersReEnableAtFullRefused pins the re-admission rule:
// a disabled member comes back through a fresh invitation, and the
// cap refuses the re-admission at a full guild — the code stays
// live, and when a slot opens the re-admission lands and clears the
// mark.
func TestMaxMembersReEnableAtFullRefused(t *testing.T) {
	srv, led, _ := capHall(t, 2, "founder", "bob", "ada")
	if _, _, _, err := led.DisableMember("ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	if n, err := led.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount = %d, %v; want 2", n, err)
	}
	inv := mintedInvitation(t, led, "ada", "inv_REENABLE23")

	// The re-admission would grow the guild at the cap: refused,
	// and the code is not burned.
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusConflict ||
		!strings.Contains(body, "closed at 2 members") {
		t.Fatalf("re-enable at the full guild: %d %s", sc, body)
	}
	// A slot opens: bob steps aside, and ada's live code lands —
	// the re-admission clears the mark.
	if _, _, _, err := led.DisableMember("bob"); err != nil {
		t.Fatalf("DisableMember(bob): %v", err)
	}
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusCreated {
		t.Fatalf("re-enable after the slot opened: %d %s", sc, body)
	}
	if grows, err := led.AdmitGrowth("ada"); err != nil || grows {
		t.Fatalf("AdmitGrowth(re-admitted ada) = %t, %v; want false",
			grows, err)
	}
}

// TestMaxMembersCountedRedeemPasses pins the growth rule's other
// side: a redemption for a member who already counts grows nothing
// and passes even at the cap — the gate refuses growth, not the
// minting of a token for a standing member.
func TestMaxMembersCountedRedeemPasses(t *testing.T) {
	srv, led, _ := capHall(t, 2, "founder", "ada")
	inv := mintedInvitation(t, led, "ada", "inv_REDEEM2345")
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusCreated {
		t.Fatalf("counted member's redeem at the cap: %d %s", sc, body)
	}
	if n, err := led.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after the re-mint = %d, %v; want 2", n, err)
	}
}

// TestMaxMembersSignupDoor pins the browser door: the signup page's
// mint runs the same cap and answers its own register — the JSON
// door answers the rulebook's sentence — and neither burns the
// code. The refusals mint nothing.
func TestMaxMembersSignupDoor(t *testing.T) {
	srv, led, _ := capHall(t, 2, "founder", "ada")
	inv := mintedInvitation(t, led, "cy", "inv_FULLCAP234")

	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+inv.Code, "name=cy&agree=yes")
	if sc != http.StatusConflict ||
		!strings.Contains(page, "the guild is full") {
		t.Fatalf("signup at the cap: %d %s", sc, page)
	}
	back, err := led.InvitationByCode(inv.Code)
	if err != nil || back == nil || back.Status != ledger.StatusMinted ||
		back.GrantedAt != "" {
		t.Fatalf("the refused code changed: %+v, %v", back, err)
	}
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusConflict ||
		!strings.Contains(body, "closed at 2 members") {
		t.Fatalf("redeem at the cap: %d %s", sc, body)
	}
	// A refusal minted nothing: the box and the two seeded members
	// are the whole ledger.
	if members, err := led.Members(); err != nil || len(members) != 3 {
		t.Errorf("members after the refusals: %+v, %v", members, err)
	}
}

// TestMaxMembersCosignProceeds pins the issue's decision: refusing
// at the draft is the clean gate, and cosigning an existing draft
// may proceed past the cap — the redemption backstop catches
// overflow.
func TestMaxMembersCosignProceeds(t *testing.T) {
	srv, led, keyBy := capHall(t, 2, "founder", "ada")
	draft, err := led.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	sc, body := inviteDo(t, srv, keyBy["founder"], "POST",
		"/invitations/"+strconv.FormatInt(draft.ID, 10)+"/cosign", "")
	if sc != http.StatusOK {
		t.Fatalf("cosign at the cap: %d %s", sc, body)
	}
	back, err := led.Invitation(draft.ID)
	if err != nil || back == nil || back.Status != ledger.StatusMinted ||
		back.Code == "" {
		t.Fatalf("the cosign did not mint: %+v, %v", back, err)
	}
}

// TestMaxMembersBadge pins the tab's invite badge: a full guild
// offers no draft to anyone, the badge says the API's word, and the
// cosign badge is untouched by the cap.
func TestMaxMembersBadge(t *testing.T) {
	srv, _, keyBy := capHall(t, 2, "founder", "ada")
	sc, body := memberDo(t, srv, keyBy["ada"], "GET", "/account/tab", "")
	if sc != http.StatusOK {
		t.Fatalf("tab: %d %s", sc, body)
	}
	var tab struct {
		Invitations *struct {
			CanInvite bool   `json:"can_invite"`
			CanCosign bool   `json:"can_cosign"`
			NotInvite string `json:"not_invite"`
		} `json:"invitations"`
	}
	if err := json.Unmarshal([]byte(body), &tab); err != nil {
		t.Fatalf("decode tab: %v", err)
	}
	if tab.Invitations == nil {
		t.Fatal("the tab carries no invitations section")
	}
	if tab.Invitations.CanInvite ||
		!strings.Contains(tab.Invitations.NotInvite, "closed at 2 members") {
		t.Errorf("invite badge at the cap: %+v", tab.Invitations)
	}
	if !tab.Invitations.CanCosign {
		t.Errorf("the cosign badge must stand past the cap: %+v",
			tab.Invitations)
	}
}
