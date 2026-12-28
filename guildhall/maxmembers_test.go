package main

import (
	"context"
	"encoding/json"
	"errors"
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

func capHall(
	t *testing.T, maxMembers int, members ...string,
) (*httptest.Server, *ledger.Store, map[string]string) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	memberTokens := credstore.NewMemberTokens(led)
	apiKeys := credstore.NewAPIKeys(led)
	names := append([]string{"founder"}, members...)
	keyBy := map[string]string{}
	for _, m := range names {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
		k, err := memberTokens.Issue(ctx, m)
		if err != nil {
			t.Fatalf("Issue(%s): %v", m, err)
		}
		keyBy[m] = k
	}
	// The tenure gate is a percentage of the hall's lifetime, and
	// the fixture's members are born microseconds after the ledger
	// opened — wait the setup window out the way inviteHall does,
	// so the badge test's cosign leg is deterministic.
	genesis, err := led.Genesis(ctx)
	if err != nil {
		t.Fatalf("Genesis: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		tenured := true
		for _, m := range names {
			joined, _, _, err := led.MemberFacts(ctx, m)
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
		founder: "founder", mailOff: "--smtp-addr",
		log: log, floorDefault: -100,
	}
	mux := http.NewServeMux()
	mountInvitationRoutes(mux, isurf)
	mountFoyerSurface(mux, &foyer.Surface{
		Name: "Longhall", Origin: "http://hall.example",
		InviteLookup: inviteLookupOf(led, log),
		Signup:       signupOf(isurf),
	}, "")
	msurf := memberWiringOf(memberTokens, apiKeys, led,
		"founder", -100, isurf.badgesOf, maxMembers, log)
	mountMemberRoutes(mux, msurf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, led, keyBy
}

func TestMaxMembersDraftRefusedAtCap(t *testing.T) {
	ctx := context.Background()
	srv, led, keyBy := capHall(t, 2, "ada")
	if n, err := led.MemberCount(ctx); err != nil || n != 2 {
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
	if inv, err := led.Invitations(ctx); err != nil || len(inv) != 0 {
		t.Errorf("the refused drafts wrote rows: %+v, %v", inv, err)
	}
}

func TestMaxMembersDraftPassesBelowCap(t *testing.T) {
	ctx := context.Background()
	srv, led, keyBy := capHall(t, 3, "ada")
	sc, body := inviteDo(t, srv, keyBy["founder"], "POST", "/invitations",
		`{"invitee":"cy","email":"cy@example.com",`+
			`"reason":"climbing partner"}`)
	if sc != http.StatusCreated {
		t.Fatalf("draft below the cap: %d %s", sc, body)
	}
	if inv, err := led.Invitations(ctx); err != nil || len(inv) != 1 ||
		inv[0].Status != ledger.StatusMinted {
		t.Fatalf("the founder's draft did not self-execute: %+v, %v",
			inv, err)
	}
}

func TestMaxMembersRedeemRefusedAtCap(t *testing.T) {
	ctx := context.Background()
	srv, led, _ := capHall(t, 2, "ada")
	inv := mintedInvitation(t, led, "cy", "inv_REDEEMCAP2")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusConflict ||
		!strings.Contains(body, "closed at 2 members") {
		t.Fatalf("redeem at the cap: %d %s", sc, body)
	}

	back, err := led.InvitationByCode(ctx, inv.Code)
	if err != nil || back == nil || back.Status != ledger.StatusMinted ||
		back.GrantedAt != "" {
		t.Fatalf("the refused code changed: %+v, %v", back, err)
	}

	mt, ak, nt, st, err := led.DisableMember(ctx, "ada")
	if err != nil || mt+ak+nt+st == 0 {
		t.Fatalf("DisableMember(ada): %d %d %d %d, %v", mt, ak, nt, st, err)
	}
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"cy"}`)
	if sc != http.StatusCreated {
		t.Fatalf("redeem after the slot opened: %d %s", sc, body)
	}
	if n, err := led.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount after cy joined = %d, %v; want 2", n, err)
	}
}

func TestMaxMembersReEnableAtFullRefused(t *testing.T) {
	ctx := context.Background()
	srv, led, _ := capHall(t, 2, "bob", "ada")
	if _, _, _, _, err := led.DisableMember(ctx, "ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	if n, err := led.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount = %d, %v; want 2", n, err)
	}
	inv := mintedInvitation(t, led, "ada", "inv_RENEW23456")

	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusConflict ||
		!strings.Contains(body, "closed at 2 members") {
		t.Fatalf("re-enable at the full guild: %d %s", sc, body)
	}

	if _, _, _, _, err := led.DisableMember(ctx, "bob"); err != nil {
		t.Fatalf("DisableMember(bob): %v", err)
	}
	sc, body = memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusCreated {
		t.Fatalf("re-enable after the slot opened: %d %s", sc, body)
	}
	if grows, err := led.AdmitGrowth(ctx, "ada"); err != nil || grows {
		t.Fatalf("AdmitGrowth(re-admitted ada) = %t, %v; want false",
			grows, err)
	}
}

func TestMaxMembersCountedRedeemPasses(t *testing.T) {
	ctx := context.Background()
	srv, led, _ := capHall(t, 2, "ada")
	inv := mintedInvitation(t, led, "ada", "inv_REDEEM2345")
	sc, body := memberDo(t, srv, "", "POST",
		"/invite/"+inv.Code+"/redeem", `{"name":"ada"}`)
	if sc != http.StatusCreated {
		t.Fatalf("counted member's redeem at the cap: %d %s", sc, body)
	}
	if n, err := led.MemberCount(ctx); err != nil || n != 2 {
		t.Fatalf("MemberCount after the re-mint = %d, %v; want 2", n, err)
	}
}

func TestMaxMembersSignupDoor(t *testing.T) {
	ctx := context.Background()
	srv, led, _ := capHall(t, 2, "ada")
	inv := mintedInvitation(t, led, "cy", "inv_MAXCAP2345")

	sc, page := htmlDo(t, srv, "", http.MethodPost,
		"/signup/"+inv.Code, "name=cy&agree=yes")
	if sc != http.StatusConflict ||
		!strings.Contains(page, "the guild is full") {
		t.Fatalf("signup at the cap: %d %s", sc, page)
	}
	back, err := led.InvitationByCode(ctx, inv.Code)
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

	if members, err := led.Members(ctx); err != nil || len(members) != 3 {
		t.Errorf("members after the refusals: %+v, %v", members, err)
	}
}

func TestMaxMembersCosignProceeds(t *testing.T) {
	ctx := context.Background()
	srv, led, keyBy := capHall(t, 2, "ada")
	draft, err := led.DraftInvitation(ctx,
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
	back, err := led.Invitation(ctx, draft.ID)
	if err != nil || back == nil || back.Status != ledger.StatusMinted ||
		back.Code == "" {
		t.Fatalf("the cosign did not mint: %+v, %v", back, err)
	}
}

func TestMaxMembersBadge(t *testing.T) {
	srv, _, keyBy := capHall(t, 2, "ada")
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

// TestGrantRefusalMapping pins the backstop's client-facing shape
// (#362): the grant's own refusals map to the same words the doors'
// pre-checks answer with, so a race lost between the gate and the
// grant reads identically to a gate refusal. The branches live
// behind a race the tests cannot schedule, so the classifier is
// tested straight.
func TestGrantRefusalMapping(t *testing.T) {
	s := &inviteSurface{log: slog.New(slog.DiscardHandler)}

	if err := s.grantRefusal(
		ledger.ErrInvitationSpent, "inv_X",
	); !errors.Is(err, foyer.ErrInviteSpent) {
		t.Errorf("spent grant = %v, want foyer.ErrInviteSpent", err)
	}
	if err := s.grantRefusal(
		ledger.ErrGuildFull, "inv_X",
	); !errors.Is(err, foyer.ErrGuildFull) {
		t.Errorf("full-cap grant = %v, want foyer.ErrGuildFull", err)
	}
	// Anything else is the hall's fixed refusal, wrapped with the
	// cause for the log.
	other := s.grantRefusal(errors.New("boom"), "inv_X")
	if !errors.Is(other, foyer.ErrInviteBroken) {
		t.Errorf("store-fault grant = %v, want the broken-refusal wrap",
			other)
	}
}

// TestRedeemDoorAnswersTheBackstop drives the redeem door's own
// branch (#362): the grant's ErrGuildFull — a race lost between the
// door's pre-check and the grant's transaction — must answer as the
// pre-check would, a 409 carrying the rulebook's GuildFull sentence.
// The branch sits behind a race no test can schedule, but the door
// is same-package and directly callable: the pre-check is skipped
// by hand, and the grant's backstop does the refusing.
func TestRedeemDoorAnswersTheBackstop(t *testing.T) {
	ctx := context.Background()
	led, err := ledger.Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"ada", "brin", "cy"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember(%s): %v", m, err)
		}
	}
	inv, err := led.DraftInvitation(ctx,
		"dee", "dee@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := led.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	minted, err := led.MintInvitation(ctx,
		inv.ID, "inv_BACKSTOP", time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	// Three members enabled, the cap three: the mint for dee grows
	// the guild past it, and the grant's backstop must refuse.
	s := &memberSurface{
		led: led, maxMembers: 3, log: slog.New(slog.DiscardHandler),
	}
	w := httptest.NewRecorder()
	s.grantRedeemed(ctx, w, minted, "dee")

	if w.Code != http.StatusConflict {
		t.Fatalf("redeem at the cap answered %d %q, want 409 — the "+
			"backstop's refusal is the gate's own shape", w.Code,
			w.Body.String())
	}
	want := (&invite.GuildFull{Cap: 3}).Error()
	if got := w.Body.String(); !strings.Contains(got, want) {
		t.Errorf("redeem's 409 body = %q, want it to carry the gate's "+
			"sentence %q", got, want)
	}
}
