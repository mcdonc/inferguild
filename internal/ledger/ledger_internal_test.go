package ledger

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// The internal pins: the disciplines the database itself enforces
// (issue #32's "absence enforced, not promised") — the triggers, the
// foreign keys, the pragmas, and the write discipline under load.
// They reach into s.db on purpose: the point is that raw SQL cannot
// get around what the store promises.

// entryCount and meteredCount exist for the discipline pins: the
// concurrency test asserts every appended entry survived, which the
// zero-sum alone cannot see (a lost entry leaves the projection and
// the replay agreeing on the wrong number).
func entryCount(s *Store) (int64, error) {
	var n int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM journal").Scan(&n); err != nil {
		return 0, fmt.Errorf("ledger: entry count: %w", err)
	}
	return n, nil
}

func meteredCount(s *Store) (int64, error) {
	var n int64
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM metered_jobs",
	).Scan(&n); err != nil {
		return 0, fmt.Errorf("ledger: metered count: %w", err)
	}
	return n, nil
}

func openInternal(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

// TestJournalTriggersRefuseRewrites pins the append-only discipline
// where it lives: in the database. UPDATE, DELETE, and REPLACE on a
// journal row all fail with the trigger's error — REPLACE's implicit
// delete fires the guard only because recursive_triggers is on, so
// the INSERT OR REPLACE idiom cannot rewrite accounting history.
func TestJournalTriggersRefuseRewrites(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	id, err := s.Append(
		Entry{
			Debit:  "alice",
			Credit: "alice",
			Groats: 5,
			Kind:   "spend",
			Job:    "j1",
			Node:   "n_1",
			Model:  "m1",
		},
	)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	for _, q := range []string{
		"UPDATE journal SET groats = 0",
		"DELETE FROM journal",
		fmt.Sprintf(
			"INSERT OR REPLACE INTO journal (entry, ts, debit, credit, "+
				"groats, kind) VALUES (%d, 't2', 'alice', 'alice', 999, 'hacked')",
			id,
		),
	} {
		if _, err := s.db.Exec(q); err == nil ||
			!strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%q = %v; want the append-only trigger's refusal", q, err)
		}
	}
	// The refused rewrites left the entry as it was appended.
	if bal, err := s.Balance("alice"); err != nil || bal != 0 {
		t.Fatalf("Balance after refused rewrites = %d, %v; want 0", bal, err)
	}
	if n, err := entryCount(s); err != nil || n != 1 {
		t.Fatalf("entryCount = %d, %v; want 1", n, err)
	}
}

// TestMeteredTriggersRefuseRewrites gives metered rows the same
// pin: written once on the terminal path, never rewritten — by
// UPDATE, DELETE, or the REPLACE idiom.
func TestMeteredTriggersRefuseRewrites(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.InsertMetered(Metered{
		Job:    "job-1",
		Member: "dev",
		Node:   "n_1",
		Model:  "m1",
		Prompt: 1,
		Output: 2,
	}); err != nil {
		t.Fatalf("InsertMetered: %v", err)
	}
	for _, q := range []string{
		"UPDATE metered_jobs SET prompt = 999",
		"DELETE FROM metered_jobs",
		"INSERT OR REPLACE INTO metered_jobs (job, member, node, model, prompt, " +
			"output, created) VALUES ('job-1', 'dev', 'n_1', 'm1', 999, 999, 't2')",
	} {
		if _, err := s.db.Exec(q); err == nil ||
			!strings.Contains(err.Error(), "written once") {
			t.Fatalf("%q = %v; want the written-once trigger's refusal", q, err)
		}
	}
	if n, err := meteredCount(s); err != nil || n != 1 {
		t.Fatalf("meteredCount = %d, %v; want 1", n, err)
	}
}

