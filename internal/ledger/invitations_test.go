package ledger_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// seedMembers ensures the names a test uses, in creation order —
// the members table is the invitation foreign keys' word on who
// exists.
func seedMembers(t *testing.T, s *ledger.Store, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := s.EnsureMember(n); err != nil {
			t.Fatalf("EnsureMember(%s): %v", n, err)
		}
	}
}

// TestInvitationLifecycle walks the two-signature gate end to end:
// the draft carries no code, the cosign makes it signed but still
// codeless, and only the mint produces the code the invitee sees.
func TestInvitationLifecycle(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")

	inv, err := s.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if inv.Status != ledger.StatusDrafted || inv.Code != "" {
		t.Fatalf("draft = %+v; want status drafted and no code", inv)
	}

	// A code mint before the signature is refused: no half-approved
	// code can exist.
	if _, err := s.MintInvitation(
		inv.ID, "inv_X", time.Now().Add(time.Hour),
	); !errors.Is(err, ledger.ErrNotSignable) {
		t.Fatalf("mint before cosign = %v; want ErrNotSignable", err)
	}

	signed, err := s.CosignInvitation(inv.ID, "brin")
	if err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if signed.Status != ledger.StatusSigned || signed.Cosigner != "brin" {
		t.Fatalf("signed = %+v; want status signed, cosigner brin", signed)
	}
	if signed.Code != "" {
		t.Fatalf("a signed row carries code %q; want none", signed.Code)
	}

	// A second cosign is refused — the gate is one draft, one
	// cosigner.
	if _, err := s.CosignInvitation(inv.ID, "ada"); !errors.Is(
		err, ledger.ErrNotDraftable,
	) {
		t.Fatalf("second cosign = %v; want ErrNotDraftable", err)
	}

	code := "inv_TESTCODE1"
	expires := time.Now().Add(7 * 24 * time.Hour)
	minted, err := s.MintInvitation(inv.ID, code, expires)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if minted.Status != ledger.StatusMinted || minted.Code != code {
		t.Fatalf("minted = %+v; want status minted with the code", minted)
	}
	if _, err := s.MintInvitation(
		inv.ID, "inv_AGAIN", expires,
	); !errors.Is(err, ledger.ErrNotSignable) {
		t.Fatalf("second mint = %v; want ErrNotSignable", err)
	}

	// The reads agree: by id and by code.
	got, err := s.Invitation(inv.ID)
	if err != nil || got.Code != code {
		t.Fatalf("Invitation(%d) = %+v, %v; want the minted row", inv.ID, got, err)
	}
	byCode, err := s.InvitationByCode(code)
	if err != nil || byCode == nil || byCode.ID != inv.ID {
		t.Fatalf("InvitationByCode = %+v, %v; want row %d", byCode, err, inv.ID)
	}

	// A draft's shapeless code resolves to nothing, and an unknown
	// code is nil, nil — the surfaces' 404.
	if got, err := s.InvitationByCode(""); err != nil || got != nil {
		t.Fatalf("InvitationByCode(\"\") = %+v, %v; want nil, nil", got, err)
	}
	if got, err := s.InvitationByCode("inv_NOPE"); err != nil || got != nil {
		t.Fatalf("unknown code = %+v, %v; want nil, nil", got, err)
	}

	// The grant spends the code exactly once.
	if err := s.GrantInvitation(inv.ID, "aa64"); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}
	if err := s.GrantInvitation(inv.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("second grant = %v; want ErrNotGrantable", err)
	}
}

// TestSelfExecuteInvitation pins the founder's prerogative as a
// store fact: sponsor and cosigner are both the founder and the
// code mints in the same insert — no half-approved row exists even
// for a moment.
func TestSelfExecuteInvitation(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "founder")

	expires := time.Now().Add(7 * 24 * time.Hour)
	inv, err := s.SelfExecuteInvitation(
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

	// The ghosts are refused: the foreign keys want members.
	seedMembers(t, s, "real")
	if _, err := s.SelfExecuteInvitation(
		"cy", "cy@example.com", "why", "ghost", "inv_GHOST", expires,
	); err == nil {
		t.Fatal("self-execution for a ghost founder was accepted")
	}
}

