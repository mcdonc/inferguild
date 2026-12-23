package ledger_test

import (
	"errors"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

// mintCode drafts, cosigns, and mints one invitation so a test can
// drive the redeem's once-gate.
func mintCode(t *testing.T, s *ledger.Store) int64 {
	t.Helper()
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
	minted, err := s.MintInvitation(
		inv.ID, "inv_TESTREDEEM", time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	return minted.ID
}

// countRows reads one count out of the store's own database: the
// test asks the same bytes the hall would.
func countRows(t *testing.T, s *ledger.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", q, err)
	}
	return n
}

// TestGrantRedeemedMintsAtomically pins the join mint as one
// transaction: after a successful redeem the member row, the token
// hash, and the grant row all stand together.
func TestGrantRedeemedMintsAtomically(t *testing.T) {
	s := openStore(t)
	id := mintCode(t, s)

	if err := s.GrantRedeemed(id, "cy", "deadbeef"); err != nil {
		t.Fatalf("GrantRedeemed: %v", err)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE name = 'cy'`); got != 1 {
		t.Fatalf("members row = %d; want 1", got)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM member_tokens`+
			` WHERE token_hash = 'deadbeef' AND member = 'cy'`); got != 1 {
		t.Fatalf("member_tokens row = %d; want 1", got)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM invitations`+
			` WHERE id = ? AND token_hash = 'deadbeef'`, id); got != 1 {
		t.Fatalf("grant row = %d; want 1", got)
	}
}

// TestGrantRedeemedSpentRollsBack pins the once-gate's loser: the
// second redeem answers ErrInvitationSpent and leaves no token row
// behind — the pre-#232 handler undid the token by hand, and a
// failed undo left a live token nobody owned.
func TestGrantRedeemedSpentRollsBack(t *testing.T) {
	s := openStore(t)
	id := mintCode(t, s)

	if err := s.GrantRedeemed(id, "cy", "hash_one"); err != nil {
		t.Fatalf("first GrantRedeemed: %v", err)
	}
	err := s.GrantRedeemed(id, "cy", "hash_two")
	if !errors.Is(err, ledger.ErrInvitationSpent) {
		t.Fatalf("second GrantRedeemed = %v; want ErrInvitationSpent", err)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM member_tokens`+
			` WHERE token_hash = 'hash_two'`); got != 0 {
		t.Fatalf("loser token row count = %d; want 0", got)
	}
	if got := countRows(t, s,
		`SELECT count(*) FROM members WHERE name = 'cy'`); got != 1 {
		t.Fatalf("members row = %d; want 1 (the winner's)", got)
	}
}

// TestGrantRedeemedNeedsMemberAndHash pins the input gates.
func TestGrantRedeemedNeedsMemberAndHash(t *testing.T) {
	s := openStore(t)
	if err := s.GrantRedeemed(1, "", "h"); err == nil {
		t.Fatal("empty member accepted")
	}
	if err := s.GrantRedeemed(1, "cy", ""); err == nil {
		t.Fatal("empty fingerprint accepted")
	}
}

// TestDisableMemberSweepsAll pins the disable as one act across
// the three credential tables: the counts are the rows removed,
// and a second disable answers zeros, not an error.
func TestDisableMemberSweepsAll(t *testing.T) {
	s := openStore(t)
	seedMembers(t, s, "cy")
	if _, err := s.DB().Exec(`INSERT INTO member_tokens` +
		` (token_hash, member, issued) VALUES ('h1', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO api_keys` +
		` (token_hash, member, label, issued)` +
		` VALUES ('h2', 'cy', 'pi', 'now')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`INSERT INTO node_tokens` +
		` (node_id, token, member, issued)` +
		` VALUES ('n_1', 'ntok_x', 'cy', 'now')`); err != nil {
		t.Fatal(err)
	}

	mt, ak, nt, err := s.DisableMember("cy")
	if err != nil {
		t.Fatalf("DisableMember: %v", err)
	}
	if mt != 1 || ak != 1 || nt != 1 {
		t.Fatalf("counts = %d %d %d; want 1 1 1", mt, ak, nt)
	}

	mt, ak, nt, err = s.DisableMember("cy")
	if err != nil {
		t.Fatalf("second DisableMember: %v", err)
	}
	if mt != 0 || ak != 0 || nt != 0 {
		t.Fatalf("second counts = %d %d %d; want 0 0 0", mt, ak, nt)
	}
}