// TestForeignKeysRefuseGhostMembers pins foreign_keys=ON as a fact:
// raw SQL naming an unknown member is refused by the database, not
// only by the Go validation in front of it.
func TestForeignKeysRefuseGhostMembers(t *testing.T) {
	s, _ := openInternal(t)
	for _, m := range []string{"alice", "dev"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	if _, err := s.db.Exec(
		"INSERT INTO journal (ts, debit, credit, groats, kind) VALUES ('t', " +
			"'ghost', 'alice', 1, 'spend')",
	); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf(
			"journal insert with ghost member = %v; want a FOREIGN KEY refusal",
			err,
		)
	}
	if _, err := s.db.Exec(
		"INSERT INTO metered_jobs (job, member, node, model, prompt, output, " +
			"created) VALUES ('job-1', 'ghost', 'n_1', 'm1', 1, 2, 't')",
	); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf(
			"metered insert with ghost member = %v; want a FOREIGN KEY refusal",
			err,
		)
	}
}

// TestPragmasVerifiedAtOpen pins both halves of "verified at open,
// not assumed": the store's own connection carries WAL, the busy
// timeout, foreign keys, and recursive triggers — and a connection
// opened without the DSN pragmas fails verification instead of
// passing silently.
func TestPragmasVerifiedAtOpen(t *testing.T) {
	s, _ := openInternal(t)
	var mode string
	var bt, fk, rt int
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil {
		t.Fatalf("busy_timeout: %v", err)
	}
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if err := s.db.QueryRow("PRAGMA recursive_triggers").Scan(&rt); err != nil {
		t.Fatalf("recursive_triggers: %v", err)
	}
	if mode != "wal" || int64(bt) != busyTimeout.Milliseconds() || fk != 1 ||
		rt != 1 {
		t.Fatalf("pragmas = %q, %dms, fk=%d, rt=%d; want wal, %dms, fk=1, rt=1",
			mode, bt, fk, rt, busyTimeout.Milliseconds())
	}

	// A connection opened without the DSN pragmas must fail
	// verification: a degraded mode is a boot failure.
	bare, err := sql.Open(
		"sqlite",
		"file:"+filepath.Join(t.TempDir(), "bare.db"),
	)
	if err != nil {
		t.Fatalf("open bare: %v", err)
	}
	defer bare.Close()
	if err := verifyPragmas(bare); err == nil {
		t.Fatal("verifyPragmas accepted a connection without the pragmas")
	}
}

// appliedOnce checks schema_migrations with raw SQL on purpose:
// the version row is the database's own record of what ran — the
// store's methods are not involved in the pin.
func appliedOnce(s *Store, t *testing.T) {
	t.Helper()
	var n int64
	if err := s.db.QueryRow(
		"SELECT COUNT(*) FROM schema_migrations",
	).Scan(&n); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if n != int64(len(migrations)) {
		t.Fatalf(
			"schema_migrations = %d row(s); want %d — each version recorded once",
			n,
			len(migrations),
		)
	}
	for v := 1; v <= len(migrations); v++ {
		var one int
		if err := s.db.QueryRow(
			"SELECT 1 FROM schema_migrations WHERE version = ?", v,
		).Scan(&one); err != nil {
			t.Fatalf("read migration v%d: %v", v, err)
		}
	}
}