// TestDraftValidation pins the draft's required shape: a draft
// without its reason — the line the invitee and the founder will
// both read — is refused, as is one missing invitee, email, or
// sponsor.
func TestDraftValidation(t *testing.T) {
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
		if _, err := s.DraftInvitation(
			tc.invitee, tc.email, tc.reason, tc.sponsor,
		); err == nil {
			t.Errorf("%s: draft was accepted", name)
		}
	}
}

// TestPendingInvitations pins the queue read (#321): drafted rows
// only, in id order. A cosign moves a row to signed and a mint to
// minted; both are past cosign and leave the queue. An empty queue
// answers an empty list, not an error.
func TestPendingInvitations(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada", "brin", "cy")

	pending, err := s.PendingInvitations()
	if err != nil || len(pending) != 0 {
		t.Fatalf("empty PendingInvitations = %+v, %v; want none",
			pending, err)
	}

	first, err := s.DraftInvitation(
		"dee", "dee@example.com", "one", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	second, err := s.DraftInvitation(
		"eli", "eli@example.com", "two", "brin",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	third, err := s.DraftInvitation(
		"fay", "fay@example.com", "three", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}

	pending, err = s.PendingInvitations()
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

	// A cosign moves the row out of the queue: signed is past
	// cosign, not queue material.
	if _, err := s.CosignInvitation(second.ID, "cy"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	pending, err = s.PendingInvitations()
	if err != nil || len(pending) != 2 {
		t.Fatalf("after cosign = %+v, %v; want the two remaining drafts",
			pending, err)
	}
	for _, p := range pending {
		if p.ID == second.ID {
			t.Fatal("a signed row is still in the queue")
		}
	}

	// A mint moves the row out too.
	if _, err := s.CosignInvitation(first.ID, "cy"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(
		first.ID, "inv_PENDING1", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	pending, err = s.PendingInvitations()
	if err != nil || len(pending) != 1 || pending[0].ID != third.ID {
		t.Fatalf("after mint = %+v, %v; want only the last draft",
			pending, err)
	}
}

// TestElevation pins the late-founder path: the mark lands with the
// assembly decision as a visible event, a second elevate refuses
// (the mark is permanent), a ghost is refused, and an unnamed
// reason is refused — the decision is the record.
func TestElevation(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "late", "ghostless")

	if err := s.Elevate("late", ""); err == nil {
		t.Fatal("elevation without a reason was accepted")
	}
	if err := s.Elevate("nosuch", "assembly decision"); err == nil {
		t.Fatal("elevation of a ghost was accepted")
	}
	reason := "contributed the box's first disk shelf"
	if err := s.Elevate("late", reason); err != nil {
		t.Fatalf("Elevate: %v", err)
	}
	if err := s.Elevate("late", "again"); err == nil {
		t.Fatal("second elevation was accepted")
	}

	created, elevated, ok, err := s.MemberFacts("late")
	if err != nil || !ok || !elevated {
		t.Fatalf(
			"MemberFacts(late) = %v, %t, %t, %v; want elevated",
			created, ok, elevated, err,
		)
	}
	events, err := s.Events("late")
	if err != nil || len(events) != 1 {
		t.Fatalf("Events(late) = %+v, %v; want one event", events, err)
	}
	if events[0].Kind != ledger.EventElevated || events[0].Detail != reason {
		t.Fatalf("event = %+v; want the elevate kind and the reason", events[0])
	}
	if _, elevated, ok, _ := s.MemberFacts("ghostless"); elevated || !ok {
		t.Fatalf("unelevated member shows elevated=%t ok=%t", elevated, ok)
	}
	if _, _, ok, _ := s.MemberFacts("nosuch"); ok {
		t.Fatal("a ghost resolved as a member")
	}
}

// TestAddressOfResolvesTheLastWord pins #128's read rule: the
// latest self-executed change wins, the granting invitation's
// attested mailbox is the fallback, and a member with neither has
// none. The change is a new row beside the attestation — the
// attested row itself never moves. A second granted invitation to
// one invitee is reachable (nothing refuses a re-invite); the
// fallback reads latest grant wins, the same rule the events carry.
func TestAddressOfResolvesTheLastWord(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "founder", "cy")

	// No address stands anywhere: both members resolve to none.
	for _, m := range []string{"founder", "cy"} {
		if addr, ok, err := s.AddressOf(m); ok || err != nil {
			t.Fatalf("AddressOf(%s) = %q, %v; want none", m, addr, err)
		}
	}

	// The founder's self-executing invitation attests cy's mailbox;
	// the grant makes it the account's first word.
	inv, err := s.SelfExecuteInvitation(
		"cy", "cy@example.com", "my brother", "founder",
		"inv_ADDRWORD", time.Now().Add(7*24*time.Hour),
	)
	if err != nil {
		t.Fatalf("SelfExecuteInvitation: %v", err)
	}
	if err := s.GrantInvitation(inv.ID, "aa"); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}
	if addr, ok, err := s.AddressOf("cy"); err != nil || !ok ||
		addr != "cy@example.com" {
		t.Fatalf("attestation fallback = %q, %v, %v; want the attested word",
			addr, ok, err)
	}

	// The re-point: the change is a new row; the attestation keeps
	// its word, and the read answers the new one.
	if err := s.RecordAddress("cy", "cy2@example.com"); err != nil {
		t.Fatalf("RecordAddress: %v", err)
	}
	got, err := s.Invitation(inv.ID)
	if err != nil || got == nil || got.Email != "cy@example.com" {
		t.Fatalf("attestation row moved: %+v, %v", got, err)
	}
	if addr, ok, err := s.AddressOf("cy"); err != nil || !ok ||
		addr != "cy2@example.com" {
		t.Fatalf("re-point = %q, %v, %v; want the new word", addr, ok, err)
	}

	// A second re-point: the latest row wins.
	if err := s.RecordAddress("cy", "cy3@example.com"); err != nil {
		t.Fatalf("second RecordAddress: %v", err)
	}
	if addr, _, err := s.AddressOf("cy"); err != nil || addr != "cy3@example.com" {
		t.Fatalf("second re-point = %q, %v; want the latest word", addr, err)
	}

	// The fallback's tie-break: a second granted invitation to one
	// invitee is reachable (nothing refuses a re-invite), and the
	// latest grant carries the word — the same latest-wins rule the
	// events follow.
	seedMembers(t, s, "dy")
	for i, email := range []string{"dy@example.com", "dy2@example.com"} {
		code := "inv_ADDRDYEA"
		if i == 1 {
			code = "inv_ADDRDYEB"
		}
		inv, err := s.SelfExecuteInvitation(
			"dy", email, "why", "founder", code,
			time.Now().Add(7*24*time.Hour),
		)
		if err != nil {
			t.Fatalf("SelfExecuteInvitation(dy #%d): %v", i, err)
		}
		if err := s.GrantInvitation(inv.ID, "aa"); err != nil {
			t.Fatalf("GrantInvitation(dy #%d): %v", i, err)
		}
	}
	if addr, ok, err := s.AddressOf("dy"); err != nil || !ok ||
		addr != "dy2@example.com" {
		t.Fatalf("two grants = %q, %v, %v; want the latest grant's word",
			addr, ok, err)
	}

	// Another member's record never leaks into the founder's read —
	// and the founder's first own record heals the empty case (#126's
	// skip, once a consumer exists).
	if addr, ok, err := s.AddressOf("founder"); ok || err != nil {
		t.Fatalf("founder = %q, %v, %v; want none", addr, ok, err)
	}
	if err := s.RecordAddress("founder", "founder@example.com"); err != nil {
		t.Fatalf("founder RecordAddress: %v", err)
	}
	if addr, ok, err := s.AddressOf("founder"); err != nil || !ok ||
		addr != "founder@example.com" {
		t.Fatalf("founder = %q, %v, %v; want the recorded word", addr, ok, err)
	}

	// An empty member name is refused, not answered.
	if _, _, err := s.AddressOf(""); err == nil {
		t.Fatal("AddressOf(\"\") was accepted")
	}
}

// TestGenesis pins the tenure origin: it is migration v1's apply
// time — the store's birth — readable on every open, and it
// predates every row the store then takes.
func TestGenesis(t *testing.T) {
	s := openStore(t)
	g, err := s.Genesis()
	if err != nil {
		t.Fatalf("Genesis: %v", err)
	}
	if age := time.Since(g); age < 0 || age > time.Minute {
		t.Fatalf("genesis = %v; want the store's own birth (now ± the test)", g)
	}
	seedMembers(t, s, "ada")
	created, _, ok, err := s.MemberFacts("ada")
	if err != nil || !ok {
		t.Fatalf("MemberFacts(ada) ok=%t err=%v", ok, err)
	}
	if created.Before(g) {
		t.Fatalf("member created %v predates genesis %v", created, g)
	}
}

// TestStoreRefusesSelfCosign pins the store-level half of the
// distinctness rule: the sponsor cosigning their own draft fails
// with ErrSelfCosign — the gate is the WHERE clause, not a
// handler's habit, and the row stays drafted.
func TestStoreRefusesSelfCosign(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada")
	inv, err := s.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(inv.ID, "ada"); !errors.Is(
		err, ledger.ErrSelfCosign,
	) {
		t.Fatalf("self-cosign = %v; want ErrSelfCosign", err)
	}
	got, err := s.Invitation(inv.ID)
	if err != nil || got.Status != ledger.StatusDrafted || got.Cosigner != "" {
		t.Fatalf("row after refused cosign = %+v, %v; still drafted", got, err)
	}
}

// TestGrantRefusesExpiredCode pins the capability's death in the
// store: an expired code does not grant, a live one does, and the
// spent one refuses again.
func TestGrantRefusesExpiredCode(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada")
	dead, err := s.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(dead.ID, "ada"); err == nil {
		t.Fatal("self-cosign unexpectedly succeeded")
	}
	seedMembers(t, s, "brin")
	if _, err := s.CosignInvitation(dead.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(
		dead.ID, "inv_DEADCODE1", time.Now().Add(-time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if err := s.GrantInvitation(dead.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("expired grant = %v; want ErrNotGrantable", err)
	}

	// The live twin still grants, exactly once.
	live, err := s.DraftInvitation(
		"dee", "dee@example.com", "a friend", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(live.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(
		live.ID, "inv_LIVECODE2", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	if err := s.GrantInvitation(live.ID, "aa64"); err != nil {
		t.Fatalf("live grant: %v", err)
	}
	if err := s.GrantInvitation(live.ID, "aa64"); !errors.Is(
		err, ledger.ErrNotGrantable,
	) {
		t.Fatalf("second grant = %v; want ErrNotGrantable", err)
	}
}

// TestGrantRecordsTheFingerprint pins the account-accepted row
// (#120): the grant writes the minted key's fingerprint beside the
// accepted stamp, every read of the row carries it, and a grant
// without one is refused — an account without its key on the
// record is not accepted, it is lost. Grants() lists the accepted
// accounts and nothing else.
func TestGrantRecordsTheFingerprint(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")

	inv, err := s.DraftInvitation(
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	if _, err := s.CosignInvitation(inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation: %v", err)
	}
	if _, err := s.MintInvitation(
		inv.ID, "inv_FINGERPR12", time.Now().Add(time.Hour),
	); err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}

	const fp = "6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f" +
		"1d49c01e52ddb7875b4b"
	if err := s.GrantInvitation(inv.ID, ""); !strings.Contains(
		err.Error(), "fingerprint",
	) {
		t.Fatalf("grant without a fingerprint = %v; want refusal", err)
	}
	if err := s.GrantInvitation(inv.ID, fp); err != nil {
		t.Fatalf("GrantInvitation: %v", err)
	}

	got, err := s.Invitation(inv.ID)
	if err != nil || got == nil {
		t.Fatalf("Invitation: %v", err)
	}
	if got.GrantedAt == "" || got.TokenHash != fp {
		t.Fatalf("granted row = %+v; want accepted stamp and the fingerprint", got)
	}
	byCode, err := s.InvitationByCode("inv_FINGERPR12")
	if err != nil || byCode == nil || byCode.TokenHash != got.TokenHash {
		t.Fatalf("InvitationByCode = %+v, %v; want the same row", byCode, err)
	}

	// Grants() lists the accepted accounts — this one, with its
	// provenance verbatim.
	grants, err := s.Grants()
	if err != nil || len(grants) != 1 {
		t.Fatalf("Grants = %+v, %v; want the one accepted account", grants, err)
	}
	g := grants[0]
	if g.Invitee != "cy" || g.Sponsor != "ada" || g.Cosigner != "brin" ||
		g.TokenHash != got.TokenHash {
		t.Fatalf("grant row = %+v; want cy vouched by ada and brin", g)
	}
}
