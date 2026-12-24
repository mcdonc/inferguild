package ledger

import (
	"errors"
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
	// The box's birth stamp is the store's own: the upsert never
	// rewrites it, so a heal moves the flag and nothing else.
	var created string
	if err := s.db.QueryRow(
		"SELECT created FROM members WHERE name = ?", BoxMember,
	).Scan(&created); err != nil {
		t.Fatalf("read box created: %v", err)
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

// TestBoxCredentialSweep pins the credential sweep (#264): rows the
// box's name carries — a legacy member's member token or API key, a
// seeded file's node binding — are swept at the next open, so the
// flag and the credential stores agree. The box holds no credential.
// An ordinary member's rows stand.
func TestBoxCredentialSweep(t *testing.T) {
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
	s2, err := Open(path)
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
	// The ordinary member's token stood the sweep.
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

// TestRedeemRefusesTheClubAccount pins the mint gate (#264): a
// legacy invitation to the common box — one a pre-gate store already
// holds, since the draft verbs refuse the name now — mints no member
// token. The flag refuses before the member row or the token hash is
// written, and the refusal leaves no credential behind.
func TestRedeemRefusesTheClubAccount(t *testing.T) {
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}
	// A legacy minted invitation to the box, inserted the way a
	// pre-gate store would hold it.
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
	err = s.GrantRedeemed(invID, BoxMember, "hash")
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

// TestDraftRefusesTheClubAccount pins the draft gate (#264): an
// invitation to the common box neither drafts nor self-executes — a
// code that could never be redeemed is a dead end the attestation
// should never reach. The refusal carries ErrSystemMember, and
// neither call leaves a row behind.
func TestDraftRefusesTheClubAccount(t *testing.T) {
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}
	if _, err := s.DraftInvitation(
		BoxMember, "box@example.com", "the club's own account", "ada",
	); err == nil {
		t.Error("a draft invitation to the box was accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("draft refusal = %v; want ErrSystemMember", err)
	}
	if _, err := s.SelfExecuteInvitation(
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

// TestCosignRefusesALegacyBoxInvitation pins the cosign gate
// (#264): a legacy drafted invitation that names the club's account
// — one a pre-gate store holds, since the draft verbs refuse now —
// is refused at cosign, so the dead-end code never reaches mint.
// The refusal carries ErrSystemMember.
func TestCosignRefusesALegacyBoxInvitation(t *testing.T) {
	s, _ := openInternal(t)
	if _, err := s.db.Exec(
		"INSERT INTO members (name, created, elevated)"+
			" VALUES ('ada', ?, '')",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed ada: %v", err)
	}
	// A legacy drafted invitation to the box, inserted the way a
	// pre-gate store would hold it.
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
	_, err = s.CosignInvitation(id, "ada")
	if err == nil {
		t.Fatal("a cosign of a legacy drafted box invitation was " +
			"accepted; want a refusal")
	} else if !errors.Is(err, ErrSystemMember) {
		t.Errorf("cosign refusal = %v; want ErrSystemMember", err)
	}
}