// TestMigrationsRecordedOnce pins the versioning discipline: every
// version is recorded exactly once, and a reopen is a no-op — the
// version row, not a file's shape, is what says a migration ran.
func TestMigrationsRecordedOnce(t *testing.T) {
	s, path := openInternal(t)
	appliedOnce(s, t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	appliedOnce(s2, t)
}

// TestPreTokenRowsReadBackEmpty pins the v6 upgrade's read rule
// (#133): a ledger whose metered rows predate the token column
// opens, keeps its rows, and reads every one of them back with an
// empty label — a pre-#133 row is a pre-token row, the migration
// comment's claim.
func TestPreTokenRowsReadBackEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v5era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v5-era db: %v", err)
	}
	// Every migration through v5: the frozen texts in order.
	stmts := []string{schemaV1SQL, journalJobIndex, plausibilityColumns,
		schemaV4SQL, schemaV5SQL}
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
	for v := 1; v <= 5; v++ {
		if _, err := db.Exec(
			"INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			v, formatTS(time.Now()),
		); err != nil {
			t.Fatalf("record v%d: %v", v, err)
		}
	}
	// The v5-era row the upgrade must carry through: written raw, at
	// the v5 shape, before v6 exists to name the column it adds.
	if _, err := db.Exec(
		`INSERT INTO members (name, created, elevated) VALUES ('alice', ?, '')`,
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed member: %v", err)
	}
	if _, err := db.Exec(
		`INSERT INTO metered_jobs (job, member, node, model, prompt, output,
			node_prompt, node_output, created, sharpened)
		 VALUES ('j_old', 'alice', 'n_a', 'm', 1, 2, NULL, NULL, ?, 0)`,
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("seed v5-era row: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v5-era db: %v", err)
	}

	s, err := Open(path) // v6 applies here
	if err != nil {
		t.Fatalf("open with v6 pending: %v", err)
	}
	defer s.Close()
	row, err := s.Metered("j_old")
	if err != nil || row == nil {
		t.Fatalf("metered = %v, %v; want the seeded row", row, err)
	}
	if row.Member != "alice" || row.Prompt != 1 || row.Output != 2 {
		t.Fatalf("seeded row came through changed: %+v", row)
	}
	if row.Token != "" {
		t.Fatalf("pre-token row reads token %q, want empty", row.Token)
	}
	// And the store still writes at the v6 shape beside the old row.
	if err := s.EnsureMember("bob"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.InsertMetered(Metered{
		Job: "j_new", Member: "bob", Node: "n_a", Model: "m",
		Token: "laptop-openai",
	}); err != nil {
		t.Fatalf("insert metered: %v", err)
	}
	newRow, err := s.Metered("j_new")
	if err != nil || newRow == nil || newRow.Token != "laptop-openai" {
		t.Fatalf("post-migration row = %v, %v; want the label through", newRow, err)
	}
}

