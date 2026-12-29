package credstore_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mcdonc/inferguild/internal/credstore"
	"github.com/mcdonc/inferguild/internal/ledger"
	"github.com/mcdonc/inferguild/internal/session"
)

// sessionStore opens a ledger with two members (cy and ada) and
// the session store over it. The members exist because the mint's
// member-event row carries a foreign key to the members table.
func sessionStore(t *testing.T) (*ledger.Store, *credstore.Sessions) {
	ctx := context.Background()
	t.Helper()
	led, err := ledger.Open(ctx,
		filepath.Join(t.TempDir(), "ledger.db"))
	if err != nil {
		t.Fatalf("ledger.Open: %v", err)
	}
	t.Cleanup(func() { _ = led.Close() })
	for _, m := range []string{"cy", "ada"} {
		if err := led.EnsureMember(ctx, m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	return led, credstore.NewSessions(led)
}

func TestSessionsMintLookupHashAtRest(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !sessionIDShape(id) {
		t.Errorf("id %q lacks the gs_ + 64-hex shape", id)
	}
	if member, ok := s.Lookup(ctx, id); !ok || member != "cy" {
		t.Fatalf("Lookup = (%q, %v), want (cy, true)", member, ok)
	}
	// Hash at rest: the row keys the ID's SHA-256, never the ID.
	var hash string
	if err := led.DB().QueryRow(
		"SELECT id_hash FROM sessions WHERE member = 'cy'",
	).Scan(&hash); err != nil {
		t.Fatalf("read the sessions row: %v", err)
	}
	if hash == id || hash != session.Fingerprint(id) {
		t.Errorf("stored hash = %q, want the ID's fingerprint", hash)
	}
	if _, ok := s.Lookup(ctx, ""); ok {
		t.Error("Lookup(\"\") = true, want false")
	}
	if _, ok := s.Lookup(ctx, "gs_notminted"); ok {
		t.Error("Lookup(unknown) = true, want false")
	}
}

func sessionIDShape(id string) bool {
	if len(id) != len(session.Prefix)+64 {
		return false
	}
	return id[:len(session.Prefix)] == session.Prefix
}

func TestSessionsMintWritesNoEvents(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Revoke(ctx, id); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	// The record is the row itself, the member-token store's
	// discipline: no member-event rows, so a scripted login loop
	// cannot grow an append-only table.
	events, err := led.Events(ctx, "cy")
	if err != nil {
		t.Fatalf("Events: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("events = %+v, want none — the sessions row is the record",
			events)
	}
}

func TestSessionsEvictionCap(t *testing.T) {
	ctx := context.Background()
	_, s := sessionStore(t)
	ids := make([]string, 0, credstore.MaxSessionsPerMember+1)
	for i := 0; i <= credstore.MaxSessionsPerMember; i++ {
		id, err := s.Mint(ctx, "cy")
		if err != nil {
			t.Fatalf("Mint %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	// The cap holds: the oldest session left when the newest
	// landed, and the member is never locked out.
	if _, ok := s.Lookup(ctx, ids[0]); ok {
		t.Error("the oldest session survived the cap")
	}
	for i, id := range ids[1:] {
		if _, ok := s.Lookup(ctx, id); !ok {
			t.Errorf("mint %d: a live session does not look up", i+1)
		}
	}
}

func TestSessionsMintPrunesExpiredRows(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := led.DB().Exec(
		"UPDATE sessions SET expires = '2000-01-01T00:00:00.000000000Z'",
	); err != nil {
		t.Fatalf("age the row: %v", err)
	}
	// A mint for anyone prunes every expired row: the table's only
	// unbounded-growth risk dies at the next login.
	if _, err := s.Mint(ctx, "ada"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	var n int
	if err := led.DB().QueryRow(
		"SELECT COUNT(*) FROM sessions WHERE member = 'cy'",
	).Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 0 {
		t.Errorf("the expired row survived a mint: %d rows", n)
	}
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("the expired session still looks up")
	}
}

func TestSessionsMintRefusesDisabledMember(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	if _, err := s.Mint(ctx, "cy"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, _, _, _, err := led.DisableMember(ctx, "cy"); err != nil {
		t.Fatalf("DisableMember: %v", err)
	}
	if _, err := s.Mint(ctx, "cy"); err == nil {
		t.Error("a disabled member minted a session")
	}
}

func TestSessionsRollingExpiry(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	// Aged to the window's edge: the lookup answers and slides the
	// expiry a full window forward.
	h := session.Fingerprint(id)
	edge := time.Now().UTC().Add(session.TTL - time.Minute).
		Format("2006-01-02T15:04:05.000000000Z07:00")
	if _, err := led.DB().Exec(
		"UPDATE sessions SET expires = ? WHERE id_hash = ?", edge, h,
	); err != nil {
		t.Fatalf("age the row: %v", err)
	}
	if _, ok := s.Lookup(ctx, id); !ok {
		t.Fatal("the session expired before its window did")
	}
	var expires string
	if err := led.DB().QueryRow(
		"SELECT expires FROM sessions WHERE id_hash = ?", h,
	).Scan(&expires); err != nil {
		t.Fatalf("read the slid expiry: %v", err)
	}
	got, err := time.Parse(
		"2006-01-02T15:04:05.000000000Z07:00", expires)
	if err != nil {
		t.Fatalf("parse the slid expiry: %v", err)
	}
	if remain := time.Until(got); remain < session.TTL-time.Hour {
		t.Errorf("slid expiry leaves %v, want a full window", remain)
	}
}

func TestSessionsExpiredRowDiesAtLookup(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := led.DB().Exec(
		"UPDATE sessions SET expires = '2000-01-01T00:00:00.000000000Z'"+
			" WHERE id_hash = ?", session.Fingerprint(id),
	); err != nil {
		t.Fatalf("age the row: %v", err)
	}
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("an expired session still looks up")
	}
	var n int
	if err := led.DB().QueryRow(
		"SELECT COUNT(*) FROM sessions").Scan(&n); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if n != 0 {
		t.Errorf("the expired row lingers: %d rows", n)
	}
}

func TestSessionsRevoke(t *testing.T) {
	ctx := context.Background()
	_, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := s.Revoke(ctx, id); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("a revoked session still looks up")
	}
	// Revoke again: the no-such-session sentinel, not a silent
	// success and not a broken store.
	err = s.Revoke(ctx, id)
	if !errors.Is(err, session.ErrUnknown) {
		t.Errorf("second Revoke = %v, want session.ErrUnknown", err)
	}
	if err := s.Revoke(ctx, ""); err == nil {
		t.Error("Revoke(\"\") succeeded, want an error")
	}
}

func TestSessionsRevokeMember(t *testing.T) {
	ctx := context.Background()
	_, s := sessionStore(t)
	a1, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	a2, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	b1, err := s.Mint(ctx, "ada")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	n, err := s.RevokeMember(ctx, "cy")
	if err != nil || n != 2 {
		t.Fatalf("RevokeMember(cy) = (%d, %v), want (2, nil)", n, err)
	}
	if _, ok := s.Lookup(ctx, a1); ok {
		t.Error("cy's first session survived the sweep")
	}
	if _, ok := s.Lookup(ctx, a2); ok {
		t.Error("cy's second session survived the sweep")
	}
	if _, ok := s.Lookup(ctx, b1); !ok {
		t.Error("the sweep took ada's session too")
	}
}

func TestDisableMemberSweepsSessions(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	mt, ak, nt, st, err := led.DisableMember(ctx, "cy")
	if err != nil {
		t.Fatalf("DisableMember: %v", err)
	}
	if st != 1 {
		t.Errorf("sessions swept = %d, want 1 (counts %d %d %d)",
			st, mt, ak, nt)
	}
	if _, ok := s.Lookup(ctx, id); ok {
		t.Error("a disabled member's session still looks up")
	}
	// The mark rides the sweep: the second disable is the empty
	// sweep's refusal shape — all zeros, no error.
	mt, ak, nt, st, err = led.DisableMember(ctx, "cy")
	if err != nil || mt+ak+nt+st != 0 {
		t.Fatalf("second DisableMember = %d %d %d %d, %v; want zeros",
			mt, ak, nt, st, err)
	}
}

// The session store's transaction-internal fault paths: the arms a
// dead context cannot reach, because the transaction's begin fails
// first. Each fault is a broken sessions table or a refusing
// delete trigger on a healthy store, and the act that crosses it
// reports the fault.

// refuseSessionDeletes installs a trigger that refuses every
// delete on the sessions table.
func refuseSessionDeletes(t *testing.T, led *ledger.Store) {
	t.Helper()
	ddl := "CREATE TRIGGER refuse_sessions_del BEFORE DELETE ON sessions" +
		" BEGIN SELECT RAISE(ABORT, 'fault: session delete'); END"
	if _, err := led.DB().Exec(ddl); err != nil {
		t.Fatalf("install fault: %v", err)
	}
}

func TestSessionsMintRefusesAnEmptyMember(t *testing.T) {
	ctx := context.Background()
	_, s := sessionStore(t)
	if _, err := s.Mint(ctx, ""); err == nil {
		t.Fatal("Mint(\"\") succeeded, want an error")
	}
}

func TestSessionsMintRefusesABrokenSessionsTable(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	if _, err := led.DB().Exec("DROP TABLE sessions"); err != nil {
		t.Fatalf("drop sessions: %v", err)
	}
	if _, err := s.Mint(ctx, "cy"); err == nil {
		t.Fatal("Mint over a dropped sessions table succeeded," +
			" want an error")
	}
}

func TestSessionsMintRefusesACountItCannotRun(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	// The count reads the member column; without it the delete of
	// expired rows still runs and the count fails.
	if _, err := led.DB().Exec(
		"ALTER TABLE sessions DROP COLUMN member",
	); err != nil {
		t.Fatalf("drop member column: %v", err)
	}
	if _, err := s.Mint(ctx, "cy"); err == nil {
		t.Fatal("Mint without a member column succeeded, want an error")
	}
}

func TestSessionsMintRefusesAnEvictionItCannotRun(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	// The eviction reads id_hash; rebuild the table without it so
	// the count succeeds and the oldest-row read fails.
	for _, stmt := range []string{
		"CREATE TABLE sessions_no_hash (member TEXT NOT NULL," +
			" issued TEXT NOT NULL, expires TEXT NOT NULL)",
		"INSERT INTO sessions_no_hash SELECT member, issued, expires" +
			" FROM sessions",
		"DROP TABLE sessions",
		"ALTER TABLE sessions_no_hash RENAME TO sessions",
	} {
		if _, err := led.DB().Exec(stmt); err != nil {
			t.Fatalf("rebuild sessions: %v", err)
		}
	}
	for i := 0; i < 5; i++ {
		if _, err := led.DB().Exec(
			"INSERT INTO sessions (member, issued, expires)" +
				" VALUES ('cy', 'x', '2099-01-01T00:00:00.000000000Z')",
		); err != nil {
			t.Fatalf("seed session row: %v", err)
		}
	}
	if _, err := s.Mint(ctx, "cy"); err == nil {
		t.Fatal("Mint whose eviction cannot read succeeded," +
			" want an error")
	}
}

func TestSessionsMintRefusesAnEvictionDelete(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	for i := 0; i < 5; i++ {
		if _, err := s.Mint(ctx, "cy"); err != nil {
			t.Fatalf("Mint %d: %v", i, err)
		}
	}
	refuseSessionDeletes(t, led)
	if _, err := s.Mint(ctx, "cy"); err == nil {
		t.Fatal("Mint whose eviction delete is refused succeeded," +
			" want an error")
	}
}

func TestSessionsRevokeRefusesABrokenDelete(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	id, err := s.Mint(ctx, "cy")
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	refuseSessionDeletes(t, led)
	if err := s.Revoke(ctx, id); err == nil {
		t.Fatal("Revoke over a refused delete succeeded, want an error")
	}
}

func TestSessionsRevokeMemberRefusesABrokenDelete(t *testing.T) {
	ctx := context.Background()
	led, s := sessionStore(t)
	if _, err := s.Mint(ctx, "cy"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if _, err := s.RevokeMember(ctx, ""); err == nil {
		t.Error("RevokeMember(\"\") succeeded, want an error")
	}
	refuseSessionDeletes(t, led)
	if _, err := s.RevokeMember(ctx, "cy"); err == nil {
		t.Fatal("RevokeMember over a refused delete succeeded," +
			" want an error")
	}
}
