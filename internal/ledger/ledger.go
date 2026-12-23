// Package ledger is the guildhall's mutual-credit store (issue #32):
// members, their floors, and the append-only double-entry journal
// every balance replays from. DESIGN.md's architecture sketch: the
// journal is the source of truth — balances are a projection, so the
// storage engine stays swappable by replay.
//
// The query layer is generated: sqlc compiles internal/ledger/
// queries.sql against schema.sql — the single source, embedded as
// migration v1 — and emits internal/ledger/queries, so placeholders,
// column names, and types are checked at generate time, never at
// runtime. The hand-rolled half is the discipline around the
// queries: the DSN pragmas (verified at open, not assumed), the
// write lock, and the migration machinery.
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
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	// schema.sql — migration v1 rides the binary, not the disk
	_ "embed"
	_ "modernc.org/sqlite" // registers the "sqlite" driver: pure Go, no cgo

	"github.com/mcdonc/inferguild/internal/ledger/queries"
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
// serialization, one connection. Every method is safe for concurrent
// use: writes append under the write lock, and the single connection
// means a statement never observes another's half-done work.
type Store struct {
	db *sql.DB
	q  *queries.Queries
	// mu is the write discipline's convention; the single connection
	// is its enforcement. Both exist so the rule is visible in the
	// code and true in the pool.
	mu sync.Mutex
}

// Open creates or opens the ledger at path and brings it to the
// latest schema version. The pragmas are set per connection (the
// DSN) and verified after open: WAL, busy_timeout, foreign keys, and
// recursive_triggers are facts the store checks, not assumptions it
// carries.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("ledger: open needs a path, not an empty string")
	}
	// The path is interpolated into a file: DSN, so its
	// metacharacters would silently address the wrong file: "a?b"
	// opens "a", "%2F" percent-decodes. Failing loudly beats the
	// wrong ledger.
	if strings.ContainsAny(path, "?#%") {
		return nil, fmt.Errorf(
			"ledger: open %q: a path may not contain '?', '#', or '%%' — they are "+
				"DSN metacharacters",
			path,
		)
	}
	dsn := fmt.Sprintf(
		"file:%s?_pragma=busy_timeout(%d)&_pragma=journal_mode(WAL)&_pragma="+
			"foreign_keys(1)&_pragma=recursive_triggers(1)",
		path,
		busyTimeout.Milliseconds(),
	)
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
	return &Store{db: db, q: queries.New(db)}, nil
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

// schemaSQL is the store's current schema, whole: sqlc parses
// this file, so the generated queries and the applied schema
// cannot drift apart. The store does not execute it — a store
// reaches this shape by applying the frozen v1 text (schema_v1.sql)
// and then every later migration, in order; a fresh store applies
// them all at first open and lands on exactly this schema.
//
//go:embed schema.sql
var schemaSQL string

// schemaV1SQL is migration v1, frozen: the journal exactly as #32
// shipped it, before the per-job index. Migration texts never
// change after release — a ledger that already recorded v1 skips
// it, so an edited v1 would reach only fresh stores. schema.sql is
// the current schema; this file is history.
//
//go:embed schema_v1.sql
var schemaV1SQL string

// schemaV4SQL is migration v4 (#117): the invitations table — the
// two-member attestation — beside the founding-cohort elevation
// mark on members and its visible member_events record. Frozen at
// release like every migration text; schema.sql is the current
// shape this composes into.
//
//go:embed schema_v4.sql
var schemaV4SQL string

// schemaV5SQL is migration v5 (#119): model proposals — the node's
// draft catalog entry, queued hall-side until the founder blesses
// or refuses it. Frozen at release like every migration text;
// schema.sql is the current shape this composes into.
//
//go:embed schema_v5.sql
var schemaV5SQL string

// schemaV6SQL is migration v6 (#133): the metered row's token
// column — the API key's label the row names. Frozen at
// release like every migration text; schema.sql is the current
// shape this composes into.
//
//go:embed schema_v6.sql
var schemaV6SQL string

// schemaV7SQL is migration v7 (#120): the grant's key fingerprint —
// the accepted account answers through the attestation chain, down
// to the key it minted. Frozen at release like every migration
// text; schema.sql is the current shape this composes into.
//
//go:embed schema_v7.sql
var schemaV7SQL string

