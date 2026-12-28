package ledger_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/ledger"
)

func mintCode(t *testing.T, s *ledger.Store) int64 {
	ctx := context.Background()
	t.Helper()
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
	minted, err := s.MintInvitation(ctx,
		inv.ID, "inv_TESTREDEEM", time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("MintInvitation: %v", err)
	}
	return minted.ID
}

func countRows(t *testing.T, s *ledger.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", q, err)
	}
	return n
}

func TestGrantRedeemedMintsAtomically(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	id := mintCode(t, s)

	if err := s.GrantRedeemed(ctx, id, "cy", "deadbeef", 0); err != nil {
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

func TestGrantRedeemedSpentRollsBack(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	id := mintCode(t, s)

	if err := s.GrantRedeemed(ctx, id, "cy", "hash_one", 0); err != nil {
		t.Fatalf("first GrantRedeemed: %v", err)
	}
	err := s.GrantRedeemed(ctx, id, "cy", "hash_two", 0)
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

func TestGrantRedeemedNeedsMemberAndHash(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	if err := s.GrantRedeemed(ctx, 1, "", "h", 0); err == nil {
		t.Fatal("empty member accepted")
	}
	if err := s.GrantRedeemed(ctx, 1, "cy", "", 0); err == nil {
		t.Fatal("empty fingerprint accepted")
	}
}

func TestDisableMemberSweepsAll(t *testing.T) {
	ctx := context.Background()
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

	mt, ak, nt, st, err := s.DisableMember(ctx, "cy")
	if err != nil {
		t.Fatalf("DisableMember: %v", err)
	}
	if mt != 1 || ak != 1 || nt != 1 || st != 0 {
		t.Fatalf("counts = %d %d %d %d; want 1 1 1 0", mt, ak, nt, st)
	}

	mt, ak, nt, st, err = s.DisableMember(ctx, "cy")
	if err != nil {
		t.Fatalf("second DisableMember: %v", err)
	}
	if mt != 0 || ak != 0 || nt != 0 || st != 0 {
		t.Fatalf("second counts = %d %d %d %d; want 0 0 0 0", mt, ak, nt, st)
	}
}
