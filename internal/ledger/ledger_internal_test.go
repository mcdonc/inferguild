package ledger

import (
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// The internal pins: the disciplines the database itself enforces
// (issue #32's "absence enforced, not promised") — the triggers, the
// foreign keys, the pragmas, and the write discipline under load.
// They reach into s.db on purpose: the point is that raw SQL cannot
// get around what the store promises.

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
// where it lives: in the database. An UPDATE or DELETE on a journal
// row fails with the trigger's error — enforced, not promised.
func TestJournalTriggersRefuseRewrites(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("alice"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if _, err := s.Append(Entry{Debit: "alice", Credit: "alice", Groats: 5, Kind: "spend", Job: "j1", Node: "n_1", Model: "m1"}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	for _, q := range []string{
		"UPDATE journal SET groats = 0",
		"DELETE FROM journal",
	} {
		if _, err := s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Fatalf("%q = %v; want the append-only trigger's refusal", q, err)
		}
	}
	// The refused rewrite left the entry as it was appended.
	if bal, err := s.Balance("alice"); err != nil || bal != 0 {
		t.Fatalf("Balance after refused rewrites = %d, %v; want 0", bal, err)
	}
	if n, err := s.entryCount(); err != nil || n != 1 {
		t.Fatalf("entryCount = %d, %v; want 1", n, err)
	}
}

// TestMeteredTriggersRefuseRewrites gives metered rows the same
// pin: written once on the terminal path, never rewritten.
func TestMeteredTriggersRefuseRewrites(t *testing.T) {
	s, _ := openInternal(t)
	if err := s.EnsureMember("dev"); err != nil {
		t.Fatalf("EnsureMember: %v", err)
	}
	if err := s.InsertMetered(Metered{Job: "job-1", Member: "dev", Node: "n_1", Model: "m1", Prompt: 1, Output: 2}); err != nil {
		t.Fatalf("InsertMetered: %v", err)
	}
	for _, q := range []string{
		"UPDATE metered_jobs SET prompt = 999",
		"DELETE FROM metered_jobs",
	} {
		if _, err := s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "written once") {
			t.Fatalf("%q = %v; want the written-once trigger's refusal", q, err)
		}
	}
	if n, err := s.meteredCount(); err != nil || n != 1 {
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
		"INSERT INTO journal (ts, debit, credit, groats, kind) VALUES ('t', 'ghost', 'alice', 1, 'spend')"); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("journal insert with ghost member = %v; want a FOREIGN KEY refusal", err)
	}
	if _, err := s.db.Exec(
		"INSERT INTO metered_jobs (job, member, node, model, prompt, output, created) VALUES ('job-1', 'ghost', 'n_1', 'm1', 1, 2, 't')"); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
		t.Fatalf("metered insert with ghost member = %v; want a FOREIGN KEY refusal", err)
	}
}

// TestPragmasVerifiedAtOpen pins both halves of "verified at open,
// not assumed": the store's own connection carries WAL, the busy
// timeout, and foreign keys — and a connection opened without the
// DSN pragmas fails verification instead of passing silently.
func TestPragmasVerifiedAtOpen(t *testing.T) {
	s, _ := openInternal(t)
	var mode string
	var bt, fk int
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil {
		t.Fatalf("busy_timeout: %v", err)
	}
	if err := s.db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if mode != "wal" || int64(bt) != busyTimeout.Milliseconds() || fk != 1 {
		t.Fatalf("pragmas = %q, %dms, fk=%d; want wal, %dms, fk=1",
			mode, bt, fk, busyTimeout.Milliseconds())
	}

	// A connection opened without the DSN pragmas must fail
	// verification: a degraded mode is a boot failure.
	bare, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "bare.db"))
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
	var n, v int64
	if err := s.db.QueryRow("SELECT COUNT(*) FROM schema_migrations").Scan(&n); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if err := s.db.QueryRow("SELECT MIN(version) FROM schema_migrations").Scan(&v); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if n != 1 || v != 1 {
		t.Fatalf("schema_migrations = %d row(s), v%d; want 1 row, v1", n, v)
	}
}

// TestMigrationsRecordedOnce pins the versioning discipline: v1 is
// recorded exactly once, and a reopen is a no-op — the version row,
// not a file's shape, is what says a migration ran.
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
				e := Entry{Groats: 1, Kind: "spend", Job: "j", Node: "n_1", Model: "m1"}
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
	if n, err := s.entryCount(); err != nil || n != goroutines*each {
		t.Fatalf("entryCount = %d, %v; want %d (a lost write is a lost entry)", n, err, goroutines*each)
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
