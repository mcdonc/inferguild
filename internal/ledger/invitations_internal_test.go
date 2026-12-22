package ledger

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestAttestationImmutable pins the trigger (#117): once the draft
// lands, nothing rewrites who vouched for whom, for whom, or why —
// an UPDATE may move only the lifecycle (cosigner, status, the
// timestamps, the code). Raw SQL, because the store's own methods
// never touch the attested fields: this proves the database holds
// the line even when a future writer forgets.
func TestAttestationImmutable(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	for _, n := range []string{"ada", "brin"} {
		if err := s.EnsureMember(n); err != nil {
			t.Fatalf("EnsureMember(%s): %v", n, err)
		}
	}
	inv, err := s.DraftInvitation(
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
	// The lifecycle fields still move.
	if _, err := s.CosignInvitation(inv.ID, "brin"); err != nil {
		t.Fatalf("CosignInvitation after the probes: %v", err)
	}
}

// TestPreHashRowsReadBackEmpty is migration v7's upgrade path
// (#120), the v6 pattern's twin: a v6-era ledger — invitations and
// all, no token_hash column — opens under the new binary, the ALTER
// lands, the pre-#120 row reads an empty fingerprint (the truth:
// no grant had recorded one), and a fresh grant writes the hash
// beside the accepted stamp at the new shape.
func TestPreHashRowsReadBackEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v6era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v6-era db: %v", err)
	}
	// Every migration through v6: the frozen texts in order.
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
	// The v6-era rows the upgrade must carry through: written raw,
	// at the v6 shape, before v7 exists to name the column it adds.
	// The invitation is minted but unspent, so the grant can run at
	// the new shape once the upgrade lands.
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

	s, err := Open(path) // v7 applies here
	if err != nil {
		t.Fatalf("open with v7 pending: %v", err)
	}
	defer s.Close()
	row, err := s.InvitationByCode("inv_OLDEROW12")
	if err != nil || row == nil {
		t.Fatalf("invitation = %v, %v; want the seeded row", row, err)
	}
	if row.TokenHash != "" {
		t.Fatalf("pre-#120 row reads token_hash %q, want empty", row.TokenHash)
	}

	// The store still writes at the v7 shape beside the old row:
	// the grant takes the fingerprint, and the immutability trigger
	// never named it.
	byID, err := s.InvitationByCode("inv_OLDEROW12")
	if err != nil || byID == nil {
		t.Fatalf("read back: %v", err)
	}
	if err := s.GrantInvitation(byID.ID, "aa64"); err != nil {
		t.Fatalf("grant at the v7 shape: %v", err)
	}
	granted, err := s.Invitation(byID.ID)
	if err != nil || granted == nil || granted.TokenHash != "aa64" {
		t.Fatalf("granted row = %v, %v; want the fingerprint through",
			granted, err)
	}
}

// TestGrantedHashSurvivesTokenHashRename is migration v9's upgrade
// path (#228): a v8-era ledger holding a GRANTED invitation — its
// key_hash fingerprint populated — opens under the new binary, the
// RENAME COLUMN lands, and the row reads back with the same
// fingerprint under the token_hash name. The rename moves the
// vocabulary, never the stored value.
func TestGrantedHashSurvivesTokenHashRename(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v8era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v8-era db: %v", err)
	}
	// Every migration through v8: the frozen texts in order.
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
	// The v8-era row the upgrade must carry through: granted, its
	// fingerprint recorded at the pre-rename column's name.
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

	s, err := Open(path) // v9 applies here
	if err != nil {
		t.Fatalf("open with v9 pending: %v", err)
	}
	defer s.Close()
	granted, err := s.InvitationByCode("inv_V8GRANTED1")
	if err != nil || granted == nil {
		t.Fatalf("granted invitation = %v, %v; want the seeded row", granted, err)
	}
	if granted.TokenHash != "dead64" {
		t.Fatalf("granted row's fingerprint = %q, want dead64 — "+
			"the rename must not lose the value", granted.TokenHash)
	}
	unspent, err := s.InvitationByCode("inv_V8MINTED01")
	if err != nil || unspent == nil {
		t.Fatalf("minted invitation = %v, %v; want the seeded row", unspent, err)
	}
	if unspent.TokenHash != "" {
		t.Fatalf("unspent row's fingerprint = %q, want empty", unspent.TokenHash)
	}
}
