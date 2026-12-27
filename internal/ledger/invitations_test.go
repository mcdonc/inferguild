package ledger_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func seedMembers(t *testing.T, s *ledger.Store, names ...string) {
	ctx := context.Background()
	t.Helper()
	for _, n := range names {
		if err := s.EnsureMember(ctx, n); err != nil {
			t.Fatalf("EnsureMember(%s): %v", n, err)
		}
	}
}

func TestInvitationLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")

	inv, err := s.DraftInvitation(ctx,
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if inv.Status != ledger.StatusDrafted || inv.Code != "" {
		t.Fatalf("draft = %+v; want status drafted and no code", inv)
	}

	if _, err := s.MintInvitation(ctx,
		inv.ID, "inv_X", time.Now().Add(time.Hour),
	); !errors.Is(err, ledger.ErrNotSignable) {
		t.Fatalf("mint before cosign = %v; want ErrNotSignable", err)
	}

	signed, err := s.CosignInvitation(ctx, inv.ID, "brin")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if signed.Status != ledger.StatusSigned || signed.Cosigner != "brin" {
		t.Fatalf("signed = %+v; want status signed, cosigner brin", signed)
	}
	if signed.Code != "" {
		t.Fatalf("a signed row carries code %q; want none", signed.Code)
	}

	if _, err := s.CosignInvitation(ctx, inv.ID, "ada"); !errors.Is(
		err, ledger.ErrNotDraftable,
	) {
		t.Fatalf("second cosign = %v; want ErrNotDraftable", err)
	}

	code := "inv_TESTCODE1"
	expires := time.Now().Add(7 * 24 * time.Hour)
	minted, err := s.MintInvitation(ctx, inv.ID, code, expires)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if minted.Status != ledger.StatusMinted || minted.Code != code {
		t.Fatalf("minted = %+v; want status minted with the code", minted)
	}
	if _, err := s.MintInvitation(ctx,
		inv.ID, "inv_AGAIN", expires,
	); !errors.Is(err, ledger.ErrNotSignable) {
		t.Fatalf("second mint = %v; want ErrNotSignable", err)
	}

	got, err := s.Invitation(ctx, inv.ID)
	if err != nil || got.Code != code {
		t.Fatalf("Invitation(%d) = %+v, %v; want the minted row", inv.ID, got, err)
	}
	byCode, err := s.InvitationByCode(ctx, code)
	if err != nil || byCode == nil || byCode.ID != inv.ID {
		t.Fatalf("InvitationByCode = %+v, %v; want row %d", byCode, err, inv.ID)
	}

	if got, err := s.InvitationByCode(ctx, ""); err != nil || got != nil {
		t.Fatalf("InvitationByCode(\"\") = %+v, %v; want nil, nil", got, err)
	}
	if got, err := s.InvitationByCode(ctx, "inv_NOPE"); err != nil || got != nil {
		t.Fatalf("unknown code = %+v, %v; want nil, nil", got, err)
	}

	if err := s.GrantInvitation(ctx, inv.ID, "aa64"); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}
	if err := s.GrantInvitation(ctx, inv.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("second grant = %v; want ErrNotGrantable", err)
	}
}

func TestSelfExecuteInvitation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "founder")

	expires := time.Now().Add(7 * 24 * time.Hour)
	inv, err := s.SelfExecuteInvitation(ctx,
		"cy", "cy@example.com", "my brother", "founder", "inv_SELFEXEC", expires,
	)
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	if inv.Status != ledger.StatusMinted ||
		inv.Sponsor != "founder" || inv.Cosigner != "founder" ||
		inv.Code != "inv_SELFEXEC" {
		t.Fatalf("self-executed = %+v; want minted, founder both sides", inv)
	}

	seedMembers(t, s, "real")
	if _, err := s.SelfExecuteInvitation(ctx,
		"cy", "cy@example.com", "why", "ghost", "inv_GHOST", expires,
	); err == nil {
		t.Fatal("self-execution for a ghost founder was accepted")
	}
}

func TestDraftValidation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada")
	for name, tc := range map[string]struct {
		invitee, email, reason, sponsor string
	}{
		"no reason":  {"cy", "cy@example.com", "", "ada"},
		"no invitee": {"", "cy@example.com", "why", "ada"},
		"no email":   {"cy", "", "why", "ada"},
		"no sponsor": {"cy", "cy@example.com", "why", ""},
	} {
		if _, err := s.DraftInvitation(ctx,
			tc.invitee, tc.email, tc.reason, tc.sponsor,
		); err == nil {
			t.Errorf("%s: draft was accepted", name)
		}
	}
}

