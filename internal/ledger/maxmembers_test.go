package ledger_test

import (
	"errors"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func TestMemberCountPinsTheCount(t *testing.T) {
	s := openStore(t)

	if n, err := s.MemberCount(); err != nil || n != 0 {
		t.Fatalf("MemberCount on a fresh store = %d, %v; want 0", n, err)
	}
	seedMembers(t, s, "ada", "brin", "cy")
	if n, err := s.MemberCount(); err != nil || n != 3 {
		t.Fatalf("MemberCount = %d, %v; want 3", n, err)
	}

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

	if _, _, _, err := s.DisableMember("ada"); err != nil {
		t.Fatalf("DisableMember(ada): %v", err)
	}
	if n, err := s.MemberCount(); err != nil || n != 2 {
		t.Fatalf("MemberCount after the empty disable = %d, %v; want 2",
			n, err)
	}
}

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
		"ada":            true,
		"ghost":          true,
		"brin":           false,
		ledger.BoxMember: false,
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

func TestMigrationV18Composes(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "ada")
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE disabled = ''`); got != 2 {
		t.Fatalf("enabled member rows = %d; want 2 (ada and the box)",
			got)
	}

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