// TestV1LedgerUpgradesToPerJobIndex pins the upgrade path #34's
// guard depends on: a ledger last opened under v1 alone — the
// journal before the per-job index — gains the index on its next
// open, so the double-post refusal reaches existing stores, not
// only fresh ones.
func TestV1LedgerUpgradesToPerJobIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1era.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open v1-era db: %v", err)
	}
	if _, err := db.Exec(schemaV1SQL); err != nil {
		t.Fatalf("apply v1: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := db.Exec(
		"INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)",
		formatTS(time.Now()),
	); err != nil {
		t.Fatalf("record v1: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close v1-era db: %v", err)
	}

	s, err := Open(path) // v2 applies here
	if err != nil {
		t.Fatalf("open with v2 pending: %v", err)
	}
	defer s.Close()
	appliedOnce(s, t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if _, err := s.Append(
		Entry{Debit: "alice", Credit: "alice", Groats: 1, Kind: "spend", Job: "j1"},
	); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Append(
		Entry{Debit: "alice", Credit: "alice", Groats: 1, Kind: "spend", Job: "j1"},
	); err == nil {
		t.Fatal(
			"second append for the same job: want refusal, got nil — the index did " +
				"not reach the upgraded ledger",
		)
	}
}

// TestConcurrentAppendsNeverBusy pins the write discipline under
// load: many goroutines appending at once all succeed — no
// SQLITE_BUSY surfaces to callers — and every entry survives, which
// the zero-sum alone cannot see (a lost entry leaves the projection
// and the replay agreeing on the wrong number).
func TestConcurrentAppendsNeverBusy(t *testing.T) {
	s, _ := openInternal(t)
	for _, m := range []string{"alice", "bob"} {
		if err := s.EnsureMember(m); err != nil {
			t.Fatalf("EnsureMember %s: %v", m, err)
		}
	}
	const goroutines, each = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				e := Entry{Groats: 1, Kind: "spend",
					Job: fmt.Sprintf("j_%d_%d", g, i), Node: "n_1", Model: "m1"}
				if g%2 == 0 {
					e.Debit, e.Credit = "alice", "bob"
				} else {
					e.Debit, e.Credit = "bob", "alice"
				}
				if _, err := s.Append(e); err != nil {
					errs <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent Append: %v", err)
	}
	if n, err := entryCount(s); err != nil || n != goroutines*each {
		t.Fatalf(
			"entryCount = %d, %v; want %d (a lost write is a lost entry)",
			n,
			err,
			goroutines*each,
		)
	}
	// 4 goroutines each way, 1 groat per entry: net zero movement.
	var sum int64
	for _, m := range []string{"alice", "bob"} {
		bal, err := s.Balance(m)
		if err != nil {
			t.Fatalf("Balance(%s): %v", m, err)
		}
		if bal != 0 {
			t.Fatalf("Balance(%s) = %d; want 0", m, bal)
		}
		sum += bal
	}
	if sum != 0 {
		t.Fatalf("sum of balances = %d; want 0", sum)
	}
}

// ddlNorm makes one DDL text comparable: whitespace runs become
// single spaces, and the space sqlite leaves before an
// ALTER-appended comma goes away. Token-structural, still strict
// about everything real.
func ddlNorm(ddl string) string {
	joined := strings.Join(strings.Fields(ddl), " ")
	joined = strings.ReplaceAll(joined, " ,", ",")
	return strings.ReplaceAll(joined, " )", ")")
}

// objectsOf dumps one database's schema objects — everything
// sqlite_master holds that is not bookkeeping — as comparable
// strings. DDL text is whitespace-normalized: sqlite stores a
// CREATE as its source wrote it but appends ALTER-added columns
// inline, so byte comparison would flag equivalent schemas;
// token comparison still catches every real drift.
func objectsOf(t *testing.T, path string) []string {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT type, name, tbl_name, sql FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' AND name != 'schema_migrations'
		ORDER BY name`)
	if err != nil {
		t.Fatalf("read sqlite_master: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var typ, name, tbl, ddl string
		if err := rows.Scan(&typ, &name, &tbl, &ddl); err != nil {
			t.Fatalf("scan sqlite_master: %v", err)
		}
		out = append(out, typ+"|"+name+"|"+tbl+"|"+ddlNorm(ddl))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate sqlite_master: %v", err)
	}
	return out
}

// TestMigrationsComposeToCurrentSchema pins the two-source
// discipline mechanically: applying every migration, in order, to a
// fresh database must land on exactly the schema schema.sql
// describes. The prose in schema.sql says the composition equals
// the file; this test is the failure that fires when it stops being
// true.
func TestMigrationsComposeToCurrentSchema(t *testing.T) {
	migrated := filepath.Join(t.TempDir(), "migrated.db")
	db, err := sql.Open("sqlite", migrated)
	if err != nil {
		t.Fatalf("open migrated: %v", err)
	}
	for _, stmt := range migrations {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("apply migration: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close migrated: %v", err)
	}

	described := filepath.Join(t.TempDir(), "described.db")
	db, err = sql.Open("sqlite", described)
	if err != nil {
		t.Fatalf("open described: %v", err)
	}
	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		t.Fatalf("apply schema.sql: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close described: %v", err)
	}

	got, want := objectsOf(t, migrated), objectsOf(t, described)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf(
			"migrations compose to a different schema than "+
				"schema.sql:\nmigrations:\n%s\nschema.sql:\n%s",
			strings.Join(got, "\n"),
			strings.Join(want, "\n"),
		)
	}
}

// TestUniqueJobViolationMessage pins the driver's error text the
// reversal maps to "already reversed" (#339): two processes over one
// ledger can pass the once-gate together and collide on the per-job
// index, and the loser must report the same refusal the sequential
// path gives. The match is on the message text, so pin it here
// against the real error — a driver reword of the constraint message
// has to reach the mapping.
func TestUniqueJobViolationMessage(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	const insert = `INSERT INTO journal (ts, debit, credit, groats, kind, job)` +
		` VALUES ('t1', 'alice', 'alice', 5, 'spend', 'j1')`
	if _, err := s.db.Exec(insert); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	_, err := s.db.Exec(insert)
	if err == nil {
		t.Fatal("second insert of the same job accepted; the per-job index is gone")
	}
	if !isUniqueJobViolation(err) {
		t.Errorf(
			"isUniqueJobViolation(%v) = false; want the index's refusal matched", err,
		)
	}
}
