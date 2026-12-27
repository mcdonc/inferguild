package ledger

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestAttestationImmutable(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, n := range []string{"ada", "brin"} {
		if err := s.EnsureMember(ctx, n); err != nil {
			t.Fatalf("EnsureMember(%s): %v", n, err)
		}
	}
	inv, err := s.DraftInvitation(ctx,
		"cy", "cy@example.com", "climbing partner", "ada",
	)
	if err != nil {
		t.Fatalf("DraftInvitation: %v", err)
	}
	for name, stmt := range map[string]string{
		"reason":  "UPDATE invitations SET reason = 'different'",
		"email":   "UPDATE invitations SET email = 'other@example.com'",
		"invitee": "UPDATE invitations SET invitee = 'someone else'",
		"sponsor": "UPDATE invitations SET sponsor = 'brin'",
	} {
		if _, err := s.db.Exec(
			stmt+" WHERE id = ?",
			inv.ID,
		); err == nil {
			t.Errorf("%s rewrite was accepted", name)
		}
	}

	if _, err := s.CosignInvitation(ctx, inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation after the probes: %v", err)
	}
}

func TestPreHashRowsReadBackEmpty(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v6era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v6-era db: %v", err)
	}

	stmts := []string{schemaV1SQL, journalJobIndex, plausibilityColumns,
		schemaV4SQL, schemaV5SQL, schemaV6SQL}
	for i, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("apply migration %d: %v", i+1, err)
		}
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for v := 1; v <= 6; v++ {
		if _, err := db.Exec(
			"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			v, formatTS(time.Now()),
		); err != nil {
			t.Fatalf("record v%d: %v", v, err)
		}
	}

	if _, err := db.Exec(
		`INSERT INTO members (name, created, elevated) VALUES ('ada', ?, '')`,
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO invitations
			(invitee, email, reason, sponsor, status, code, drafted_at,
			 cosigned_at, minted_at, expires, granted_at)
		 VALUES ('cy', 'cy@example.com', 'climbing partner', 'ada',
			 'minted', 'inv_OLDEROW12', ?, ?, ?, ?, '')`,
		formatTS(time.Now()), formatTS(time.Now()), formatTS(time.Now()),
		formatTS(time.Now().Add(time.Hour)),
	); err != nil {
		t.Fatalf("seed v6-era invitation: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v6-era db: %v", err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open with v7 pending: %v", err)
	}
	defer s.Close()
	row, err := s.InvitationByCode(ctx, "inv_OLDEROW12")
	if err != nil || row == nil {
		t.Fatalf("invitation = %v, %v; want the seeded row", row, err)
	}
	if row.TokenHash != "" {
		t.Fatalf("pre-#120 row reads token_hash %q, want empty", row.TokenHash)
	}

	byID, err := s.InvitationByCode(ctx, "inv_OLDEROW12")
	if err != nil || byID == nil {
		t.Fatalf("read back: %v", err)
	}
	if err := s.GrantInvitation(ctx, byID.ID, "aa64"); err != nil {
		t.Fatalf("grant at the v7 shape: %v", err)
	}
	granted, err := s.Invitation(ctx, byID.ID)
	if err != nil || granted == nil || granted.TokenHash != "aa64" {
		t.Fatalf("granted row = %v, %v; want the fingerprint through",
			granted, err)
	}
}

func TestGrantedHashSurvivesTokenHashRename(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v8era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v8-era db: %v", err)
	}

	stmts := []string{schemaV1SQL, journalJobIndex, plausibilityColumns,
		schemaV4SQL, schemaV5SQL, schemaV6SQL, schemaV7SQL, schemaV8SQL}
	for i, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("apply migration %d: %v", i+1, err)
		}
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	for v := 1; v <= 8; v++ {
		if _, err := db.Exec(
			"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			v, formatTS(time.Now()),
		); err != nil {
			t.Fatalf("record v%d: %v", v, err)
		}
	}

	if _, err := db.Exec(
		`INSERT INTO members (name, created, elevated) VALUES ('ada', ?, '')`,
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO invitations
			(invitee, email, reason, sponsor, status, code, drafted_at,
			 cosigned_at, minted_at, expires, granted_at, key_hash)
		 VALUES ('ada', 'ada@example.com', 'climbing partner', 'ada',
			 'minted', 'inv_V8GRANTED1', ?, ?, ?, ?, ?, 'dead64'),
		 ('brin', 'brin@example.com', 'climbing partner', 'ada',
			 'minted', 'inv_V8MINTED01', ?, ?, ?, ?, '', '')`,
		formatTS(time.Now()), formatTS(time.Now()), formatTS(time.Now()),
		formatTS(time.Now().Add(time.Hour)), formatTS(time.Now()),
		formatTS(time.Now()), formatTS(time.Now()),
		formatTS(time.Now().Add(time.Hour)), formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed v8-era invitations: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v8-era db: %v", err)
	}

	s, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("open with v9 pending: %v", err)
	}
	defer s.Close()
	granted, err := s.InvitationByCode(ctx, "inv_V8GRANTED1")
	if err != nil || granted == nil {
		t.Fatalf("granted invitation = %v, %v; want the seeded row", granted, err)
	}
	if granted.TokenHash != "dead64" {
		t.Fatalf("granted row's fingerprint = %q, want dead64 — "+
			"the rename must not lose the value", granted.TokenHash)
	}
	unspent, err := s.InvitationByCode(ctx, "inv_V8MINTED01")
	if err != nil || unspent == nil {
		t.Fatalf("minted invitation = %v, %v; want the seeded row", unspent, err)
	}
	if unspent.TokenHash != "" {
		t.Fatalf("unspent row's fingerprint = %q, want empty", unspent.TokenHash)
	}
}