func TestPendingInvitations(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin", "cy")

	pending, err := s.PendingInvitations(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("empty PendingInvitations = %+v, %v; want none",
			pending, err)
	}

	first, err := s.DraftInvitation(ctx,
		"dee", "dee@example.com", "one", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	second, err := s.DraftInvitation(ctx,
		"eli", "eli@example.com", "two", "brin",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	third, err := s.DraftInvitation(ctx,
		"fay", "fay@example.com", "three", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}

	pending, err = s.PendingInvitations(ctx)
	if err != nil || len(pending) != 3 {
		t.Fatalf("PendingInvitations = %+v, %v; want the three drafts",
			pending, err)
	}
	for i, want := range []int64{first.ID, second.ID, third.ID} {
		if pending[i].ID != want {
			t.Fatalf("pending[%d].ID = %d; want %d (id order)",
				i, pending[i].ID, want)
		}
	}

	if _, err := s.CosignInvitation(ctx, second.ID, "cy"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	pending, err = s.PendingInvitations(ctx)
	if err != nil || len(pending) != 2 {
		t.Fatalf("after cosign = %+v, %v; want the two remaining drafts",
			pending, err)
	}
	for _, p := range pending {
		if p.ID == second.ID {
			t.Fatal("a signed row is still in the queue")
		}
	}

	if _, err := s.CosignInvitation(ctx, first.ID, "cy"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(ctx,
		first.ID, "inv_PENDING1", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	pending, err = s.PendingInvitations(ctx)
	if err != nil || len(pending) != 1 || pending[0].ID != third.ID {
		t.Fatalf("after mint = %+v, %v; want only the last draft",
			pending, err)
	}
}

func TestElevation(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "late", "ghostless")

	if err := s.Elevate(ctx, "late", ""); err == nil {
		t.Fatal("elevation without a reason was accepted")
	}
	if err := s.Elevate(ctx, "nosuch", "assembly decision"); err == nil {
		t.Fatal("elevation of a ghost was accepted")
	}
	reason := "contributed the box's first disk shelf"
	if err := s.Elevate(ctx, "late", reason); err != nil {
		t.Fatalf("Elevate: %v", err)
	}
	if err := s.Elevate(ctx, "late", "again"); err == nil {
		t.Fatal("second elevation was accepted")
	}

	created, elevated, ok, err := s.MemberFacts(ctx, "late")
	if err != nil || !ok || !elevated {
		t.Fatalf(
			"MemberFacts(late) = %v, %t, %t, %v; want elevated",
			created, ok, elevated, err,
		)
	}
	events, err := s.Events(ctx, "late")
	if err != nil || len(events) != 1 {
		t.Fatalf("Events(late) = %+v, %v; want one event", events, err)
	}
	if events[0].Kind != ledger.EventElevated || events[0].Detail != reason {
		t.Fatalf("event = %+v; want the elevate kind and the reason", events[0])
	}
	if _, elevated, ok, _ := s.MemberFacts(ctx, "ghostless"); elevated || !ok {
		t.Fatalf("unelevated member shows elevated=%t ok=%t", elevated, ok)
	}
	if _, _, ok, _ := s.MemberFacts(ctx, "nosuch"); ok {
		t.Fatal("a ghost resolved as a member")
	}
}

func TestAddressOfResolvesTheLastWord(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "founder", "cy")

	for _, m := range []string{"founder", "cy"} {
		if addr, ok, err := s.AddressOf(ctx, m); ok || err != nil {
			t.Fatalf("AddressOf(%s) = %q, %v; want none", m, addr, err)
		}
	}

	inv, err := s.SelfExecuteInvitation(ctx,
		"cy", "cy@example.com", "my brother", "founder",
		"inv_ADDRWORD", time.Now().Add(7*24*time.Hour),
	)
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	if err := s.GrantInvitation(ctx, inv.ID, "aa"); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}
	if addr, ok, err := s.AddressOf(ctx, "cy"); err != nil || !ok ||
		addr != "cy@example.com" {
		t.Fatalf("attestation fallback = %q, %v, %v; want the attested word",
			addr, ok, err)
	}

	if err := s.RecordAddress(ctx, "cy", "cy2@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	got, err := s.Invitation(ctx, inv.ID)
	if err != nil || got == nil || got.Email != "cy@example.com" {
		t.Fatalf("attestation row moved: %+v, %v", got, err)
	}
	if addr, ok, err := s.AddressOf(ctx, "cy"); err != nil || !ok ||
		addr != "cy2@example.com" {
		t.Fatalf("re-point = %q, %v, %v; want the new word", addr, ok, err)
	}

	if err := s.RecordAddress(ctx, "cy", "cy3@example.com"); err != nil {
		t.Fatalf("second RecordAddress: %v", err)
	}
	if addr, _, err := s.AddressOf(
		ctx,
		"cy",
	); err != nil || addr != "cy3@example.com" {
		t.Fatalf("second re-point = %q, %v; want the latest word", addr, err)
	}

	seedMembers(t, s, "dy")
	for i, email := range []string{"dy@example.com", "dy2@example.com"} {
		code := "inv_ADDRDYEA"
		if i == 1 {
			code = "inv_ADDRDYEB"
		}
		inv, err := s.SelfExecuteInvitation(ctx,
			"dy", email, "why", "founder", code,
			time.Now().Add(7*24*time.Hour),
		)
		if err != nil {
			t.Fatalf("SelfExecuteInvitation(dy #%d): %v", i, err)
		}
		if err := s.GrantInvitation(ctx, inv.ID, "aa"); err != nil {
			t.Fatalf("GrantInvitation(dy #%d): %v", i, err)
		}
	}
	if addr, ok, err := s.AddressOf(ctx, "dy"); err != nil || !ok ||
		addr != "dy2@example.com" {
		t.Fatalf("two grants = %q, %v, %v; want the latest grant's word",
			addr, ok, err)
	}

	// Another member's record never leaks into the founder's read —
	// and the founder's first own record heals the empty case (#126's
	// skip, once a consumer exists).
	if addr, ok, err := s.AddressOf(ctx, "founder"); ok || err != nil {
		t.Fatalf("founder = %q, %v, %v; want none", addr, ok, err)
	}
	if err := s.RecordAddress(ctx, "founder", "founder@example.com"); err != nil {
		t.Fatalf("founder RecordAddress: %v", err)
	}
	if addr, ok, err := s.AddressOf(ctx, "founder"); err != nil || !ok ||
		addr != "founder@example.com" {
		t.Fatalf("founder = %q, %v, %v; want the recorded word", addr, ok, err)
	}

	if _, _, err := s.AddressOf(ctx, ""); err == nil {
		t.Fatal("AddressOf(\"\") was accepted")
	}
}

func TestGenesis(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	g, err := s.Genesis(ctx)
	if err != nil {
		t.Fatalf("Genesis: %v", err)
	}
	if age := time.Since(g); age < 0 || age > time.Minute {
		t.Fatalf("genesis = %v; want the store's own birth (now ± the test)", g)
	}
	seedMembers(t, s, "ada")
	created, _, ok, err := s.MemberFacts(ctx, "ada")
	if err != nil || !ok {
		t.Fatalf("MemberFacts(ada) ok=%t err=%v", ok, err)
	}
	if created.Before(g) {
		t.Fatalf("member created %v predates genesis %v", created, g)
	}
}

func TestStoreRefusesSelfCosign(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada")
	inv, err := s.DraftInvitation(ctx,
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(ctx, inv.ID, "ada"); !errors.Is(
		err, ledger.ErrSelfCosign,
	) {
		t.Fatalf("self-cosign = %v; want ErrSelfCosign", err)
	}
	got, err := s.Invitation(ctx, inv.ID)
	if err != nil || got.Status != ledger.StatusDrafted || got.Cosigner != "" {
		t.Fatalf("row after refused cosign = %+v, %v; still drafted", got, err)
	}
}

func TestGrantRefusesExpiredCode(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada")
	dead, err := s.DraftInvitation(ctx,
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(ctx, dead.ID, "ada"); err == nil {
		t.Fatal("self-cosign unexpectedly succeeded")
	}
	seedMembers(t, s, "brin")
	if _, err := s.CosignInvitation(ctx, dead.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(ctx,
		dead.ID, "inv_DEADCODE1", time.Now().Add(-time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if err := s.GrantInvitation(ctx, dead.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("expired grant = %v; want ErrNotGrantable", err)
	}

	live, err := s.DraftInvitation(ctx,
		"dee", "dee@example.com", "a friend", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(ctx, live.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(ctx,
		live.ID, "inv_LIVECODE2", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if err := s.GrantInvitation(ctx, live.ID, "aa64"); err != nil {
		t.Fatalf("live grant: %v", err)
	}
	if err := s.GrantInvitation(ctx, live.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("second grant = %v; want ErrNotGrantable", err)
	}
}

func TestGrantRecordsTheFingerprint(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")

	inv, err := s.DraftInvitation(ctx,
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(ctx,
		inv.ID, "inv_FINGERPR12", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}

	const fp = "6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f" +
		"1d49c01e52ddb7875b4b"
	if err := s.GrantInvitation(ctx, inv.ID, ""); !strings.Contains(
		err.Error(), "fingerprint",
	) {
		t.Fatalf("grant without a fingerprint = %v; want refusal", err)
	}
	if err := s.GrantInvitation(ctx, inv.ID, fp); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}

	got, err := s.Invitation(ctx, inv.ID)
	if err != nil || got == nil {
		t.Fatalf("Invitation: %v", err)
	}
	if got.GrantedAt == "" || got.TokenHash != fp {
		t.Fatalf("granted row = %+v; want accepted stamp and the fingerprint", got)
	}
	byCode, err := s.InvitationByCode(ctx, "inv_FINGERPR12")
	if err != nil || byCode == nil || byCode.TokenHash != got.TokenHash {
		t.Fatalf("InvitationByCode = %+v, %v; want the same row", byCode, err)
	}

	grants, err := s.Grants(ctx)
	if err != nil || len(grants) != 1 {
		t.Fatalf("Grants = %+v, %v; want the one accepted account", grants, err)
	}
	g := grants[0]
	if g.Invitee != "cy" || g.Sponsor != "ada" || g.Cosigner != "brin" ||
		g.TokenHash != got.TokenHash {
		t.Fatalf("grant row = %+v; want cy vouched by ada and brin", g)
	}
}