// schemaV9SQL is migration v9 (#228): the grant's recorded
// fingerprint carries the token word — a RENAME COLUMN of v7's
// key_hash to token_hash, the same value under the renamed word.
// Frozen at release like every migration text; schema.sql is the
// current shape this composes into.
//
//go:embed schema_v9.sql
var schemaV9SQL string

// schemaV10SQL is migration v10 (#232): the credential tables —
// member tokens and API keys by hash, node tokens in the tokens
// file's own shape. The operator's files demote to deploy-time
// artifacts; the ledger becomes the single source of truth. Frozen
// at release like every migration text; schema.sql is the current
// shape this composes into.
//
//go:embed schema_v10.sql
var schemaV10SQL string

// schemaV11SQL is migration v11 (#232): the seed-once marker —
// the credstore_seeds table the importers write in the same
// transaction as the rows they seed, so a credential a revoke
// removed cannot come back with the next boot.
//
//go:embed schema_v11.sql
var schemaV11SQL string

// schemaV12SQL is migration v12 (#257): the metered row's
// cached-token count — the engine's measured prefix-cache hits
// beside the node's prompt and output, the audit half of the
// cache discount. Frozen at release like every migration text;
// schema.sql is the current shape this composes into.
//
//go:embed schema_v12.sql
var schemaV12SQL string

// schemaV8SQL is migration v8 (#122): the absence doorbell's memory
// — the sweep's observed last-seens, the open episodes, and the
// owner-mail daily cap, persisted so a restart loses nothing.
// Operational state, not records: the sweep rewrites and deletes
// these rows as the truth they name moves. Frozen at release like
// every migration text; schema.sql is the current shape this
// composes into.
//
//go:embed schema_v8.sql
var schemaV8SQL string

// journalJobIndex is migration v2 (#34): one entry per job, when
// the entry carries one — a double-post on a terminal path refuses
// instead of double-billing. IF NOT EXISTS keeps a concurrent
// first-open benign, like every migration. Applied to a ledger
// that already holds two entries for one job it fails loudly: the
// data is wrong, and the operator repairs it, not the store.
const journalJobIndex = `CREATE UNIQUE INDEX IF NOT EXISTS journal_job
ON journal(job) WHERE job <> ''`

// plausibilityColumns is migration v3 (#36): the verdict columns.
// journal.voided marks an entry whose credit leg earned nothing —
// a throughput-plausibility burn: the debit stands, the credit is
// audit-only, and the balances sum dips below zero by the voided
// amount. metered_jobs.sharpened marks the row the verdict was
// measured on, recorded per node.
const plausibilityColumns = `ALTER TABLE journal ADD COLUMN voided` +
	` INTEGER NOT NULL DEFAULT 0;
ALTER TABLE metered_jobs ADD COLUMN sharpened INTEGER NOT NULL DEFAULT 0;`

// migrations[i] is schema version i+1, applied inside one
// transaction together with its version row. The catalog is
// versioned; the ledger's store is too. Concurrency: the v1/v2
// DDL is IF NOT EXISTS, so the loser of two processes racing a
// fresh store's first open is benign; v3's, v4's, v6's ALTERs, and
// v9's RENAME COLUMN have no such form, and their loser fails Open
// loudly (duplicate column) — a boot failure to fix, never
// corruption.
var migrations = []string{
	schemaV1SQL, journalJobIndex, plausibilityColumns, schemaV4SQL,
	schemaV5SQL, schemaV6SQL, schemaV7SQL, schemaV8SQL, schemaV9SQL,
	schemaV10SQL, schemaV11SQL, schemaV12SQL,
}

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
		err := db.QueryRow(
			"SELECT 1 FROM schema_migrations WHERE version = ?",
			version,
		).
			Scan(&one)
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
		if _, err := tx.Exec(
			"INSERT OR IGNORE INTO schema_migrations"+
				" (version, applied_at) VALUES (?, ?)",
			version, formatTS(time.Now()),
		); err != nil {
			tx.Rollback()
			return fmt.Errorf("record migration v%d: %w", version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration v%d: %w", version, err)
		}
	}
	return nil
}

// EnsureMember records a member idempotently. The relay's Identify
// names a member per request ("dev" in the dev loop) and the guild
// grows one member at a time; a member with no floor row uses the
// caller's default (config's assembly number — #34's seam).
func (s *Store) EnsureMember(name string) error {
	if name == "" {
		return fmt.Errorf("ledger: member needs a name, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.EnsureMember(context.Background(), queries.EnsureMemberParams{
		Name: name, Created: formatTS(time.Now()),
	}); err != nil {
		return fmt.Errorf("ledger: ensure member %s: %w", name, err)
	}
	return nil
}

