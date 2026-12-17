// Package ledger is the guildhall's mutual-credit store (issue #32):
// members, their floors, and the append-only double-entry journal
// every balance replays from. DESIGN.md's architecture sketch: the
// journal is the source of truth — balances are a projection, so the
// storage engine stays swappable by replay.
//
// The append-only discipline is enforced by the database, not by
// convention (the #23 house rule, applied to accounting): UPDATE,
// DELETE, and REPLACE on journal rows are refused by triggers that
// RAISE(ABORT) — recursive_triggers is on, so REPLACE's implicit
// delete fires the guard too. Metering rows get the same refusal —
// they are written once, on the terminal path, and never rewritten.
// DDL (DROP TRIGGER, DROP TABLE) is file ownership, outside the
// store's promise.
//
// The store sits behind seams the relay already names —
// relay.Config.Identify (the caller-identity seam; "dev" in the dev
// loop) and identity.Store (whose tokens file stays the phase-0
// identity store; the bridge to this members table is later work).
// Phase 0 ships the store only. The writers — gateway-authoritative
// metering (#33), spend-into-debt (#34), credit rules (#35), and
// throughput plausibility (#36) — land as their own issues; nothing
// here changes relay behavior.
package ledger

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver: pure Go, no cgo
)

// busyTimeout is the cross-process patience: a lock held by another
// process (an operator's sqlite3 peek, a second guildhall
// misconfigured onto the same path) is waited out for up to 5s, then
// the wait fails loudly instead of wedging. In-process it does
// nothing — the single connection serializes everything.
const busyTimeout = 5000 * time.Millisecond

// Store is the guildhall's ledger: one SQLite file opened with the
// phase-0 disciplines (WAL, busy_timeout, foreign_keys,
// recursive_triggers) and, because the write discipline is
// serialization, one connection. Every
// method is safe for concurrent use: writes append under the write
// lock, and the single connection means a statement never observes
// another's half-done work.
type Store struct {
	db *sql.DB
	// mu is the write discipline's convention; the single connection
	// is its enforcement. Both exist so the rule is visible in the
	// code and true in the pool.
	mu sync.Mutex
}

// Open creates or opens the ledger at path and brings it to the
// latest schema version. The pragmas are set per connection (the
// DSN) and verified after open: WAL, busy_timeout, foreign keys,
// and recursive_triggers are facts the store checks, not
// assumptions it carries.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("ledger: open needs a path, not an empty string")
	}
	// The path is interpolated into a file: DSN, so its
	// metacharacters would silently address the wrong file: "a?b"
	// opens "a", "%2F" percent-decodes. Failing loudly beats the
	// wrong ledger.
	if strings.ContainsAny(path, "?#%") {
		return nil, fmt.Errorf("ledger: open %q: a path may not contain '?', '#', or '%%' — they are DSN metacharacters", path)
	}
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=recursive_triggers(1)",
		path, busyTimeout.Milliseconds())
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	// One connection serializes every statement — the write
	// discipline's teeth. WAL still earns its keep: a cross-process
	// reader (the operator's sqlite3 audit peek) never blocks the
	// guildhall's writes, and the guildhall never blocks the peek.
	db.SetMaxOpenConns(1)
	if err := verifyPragmas(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close closes the store. The WAL is checkpointed by the driver on
// the last connection close; the journal's history is the file.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("ledger: close: %w", err)
	}
	return nil
}

// verifyPragmas checks the four disciplines at open: journal_mode
// is WAL, busy_timeout is what was asked, foreign keys are on, and
// recursive_triggers is on (the append-only guards must fire on
// REPLACE's implicit delete). A wrong setting is a boot failure,
// not a degraded mode.
func verifyPragmas(db *sql.DB) error {
	var mode string
	if err := db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("read journal_mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("journal_mode is %q, want wal", mode)
	}
	var bt int
	if err := db.QueryRow("PRAGMA busy_timeout").Scan(&bt); err != nil {
		return fmt.Errorf("read busy_timeout: %w", err)
	}
	if got := time.Duration(bt) * time.Millisecond; got != busyTimeout {
		return fmt.Errorf("busy_timeout is %s, want %s", got, busyTimeout)
	}
	var fk int
	if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil {
		return fmt.Errorf("read foreign_keys: %w", err)
	}
	if fk != 1 {
		return fmt.Errorf("foreign_keys is %d, want 1", fk)
	}
	var rt int
	if err := db.QueryRow("PRAGMA recursive_triggers").Scan(&rt); err != nil {
		return fmt.Errorf("read recursive_triggers: %w", err)
	}
	if rt != 1 {
		return fmt.Errorf("recursive_triggers is %d, want 1", rt)
	}
	return nil
}

// tsLayout is a fixed-width UTC RFC3339 with nanoseconds: every
// timestamp in the store has the same length, so lexicographic
// order is time order. The journal's entry ids stay the audit
// order; ts is the human-readable second opinion.
const tsLayout = "2006-01-02T15:04:05.000000000Z07:00"

func formatTS(t time.Time) string {
	return t.UTC().Format(tsLayout)
}

// migrations[i] is schema version i+1, applied inside one
// transaction together with its version row. The catalog is
// versioned; the ledger's store is too. v1 is the phase-0 ledger:
// members, floors, the journal, and the metering rows the writers
// (#33–#36) fill.
var migrations = []string{v1Schema}

func migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for i, stmt := range migrations {
		version := int64(i + 1)
		var one int
		err := db.QueryRow("SELECT 1 FROM schema_migrations WHERE version = ?", version).Scan(&one)
		switch {
		case err == nil:
			continue // already applied
		case errors.Is(err, sql.ErrNoRows):
			// apply below
		default:
			return fmt.Errorf("read schema_migrations: %w", err)
		}
		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("begin migration v%d: %w", version, err)
		}
		if _, err := tx.Exec(stmt); err != nil {
			tx.Rollback()
			return fmt.Errorf("apply migration v%d: %w", version, err)
		}
		// The version row rides the DDL's transaction. OR IGNORE keeps
		// a concurrent first-open benign — two processes that both see
		// v1 unapplied: the DDL is IF NOT EXISTS, and the loser's
		// version row is the winner's.
		if _, err := tx.Exec("INSERT OR IGNORE INTO schema_migrations (version, applied_at) VALUES (?, ?)",
			version, formatTS(time.Now())); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration v%d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration v%d: %w", version, err)
		}
	}
	return nil
}

// v1Schema is the ledger's first shape. Amounts are integer groats
// (floors instead of floats, DESIGN's architecture sketch): an
// entry's groats are a magnitude that moves from debit to credit,
// so direction is explicit and zero is representable (a metered job
// that delivered nothing). kind is the entry's reason — the writers
// own the vocabulary ("spend", "earn", "void", fees later) — so an
// entry always says what it was for. job, node, and model carry the
// provenance when the entry came from a relayed job.
//
// A floor is negative or zero: mutual credit starts at zero and
// spends down; a floor above zero would be a minimum balance, not a
// limit. Members are keyed by name — the phase-0 id (the relay's
// Identify returns one; identity binds nodes to them).
const v1Schema = `
CREATE TABLE IF NOT EXISTS members (
	name    TEXT PRIMARY KEY,
	created TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS floors (
	member TEXT NOT NULL PRIMARY KEY REFERENCES members(name) ON DELETE CASCADE,
	groats INTEGER NOT NULL CHECK (groats <= 0)
);

CREATE TABLE IF NOT EXISTS journal (
	entry  INTEGER PRIMARY KEY AUTOINCREMENT,
	ts     TEXT NOT NULL,
	debit  TEXT NOT NULL REFERENCES members(name),
	credit TEXT NOT NULL REFERENCES members(name),
	groats INTEGER NOT NULL CHECK (groats >= 0),
	kind   TEXT NOT NULL,
	job    TEXT NOT NULL DEFAULT '',
	node   TEXT NOT NULL DEFAULT '',
	model  TEXT NOT NULL DEFAULT ''
);

CREATE TRIGGER IF NOT EXISTS journal_no_update
BEFORE UPDATE ON journal
BEGIN
	SELECT RAISE(ABORT, 'ledger: the journal is append-only');
END;

CREATE TRIGGER IF NOT EXISTS journal_no_delete
BEFORE DELETE ON journal
BEGIN
	SELECT RAISE(ABORT, 'ledger: the journal is append-only');
END;

CREATE TABLE IF NOT EXISTS metered_jobs (
	job         TEXT PRIMARY KEY,
	member      TEXT NOT NULL REFERENCES members(name),
	node        TEXT NOT NULL,
	model       TEXT NOT NULL,
	prompt      INTEGER NOT NULL,
	output      INTEGER NOT NULL,
	node_prompt INTEGER,
	node_output INTEGER,
	created     TEXT NOT NULL
);

CREATE TRIGGER IF NOT EXISTS metered_jobs_no_update
BEFORE UPDATE ON metered_jobs
BEGIN
	SELECT RAISE(ABORT, 'ledger: metered rows are written once');
END;

CREATE TRIGGER IF NOT EXISTS metered_jobs_no_delete
BEFORE DELETE ON metered_jobs
BEGIN
	SELECT RAISE(ABORT, 'ledger: metered rows are written once');
END;
`

// EnsureMember records a member idempotently. The relay's Identify
// names a member per request ("dev" in the dev loop) and the guild
// grows one member at a time; a member with no floor row uses the
// caller's default (config's moot number — #34's seam).
func (s *Store) EnsureMember(name string) error {
	if name == "" {
		return fmt.Errorf("ledger: member needs a name, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec("INSERT OR IGNORE INTO members (name, created) VALUES (?, ?)",
		name, formatTS(time.Now())); err != nil {
		return fmt.Errorf("ledger: ensure member %s: %w", name, err)
	}
	return nil
}

// Members lists the member names in creation order.
func (s *Store) Members() ([]string, error) {
	rows, err := s.db.Query("SELECT name FROM members ORDER BY created, name")
	if err != nil {
		return nil, fmt.Errorf("ledger: members: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("ledger: members: %w", err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ledger: members: %w", err)
	}
	return out, nil
}

// SetFloor records a member's floor — the moot's number, negative or
// zero. The member must exist: a floor on a ghost member is an
// operator typo and must not succeed silently.
func (s *Store) SetFloor(member string, groats int64) error {
	if member == "" {
		return fmt.Errorf("ledger: floor needs a member, not an empty string")
	}
	if groats > 0 {
		return fmt.Errorf("ledger: floor %d for %s: a floor is negative or zero — accounts start at zero and spend down", groats, member)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(
		"INSERT INTO floors (member, groats) VALUES (?, ?) ON CONFLICT(member) DO UPDATE SET groats = excluded.groats",
		member, groats); err != nil {
		return fmt.Errorf("ledger: floor %d for %s: %w", groats, member, err)
	}
	return nil
}

// Floor reads a member's per-member floor. ok is false when no floor
// row exists — the caller then applies its default (the moot's
// number from config).
func (s *Store) Floor(member string) (groats int64, ok bool, err error) {
	if member == "" {
		return 0, false, fmt.Errorf("ledger: floor needs a member, not an empty string")
	}
	var g int64
	err = s.db.QueryRow("SELECT groats FROM floors WHERE member = ?", member).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("ledger: floor for %s: %w", member, err)
	}
	return g, true, nil
}
