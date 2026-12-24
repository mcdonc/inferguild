package ledger

import (
	"testing"
	"time"
)

// The box's pins reach into s.db on purpose: the flag is a fact in
// the database the store promises, and the guards read it from there.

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

// TestBoxRowIsFlaggedSystem pins the flag itself: the club's account
// is a member row with system set, on a fresh store and across a
// reopen. A store that holds the name unflagged — a hand edit, a
// ledger from before #264 — comes home flagged at the next open: the
// flag is what every guard reads, and the name is the club's.
func TestBoxRowIsFlaggedSystem(t *testing.T) {
	s, path := openInternal(t)
	if got := boxSystemFlag(t, s); got != 1 {
		t.Fatalf("box system flag = %d on a fresh store; want 1", got)
	}
	// Unflag it by hand, then let the next open correct it.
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
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if got := boxSystemFlag(t, s2); got != 1 {
		t.Fatalf("box system flag = %d after reopen; want 1", got)
	}
}

// TestRedeemRefusesTheClubAccount pins the mint gate (#264): an
// invitation to the common box mints no member token — the flag
// refuses before the member row or the token hash is written, and
// the refusal leaves no credential behind.
func TestRedeemRefusesTheClubAccount(t *testing.T) {
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}
	inv, err := s.SelfExecuteInvitation(
		BoxMember, "box@example.com", "the club's own account",
		"ada", "inv_BOXTEST01", time.Now().Add(time.Hour),
	)
	if err != nil {
		t.Fatalf("self-execute: %v", err)
	}
	if err := s.GrantRedeemed(inv.ID, BoxMember, "hash"); err == nil {
		t.Fatal("a redeem of an invitation to the box was accepted; want a refusal")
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