// Members lists the member names in creation order.
// DB hands the store's connection handle to the credential stores
// (#232): one connection, one write discipline, and the generated
// queries bound to it run under the same lock as every ledger act.
func (s *Store) DB() *sql.DB { return s.db }

// WithTx runs fn inside one transaction on the store's connection,
// under the write lock. fn gets the generated queries bound to the
// transaction, so a multi-table act is one transaction or none (#232).
func (s *Store) WithTx(fn func(q *queries.Queries) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("ledger: tx begin: %w", err)
	}
	if err := fn(s.q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ErrInvitationSpent is GrantRedeemed's answer when the once-gate
// loses: the code granted to someone else between the redeem's
// checks and the grant. The transaction rolls back with it, so the
// loser leaves no member row and no token row behind.
var ErrInvitationSpent = errors.New("ledger: invitation already granted")

// GrantRedeemed runs the join mint as one transaction (#232): the
// member row, the member token's hash, and the grant row. Before
// #232 the handler ran the three writes apart and undid the token by
// hand when the grant lost the race — an undo that was a write of
// its own, and a failed undo left a live token nobody owned. The
// once-gate is the grant's UPDATE ... WHERE granted_at = ”: zero
// rows is the loser, and the rollback takes the token insert with it.
func (s *Store) GrantRedeemed(invID int64, member, tokenHash string) error {
	if member == "" {
		return fmt.Errorf("ledger: redeem needs a member, not an empty string")
	}
	if tokenHash == "" {
		return fmt.Errorf(
			"ledger: redeem invitation %d needs the minted token's fingerprint",
			invID)
	}
	return s.WithTx(func(q *queries.Queries) error {
		now := formatTS(time.Now())
		ctx := context.Background()
		if err := q.EnsureMember(ctx, queries.EnsureMemberParams{
			Name: member, Created: now,
		}); err != nil {
			return fmt.Errorf("ledger: redeem member %s: %w", member, err)
		}
		if err := q.InsertMemberToken(ctx, queries.InsertMemberTokenParams{
			TokenHash: tokenHash, Member: member, Issued: now,
		}); err != nil {
			return fmt.Errorf("ledger: redeem token: %w", err)
		}
		rows, err := q.GrantInvitation(ctx, queries.GrantInvitationParams{
			GrantedAt: now, TokenHash: tokenHash, ID: invID, Expires: now,
		})
		if err != nil {
			return fmt.Errorf("ledger: grant invitation %d: %w", invID, err)
		}
		if rows == 0 {
			return ErrInvitationSpent
		}
		return nil
	})
}

// DisableMember sweeps one member's credentials across the three
// credential tables in one transaction (#232): member tokens, API
// keys, linked nodes. The counts are the rows each sweep removed;
// a zero is a normal answer for a member without that kind.
func (s *Store) DisableMember(member string) (int, int, int, error) {
	if member == "" {
		return 0, 0, 0, fmt.Errorf(
			"ledger: disable needs a member, not an empty string")
	}
	var mt, ak, nt int64
	err := s.WithTx(func(q *queries.Queries) error {
		ctx := context.Background()
		var err error
		if mt, err = q.DeleteMemberTokensByMember(ctx, member); err != nil {
			return err
		}
		if ak, err = q.DeleteApiKeysByMember(ctx, member); err != nil {
			return err
		}
		if nt, err = q.DeleteNodeTokensByMember(ctx, member); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("ledger: disable %s: %w", member, err)
	}
	return int(mt), int(ak), int(nt), nil
}

// Members lists the member names in creation order.
func (s *Store) Members() ([]string, error) {
	names, err := s.q.ListMembers(context.Background())
	if err != nil {
		return nil, fmt.Errorf("ledger: members: %w", err)
	}
	return names, nil
}

// SetFloor records a member's floor — the assembly's number, negative
// or zero — and writes it as a floor_set member event (#261), the
// way Elevate writes its elevate. The event clears the
// floor_exhausted flag the gate writes: the marker reads "the latest
// event is the flag," so the assembly's remedy — moving the floor —
// stands between the flag and the marker, clearing it and resetting
// the flag's dedup streak. The member must exist: a floor on a ghost
// member is an operator typo and must not succeed silently (the
// floors foreign key refuses it before any event is written).
func (s *Store) SetFloor(member string, groats int64) error {
	if member == "" {
		return fmt.Errorf("ledger: floor needs a member, not an empty string")
	}
	if groats > 0 {
		return fmt.Errorf(
			"ledger: floor %d for %s: a floor is negative or zero — accounts start "+
				"at zero and spend down",
			groats,
			member,
		)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.SetFloor(context.Background(), queries.SetFloorParams{
		Member: member, Groats: groats,
	}); err != nil {
		return fmt.Errorf("ledger: floor %d for %s: %w", groats, member, err)
	}
	// The decision is a member event, the way Elevate writes its
	// elevate (#261). It is what clears the floor_exhausted flag:
	// the marker reads "latest event is the flag," so the remedy —
	// moving the floor — supersedes it and resets the dedup streak.
	if _, err := s.q.InsertMemberEvent(context.Background(),
		queries.InsertMemberEventParams{
			Ts:     formatTS(time.Now()),
			Member: member,
			Kind:   EventFloorSet,
			Detail: fmt.Sprintf("floor is now %d groats", groats),
		}); err != nil {
		return fmt.Errorf("ledger: floor %d for %s: %w", groats, member, err)
	}
	return nil
}

// Floor reads a member's per-member floor. ok is false when no floor
// row exists — the caller then applies its default (the assembly's
// number from config).
func (s *Store) Floor(member string) (groats int64, ok bool, err error) {
	if member == "" {
		return 0, false, fmt.Errorf(
			"ledger: floor needs a member, not an empty string",
		)
	}
	g, err := s.q.GetFloor(context.Background(), member)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("ledger: floor for %s: %w", member, err)
	}
	return g, true, nil
}

// EventFloorExhausted is the member_events kind for a member the
// floor gate rejected (#261): the flag that routes exhaustion to the
// assembly instead of a silent wall. The detail carries the balance
// and floor at the reject.
const EventFloorExhausted = "floor_exhausted"

// EventFloorSet is the member_events kind for the assembly moving a
// member's floor (#261) — SetFloor's record of the decision. It is
// what clears EventFloorExhausted's marker: the flag stands until a
// later event — the remedy — supersedes it.
const EventFloorSet = "floor_set"

// FlagFloorExhausted records that the floor gate rejected a member —
// the assembly's flag that their headroom is spent (#261). It is
// phase 0's stand-in for the common box's "members at their floor
// draw first": the founder sees the flag and decides — move the
// floor with `member floor`, or draw from the box by hand.
//
// Deduped per streak: a member rejected on every request would
// otherwise write one event per request. The flag is written only
// when the member's latest event is not already this one. Any later
// event resets the streak — the assembly's floor decision (SetFloor's
// floor_set) clears the marker, and so does an elevation or an
// address change. The dedup is best-effort across processes: the CLI
// and the relay are separate processes on one sqlite file, and a
// check-then-insert race can write a second row — harmless, the
// marker reads the latest.
//
// Two accepted edges. Earning writes a journal entry, not a member
// event, so a member who earns after being flagged keeps the flag,
// and a later reject in that window does not rewrite its detail — the
// flag is a historical fact and the founder reads the balance for the
// present. And the flag ensures the member (below), so one only ever
// rejected at the gate still gains a members row and shows in
// `member list`. The per-reject cost is one ensured write and one
// event read; the dedup keeps the rows down. Phase 0 accepts both.
//
// It ensures the member first. The gate can reject a first-time
// member the members table does not know yet — the gate runs ahead
// of the posting path's EnsureMember — and the flag's foreign key
// would otherwise refuse the row.
func (s *Store) FlagFloorExhausted(member, detail string) error {
	if member == "" {
		return fmt.Errorf(
			"ledger: floor flag needs a member, not an empty string",
		)
	}
	if err := s.EnsureMember(member); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	events, err := s.q.ListMemberEvents(context.Background(), member)
	if err != nil {
		return fmt.Errorf("ledger: floor flag for %s: %w", member, err)
	}
	if n := len(events); n > 0 && events[n-1].Kind == EventFloorExhausted {
		return nil // already flagged — the streak is one row
	}
	if _, err := s.q.InsertMemberEvent(context.Background(),
		queries.InsertMemberEventParams{
			Ts:     formatTS(time.Now()),
			Member: member,
			Kind:   EventFloorExhausted,
			Detail: detail,
		}); err != nil {
		return fmt.Errorf("ledger: floor flag for %s: %w", member, err)
	}
	return nil
}
