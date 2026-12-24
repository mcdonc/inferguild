package ledger_test

// The size cap's reads (#280): the count, the growth question, and
// the disabled mark's lifecycle — the disable leaves it, the grant
// clears it, and a lost once-gate leaves the rollback standing.

import (
	"errors"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// TestMemberCountPinsTheCount pins what the cap counts: enabled
// member rows, the common box excluded. A disable frees the slot —
// but only when it sweeps something; an enable-less disable leaves
// the mark as it stood.
func TestMemberCountPinsTheCount(t *testing.T) {
	s := openStore(t)
	// The box is the only member of a fresh store, and the box was
	// never a member of the guild.
	if n, err := s.MemberCount(); err != nil || n != 0 {
		t.Fatalf("MemberCount on a fresh store = %d, %v; want 0", n, err)
	}
	seedMembers(t, s, "ada", "brin", "cy")
	if n, err := s.MemberCount(); err != nil || n != 3 {
		t.Fatalf("MemberCount = %d, %v; want 3", n, err)
	}
	// The dev member is the relay's Identify default every hall
	// seeds — a member row, but never one of the guild's people:
	// the cap's number is the founder's without an off-by-one.
	seedMembers(t, s, "dev")
	if n, err := s.MemberCount(); err != nil || n != 3 {
		t.Fatalf("MemberCount with dev seeded = %d, %v; want 3",
			n, err)
	}
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.DisableMember("cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}
	if n, err := s.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after the disable = %d, %v; want 2", n, err)
	}
	// The empty disable: ada carries no credentials, so the sweep
	// removes nothing and the mark stands unset — the refusal is
	// the caller's, and the slot is not freed by an act that did
	// nothing.
	if _, _, _, err := s.DisableMember("ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	if n, err := s.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after the empty disable = %d, %v; want 2",
			n, err)
	}
}

// TestAdmitGrowthPinsTheGrowthQuestion pins the cap gate's subject:
// a ghost grows, a disabled member grows, a counted member grows
// nothing, and the box grows nothing — the #264 gate refuses the
// box's redemption on its own.
func TestAdmitGrowthPinsTheGrowthQuestion(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada", "brin")
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'ada', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.DisableMember("ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	for name, want := range map[string]bool{
		"ada":            true,  // disabled: the grant re-admits
		"ghost":          true,  // no row: the grant adds
		"brin":           false, // counted: nothing grows
		ledger.BoxMember: false, // the box: #264 refuses it on its own
	} {
		grows, err := s.AdmitGrowth(name)
		if err != nil || grows != want {
			t.Errorf("AdmitGrowth(%s) = %t, %v; want %t",
				name, grows, err, want)
		}
	}
	if _, err := s.AdmitGrowth(""); err == nil {
		t.Error("the empty name was accepted")
	}
}

// TestGrantRedeemedClearsTheMark pins the re-admission: a disabled
// invitee comes back through the grant, and the mark clears in the
// grant's own transaction. The loser of the once-gate leaves the
// mark standing — the rollback takes the re-admission with it.
func TestGrantRedeemedClearsTheMark(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada", "brin", "cy")
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.DisableMember("cy"); err != nil {
		t.Fatalf("DisableMember(cy): %v", err)
	}
	if grows, err := s.AdmitGrowth("cy"); err != nil || !grows {
		t.Fatalf("AdmitGrowth(disabled cy) = %t, %v; want true", grows, err)
	}
	id := mintCode(t, s)
	if err := s.GrantRedeemed(id, "cy", "hash_one"); err != nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if grows, err := s.AdmitGrowth("cy"); err != nil || grows {
		t.Fatalf("AdmitGrowth(re-admitted cy) = %t, %v; want false",
			grows, err)
	}
	if n, err := s.MemberCount(); err != nil || n != 3 {
		t.Fatalf("MemberCount after the re-admission = %d, %v; want 3",
			n, err)
	}
	// The loser's rollback: cy is disabled again, the spent code
	// answers ErrInvitationSpent, and the mark stands.
	if _, _, _, err := s.DisableMember("cy"); err != nil {
		t.Fatalf("second DisableMember(cy): %v", err)
	}
	err := s.GrantRedeemed(id, "cy", "hash_two")
	if !errors.Is(err, ledger.ErrInvitationSpent) {
		t.Fatalf("spent GrantRedeemed = %v; want ErrInvitationSpent", err)
	}
	if grows, err := s.AdmitGrowth("cy"); err != nil || !grows {
		t.Fatalf("AdmitGrowth after the rollback = %t, %v; want true",
			grows, err)
	}
	if n, err := s.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after the rollback = %d, %v; want 2", n, err)
	}
}

// TestMigrationV18Composes pins the v18 shape the cap reads: the
// disabled column stands on every member row, ” for the enabled.
func TestMigrationV18Composes(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada")
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE disabled = ''`); got != 2 {
		t.Fatalf("enabled member rows = %d; want 2 (ada and the box)",
			got)
	}
	// The mark's shape is the elevation mark's: a timestamp or ''.
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'ada', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.DisableMember("ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	var marked string
	if err := s.DB().QueryRow(
		`SELECT disabled FROM members WHERE name = 'ada'`,
	).Scan(&marked); err != nil {
		t.Fatalf("read the mark: %v", err)
	}
	if _, err := time.Parse(time.RFC3339Nano, marked); err != nil {
		t.Errorf("the mark %q is not a timestamp: %v", marked, err)
	}
}
