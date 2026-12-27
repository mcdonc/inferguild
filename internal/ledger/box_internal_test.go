package ledger

import (
	"context"
	"errors"
	"testing"
	"time"
)

func boxSystemFlag(t *testing.T, s *Store) int64 {
	t.Helper()
	var sys int64
	if err := s.db.QueryRow(
		"SELECT system FROM members WHERE name = ?", BoxMember,
	).Scan(&sys); err != nil {
		t.Fatalf("read the box's system flag: %v", err)
	}
	return sys
}

func TestBoxRowIsFlaggedSystem(t *testing.T) {
	ctx := context.Background()
	s, path := openInternal(t)
	if got := boxSystemFlag(t, s); got != 1 {
		t.Fatalf("box system flag = %d on a fresh store; want 1", got)
	}

	var created string
	if err := s.db.QueryRow(
		"SELECT created FROM members WHERE name = ?", BoxMember,
	).Scan(&created); err != nil {
		t.Fatalf("read box created: %v", err)
	}

	if _, err := s.db.Exec(
		"UPDATE members SET system = 0 WHERE name = ?", BoxMember,
	); err != nil {
		t.Fatalf("unflag the box: %v", err)
	}
	if got := boxSystemFlag(t, s); got != 0 {
		t.Fatalf("box system flag = %d after the hand edit; want 0", got)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if got := boxSystemFlag(t, s2); got != 1 {
		t.Fatalf("box system flag = %d after reopen; want 1", got)
	}
	var created2 string
	if err := s2.db.QueryRow(
		"SELECT created FROM members WHERE name = ?", BoxMember,
	).Scan(&created2); err != nil {
		t.Fatalf("read box created after reopen: %v", err)
	}
	if created2 != created {
		t.Errorf("box created = %q after reopen; want %q — the heal "+
			"moves the flag and nothing else", created2, created)
	}
}

func TestBoxCredentialSweep(t *testing.T) {
	ctx := context.Background()
	s, path := openInternal(t)
	now := formatTS(time.Now())
	seeds := []struct{ sql, hash, member string }{
		{
			"INSERT INTO member_tokens (token_hash, member, issued)" +
				" VALUES (?, ?, ?)",
			"h_mt", BoxMember,
		},
		{
			"INSERT INTO api_keys (token_hash, member, label, issued)" +
				" VALUES (?, ?, 'pi', ?)",
			"h_ak", BoxMember,
		},
		{
			"INSERT INTO node_tokens (node_id, token, member, issued)" +
				" VALUES (?, 'fp', ?, ?)",
			"n_box", BoxMember,
		},
		{
			"INSERT INTO member_tokens (token_hash, member, issued)" +
				" VALUES (?, ?, ?)",
			"h_cy", "cy",
		},
	}
	for _, sd := range seeds {
		if _, err := s.db.Exec(sd.sql, sd.hash, sd.member, now); err != nil {
			t.Fatalf("seed %s/%s: %v", sd.hash, sd.member, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	for _, q := range []string{
		"SELECT count(*) FROM member_tokens WHERE member = ?",
		"SELECT count(*) FROM api_keys WHERE member = ?",
		"SELECT count(*) FROM node_tokens WHERE member = ?",
	} {
		var n int64
		if err := s2.db.QueryRow(q, BoxMember).Scan(&n); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if n != 0 {
			t.Errorf("%s still holds %d row(s) for the box; want 0", q, n)
		}
	}

	var n int64
	if err := s2.db.QueryRow(
		"SELECT count(*) FROM member_tokens WHERE member = 'cy'",
	).Scan(&n); err != nil {
		t.Fatalf("count cy tokens: %v", err)
	}
	if n != 1 {
		t.Error("the sweep took an ordinary member's token; want it to stand")
	}
}

func TestRedeemRefusesTheClubAccount(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}

	now := formatTS(time.Now())
	exp := formatTS(time.Now().Add(time.Hour))
	res, err := s.db.Exec(
		"INSERT INTO invitations (invitee, email, reason, sponsor,"+
			" status, code, drafted_at, cosigned_at, minted_at, expires)"+
			" VALUES (?, 'box@example.com', 'legacy box row',"+
			" 'ada', 'minted', 'inv_BOXTEST01', ?, ?, ?, ?)",
		BoxMember, now, now, now, exp,
	)
	if err != nil {
		t.Fatalf("seed legacy invitation: %v", err)
	}
	invID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	err = s.GrantRedeemed(ctx, invID, BoxMember, "hash", 0)
	if err == nil {
		t.Fatal("a redeem of an invitation to the box was accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("redeem refusal = %v; want ErrSystemMember", err)
	}
	var n int64
	if err := s.db.QueryRow(
		"SELECT count(*) FROM member_tokens WHERE member = ?", BoxMember,
	).Scan(&n); err != nil {
		t.Fatalf("count box tokens: %v", err)
	}
	if n != 0 {
		t.Errorf("the refused redeem left %d member token(s) for the box; want 0", n)
	}
}

func TestDraftRefusesTheClubAccount(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}
	if _, err := s.DraftInvitation(ctx,
		BoxMember, "box@example.com", "the club's own account", "ada",
	); err == nil {
		t.Error("a draft invitation to the box was accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("draft refusal = %v; want ErrSystemMember", err)
	}
	if _, err := s.SelfExecuteInvitation(ctx,
		BoxMember, "box@example.com", "the club's own account",
		"ada", "inv_BOXTEST02", time.Now().Add(time.Hour),
	); err == nil {
		t.Error("a self-executed invitation to the box was accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("self-execute refusal = %v; want ErrSystemMember", err)
	}
	var n int64
	if err := s.db.QueryRow(
		"SELECT count(*) FROM invitations WHERE invitee = ?", BoxMember,
	).Scan(&n); err != nil {
		t.Fatalf("count box invitations: %v", err)
	}
	if n != 0 {
		t.Errorf("the refused drafts left %d invitation(s) for the box; want 0", n)
	}
}

func TestCosignRefusesALegacyBoxInvitation(t *testing.T) {
	ctx := context.Background()
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}

	now := formatTS(time.Now())
	res, err := s.db.Exec(
		"INSERT INTO invitations (invitee, email, reason, sponsor,"+
			" status, drafted_at)"+
			" VALUES (?, 'box@example.com', 'legacy box draft',"+
			" 'ada', 'drafted', ?)",
		BoxMember, now,
	)
	if err != nil {
		t.Fatalf("seed legacy drafted invitation: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	_, err = s.CosignInvitation(ctx, id, "ada")
	if err == nil {
		t.Fatal("a cosign of a legacy drafted box invitation was " +
			"accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("cosign refusal = %v; want ErrSystemMember", err)
	}
}
