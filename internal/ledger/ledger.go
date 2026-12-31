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
	"strconv"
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
	// now is the snapshot clock, injectable for tests (issue #433).
	// Open always sets it; the zero value is not a usable store.
	now func() time.Time
}

// Option configures a Store at construction. The one option today
// is the snapshot clock: tests inject a fixed one through the
// constructor instead of reassigning a package-level var (issue
// #433), which keeps t.Parallel honest and the store unbound from
// global state.
type Option func(*config)

// config is the resolved construction options.
type config struct {
	now func() time.Time
}

// WithClock sets the store's snapshot clock. The default is time.Now.
func WithClock(now func() time.Time) Option {
	return func(c *config) { c.now = now }
}

// applyConfig folds opts into a config, defaulting the clock to
// time.Now so the store's field is never nil. Ledger can default
// because a zero Store is unusable anyway; apikey and membertoken
// keep the nil fallback at issue time so a zero-value Map still
// issues.
func applyConfig(opts []Option) config {
	var c config
	for _, opt := range opts {
		opt(&c)
	}
	if c.now == nil {
		c.now = time.Now
	}
	return c
}

// Open creates or opens the ledger at path and brings it to the
// latest schema version. The pragmas are set per connection (the
// DSN) and verified after open: WAL, busy_timeout, foreign keys, and
// recursive_triggers are facts the store checks, not assumptions it
// carries. The ctx bounds the open's own queries — the pragma reads,
// the migrations, and the box's first write — so a boot against a
// wedged store fails loudly instead of hanging.
func Open(ctx context.Context, path string, opts ...Option) (*Store, error) {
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
	if err := verifyPragmas(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	store := &Store{db: db, q: queries.New(db), now: applyConfig(opts).now}
	if err := store.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	// The club's account is in the store from the first open (#264):
	// the box is a member row like any other, and every guard on its
	// invariants reads the flag the open leaves standing.
	if err := store.ensureBox(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: open %s: %w", path, err)
	}
	return store, nil
}

// Close closes the store. The WAL is checkpointed by the driver on
// the last connection close; the journal's history is the file.
func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("ledger: close: %w", err)
	}
	return nil
}

// queryPragma reads one SQLite pragma into dest.
func queryPragma(
	ctx context.Context,
	db *sql.DB,
	pragma string,
	dest any,
) error {
	return db.QueryRowContext(ctx, pragma).Scan(dest)
}

func verifyPragmas(ctx context.Context, db *sql.DB) error {
	var mode string
	var bt, fk, rt int
	reads := []struct {
		pragma string
		dest   any
		want   string
		got    func() string
	}{
		{
			"PRAGMA journal_mode", &mode, "wal",
			func() string { return mode },
		},
		{
			"PRAGMA busy_timeout", &bt, busyTimeout.String(),
			func() string {
				return (time.Duration(bt) * time.Millisecond).String()
			},
		},
		{
			"PRAGMA foreign_keys", &fk, "1",
			func() string { return strconv.Itoa(fk) },
		},
		{
			"PRAGMA recursive_triggers", &rt, "1",
			func() string { return strconv.Itoa(rt) },
		},
	}
	for _, check := range reads {
		if err := queryPragma(ctx, db, check.pragma, check.dest); err != nil {
			return fmt.Errorf("read %s: %w", strings.TrimPrefix(
				check.pragma, "PRAGMA "), err)
		}
		if got := check.got(); !strings.EqualFold(got, check.want) {
			return fmt.Errorf("%s is %s, want %s", strings.TrimPrefix(
				check.pragma, "PRAGMA "), got, check.want)
		}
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

// schemaV13SQL is migration v13 (#263): the journal's note column —
// the gift verb's optional one-line note, carried on the entry like
// every other field. Frozen at release like every migration text;
// schema.sql is the current shape this composes into.
//
//go:embed schema_v13.sql
var schemaV13SQL string

// schemaV14SQL is migration v14 (#264): the system flag on the member
// row — the common box's mark. The club's own account is a member row
// flagged system: it holds a balance and receives gifts like any
// member, but holds no floor, binds no node, and carries no API key.
// Frozen at release like every migration text; schema.sql is the
// current shape this composes into.
//
//go:embed schema_v14.sql
var schemaV14SQL string

// schemaV15SQL is migration v15 (#265): the sweep's two tables — the
// public sweep log (append-only, the day's primary key the dedup) and
// the opt-out state. Frozen at release like every migration text;
// schema.sql is the current shape this composes into.
//
//go:embed schema_v15.sql
var schemaV15SQL string

// schemaV16SQL is migration v16 (#266): the draw's per-member cap —
// the bound the assembly sets on each member's draw from the common
// box. Frozen at release like every migration text; schema.sql is
// the current shape this composes into.
//
//go:embed schema_v16.sql
var schemaV16SQL string

// schemaV17SQL is migration v17 (#270): the commitment tracker's
// buckets — the capacity ad measured across restarts. Operational
// state, not records: the tracker rewrites and deletes rows as eras
// bank and the window ages. Frozen at release like every migration
// text; schema.sql is the current shape this composes into.
//
//go:embed schema_v17.sql
var schemaV17SQL string

// schemaV18SQL is migration v18 (#280): the disabled mark on the
// member row — the founder's disable (#186) leaves its state where
// the guild's size cap can read it. A disabled member frees a slot
// against --max-members; a redemption re-admits the member and
// clears the mark. Frozen at release like every migration text;
// schema.sql is the current shape this composes into.
//
//go:embed schema_v18.sql
var schemaV18SQL string

// schemaV19SQL is migration v19 (#437): the browser session — the
// board's login mints one and the cookie carries its ID. The row
// holds the ID's SHA-256 hash, never the ID, the member tokens'
// own storage story. The member disable sweeps the member's rows
// with the other credentials; an expired row dies at the next
// lookup, and a lookup slides the expiry forward (rolling, thirty
// days). Frozen at release like every migration text; schema.sql
// is the current shape this composes into.
//
//go:embed schema_v19.sql
var schemaV19SQL string

// schemaV20SQL is migration v20 (#473): the catalog's provenance —
// which member's blessed proposal put an entry in the Book of Rates,
// and under which id it landed. The approval row keeps the proposal's
// own model, but the entry can land under a namespaced --as id, and
// this table is the only record of that choice. The member delist
// reads it to answer "their own model". Frozen at release like every
// migration text; schema.sql is the current shape this composes into.
//
//go:embed schema_v20.sql
var schemaV20SQL string

// schemaV21SQL is migration v21 (#538): the proposal's declared
// facts — the parameter count and the serving-box VRAM the hall's
// tier suggestion will read (#536, once the hall lands it). The
// row holds the member's word, never a measurement the hall took:
// an old row reads as zero, the honest unstated value. Frozen at
// release like every migration text; schema.sql is the current
// shape this composes into.
//
//go:embed schema_v21.sql
var schemaV21SQL string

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
	schemaV10SQL, schemaV11SQL, schemaV12SQL, schemaV13SQL,
	schemaV14SQL, schemaV15SQL, schemaV16SQL, schemaV17SQL,
	schemaV18SQL, schemaV19SQL, schemaV20SQL, schemaV21SQL,
}

func (s *Store) migrate(ctx context.Context) error {
	const createMigrations = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`
	if _, err := s.db.ExecContext(ctx, createMigrations); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	for i, stmt := range migrations {
		version := int64(i + 1)
		var one int
		err := s.db.QueryRowContext(
			ctx,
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
		err = s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("apply: %w", err)
			}
			// The version row rides the DDL's transaction. OR IGNORE keeps
			// a concurrent first-open benign — two processes that both see
			// v1 unapplied: the DDL is IF NOT EXISTS, and the loser's
			// version row is the winner's.
			if _, err := tx.ExecContext(
				ctx,
				"INSERT OR IGNORE INTO schema_migrations"+
					" (version, applied_at) VALUES (?, ?)",
				version, formatTS(time.Now()),
			); err != nil {
				return fmt.Errorf("record: %w", err)
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("migration v%d: %w", version, err)
		}
	}
	return nil
}

// EnsureMember records a member idempotently. The relay's Identify
// names a member per request ("dev" in the dev loop) and the guild
// grows one member at a time; a member with no floor row uses the
// caller's default (config's assembly number — #34's seam).
func (s *Store) EnsureMember(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("ledger: member needs a name, not an empty string")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.q.EnsureMember(ctx, queries.EnsureMemberParams{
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

// tx is the store's one transaction site: BeginTx under the write
// lock, rollback on the closure's error, commit on its success.
// WithTx wraps it for the generated queries; the migrations ride it
// directly because their DDL is not a query. A failed rollback that
// is not ErrTxDone is joined into the returned error: the
// transaction may be half-applied, and the caller must hear that.
func (s *Store) tx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("ledger: tx begin: %w", err)
	}
	if err := fn(tx); err != nil {
		if rerr := tx.Rollback(); rerr != nil &&
			!errors.Is(rerr, sql.ErrTxDone) {
			return errors.Join(
				err, fmt.Errorf("ledger: tx rollback: %w", rerr))
		}
		return err
	}
	return tx.Commit()
}

// WithTx runs fn inside one transaction on the store's connection,
// under the write lock. fn gets the generated queries bound to the
// transaction, so a multi-table act is one transaction or none (#232).
// The ctx bounds the transaction: a cancelled or deadline-passed ctx
// rolls it back and surfaces its error.
func (s *Store) WithTx(
	ctx context.Context, fn func(q *queries.Queries) error,
) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		return fn(s.q.WithTx(tx))
	})
}

// inTx is WithTx's value-returning shape: the closure returns a value
// alongside its error, and the value rides out with the commit. A
// closure error rolls the transaction back and answers the zero value.
func inTx[T any](
	s *Store, ctx context.Context,
	fn func(q *queries.Queries) (T, error),
) (T, error) {
	var zero T
	var val T
	err := s.WithTx(ctx, func(q *queries.Queries) error {
		v, err := fn(q)
		if err != nil {
			return err
		}
		val = v
		return nil
	})
	if err != nil {
		return zero, err
	}
	return val, nil
}

// ErrInvitationSpent is GrantRedeemed's answer when the once-gate
// loses: the code granted to someone else between the redeem's
// checks and the grant. The transaction rolls back with it, so the
// loser leaves no member row and no token row behind.
var ErrInvitationSpent = errors.New("ledger: invitation already granted")

// ErrGuildFull is GrantRedeemed's answer when the mint would grow
// the guild past its size cap (#280): the member is new or disabled,
// and the enabled count already holds the cap. The hall's mint
// doors check the cap before the grant for their own words, but
// that check reads the count outside the grant — two concurrent
// redemptions can both pass it and both mint, and the cap is
// bypassable by exactly the race. GrantRedeemed re-reads the count
// inside the grant's own transaction, where the write lock holds
// every other grant out, so the loser of the race is refused here
// and rolls back whole: no member row, no token, the code stays
// live for when a slot opens. maxMembers ≤ 0 disables the check.
// Precedence, the opposite of the doors' read order: the doors
// check the code's status first and the cap second, while the grant
// judges the cap before its once-gate — so a spent code for a
// growth-eligible invitee at a full cap answers this error, and a
// retry after a slot opens answers ErrInvitationSpent instead.
var ErrGuildFull = errors.New("ledger: the guild is at its member cap")

// GrantRedeemed runs the join mint as one transaction (#232): the
// member row, the member token's hash, and the grant row. Before
// #232 the handler ran the three writes apart and undid the token by
// hand when the grant lost the race — an undo that was a write of
// its own, and a failed undo left a live token nobody owned. The
// once-gate is the grant's UPDATE ... WHERE granted_at = ”: zero
// rows is the loser, and the rollback takes the token insert with it.
// The club's account is no one's invitee (#264): the mint refuses a
// system member before any row is written. The grant is also the
// re-admission (#280): an invitee the founder disabled comes back
// through a fresh invitation, and the grant clears the disabled
// mark in the same transaction — the way back in is the invitation,
// never the mark's erasure alone. maxMembers is the guild's size
// cap (#280): a mint that grows the guild past it is refused inside
// the transaction (ErrGuildFull), the backstop the doors' pre-check
// cannot lose to a race. Zero or negative disables the check.
func (s *Store) GrantRedeemed(
	ctx context.Context, invID int64, member, tokenHash string,
	maxMembers int,
) error {
	if member == "" {
		return fmt.Errorf("ledger: redeem needs a member, not an empty string")
	}
	if tokenHash == "" {
		return fmt.Errorf(
			"ledger: redeem invitation %d needs the minted token's fingerprint",
			invID)
	}
	return s.WithTx(ctx, func(q *queries.Queries) error {
		now := formatTS(time.Now())
		if err := redeemGate(ctx, q, invID, member, maxMembers); err != nil {
			return err
		}
		if err := q.EnsureMember(ctx, queries.EnsureMemberParams{
			Name: member, Created: now,
		}); err != nil {
			return fmt.Errorf("ledger: redeem member %s: %w", member, err)
		}
		// The re-admission (#280): a disabled invitee comes back
		// through this invitation, and the mark clears with the
		// grant — one transaction, so a lost once-gate leaves the
		// mark standing for the next live code.
		if _, err := q.ClearMemberDisabled(ctx, member); err != nil {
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

// redeemGate is the grant's front door, run inside the grant's own
// transaction. The club's account is no one's invitee (#264): an
// invitation to the common box would mint a member token for it, and
// the box holds no token — the flag refuses the mint before any row
// is written. The size cap's backstop (#280) lives here too: a mint
// that grows the guild (a new or disabled invitee) at the cap is
// refused inside the grant's transaction, where the write lock holds
// every other grant out until this one commits. The mint doors'
// pre-check reads the count outside the grant, and two concurrent
// redemptions can both pass it and both mint — the cap is
// bypassable by exactly that race; this read cannot lose it.
// maxMembers <= 0 disables the cap check.
func redeemGate(
	ctx context.Context,
	q *queries.Queries,
	invID int64,
	member string,
	maxMembers int,
) error {
	r, err := q.GetMember(ctx, member)
	switch {
	case err == nil && r.System != 0:
		return fmt.Errorf(
			"ledger: redeem invitation %d: %w — %s is not an invitee "+
				"and mints no member token",
			invID, ErrSystemMember, member,
		)
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("ledger: redeem: member %s: %w", member, err)
	}
	grows := errors.Is(err, sql.ErrNoRows) || (err == nil && r.Disabled != "")
	if maxMembers <= 0 || !grows {
		return nil
	}
	n, cerr := q.CountMembers(ctx)
	if cerr != nil {
		return fmt.Errorf(
			"ledger: redeem invitation %d: count members: %w", invID, cerr)
	}
	if int(n) >= maxMembers {
		return fmt.Errorf(
			"ledger: redeem invitation %d for %s: %w — %d of a cap of %d",
			invID, member, ErrGuildFull, n, maxMembers)
	}
	return nil
}

// DisableMember sweeps one member's credentials across the four
// credential tables in one transaction (#232): member tokens, API
// keys, linked nodes, browser sessions (#437) — and leaves the
// disabled mark on the member row (#280), so the guild's size cap
// reads the member as freed. A disable that sweeps nothing leaves
// the mark as it stood: the name is unknown here or the member is
// already disabled, and the refusal is the caller's. The counts
// are the rows each sweep removed; a zero is a normal answer for a
// member without that kind.
func (s *Store) DisableMember(
	ctx context.Context, member string,
) (int, int, int, int, error) {
	if member == "" {
		return 0, 0, 0, 0, fmt.Errorf(
			"ledger: disable needs a member, not an empty string")
	}
	var mt, ak, nt, st int64
	err := s.WithTx(ctx, func(q *queries.Queries) error {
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
		if st, err = q.DeleteSessionsByMember(ctx, member); err != nil {
			return err
		}
		// The mark rides the sweep's transaction: the credentials
		// gone and the slot freed are one act, not two.
		if mt+ak+nt+st > 0 {
			if _, err := q.SetMemberDisabled(ctx,
				queries.SetMemberDisabledParams{
					Disabled: formatTS(time.Now()), Name: member,
				}); err != nil {
				return fmt.Errorf("mark %s disabled: %w", member, err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("ledger: disable %s: %w", member, err)
	}
	return int(mt), int(ak), int(nt), int(st), nil
}

// Members lists the member names in creation order.
func (s *Store) Members(ctx context.Context) ([]string, error) {
	names, err := s.q.ListMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: members: %w", err)
	}
	return names, nil
}

// GuildMembers lists the guild's people in creation order: the
// enabled rows, the common box and the dev member excluded — the
// same shape the size cap counts (#280). The member roster's read
// (#509) answers with this.
func (s *Store) GuildMembers(ctx context.Context) ([]string, error) {
	names, err := s.q.ListGuildMembers(ctx)
	if err != nil {
		return nil, fmt.Errorf("ledger: guild members: %w", err)
	}
	return names, nil
}

// MemberCount counts the guild against its size cap (#280): the
// enabled member rows, the common box and the dev member excluded.
// A disabled member frees a slot and counts nowhere; the box was
// never a member of the guild; and dev is the relay's Identify
// default every hall seeds at boot — a member row like any other,
// but never one of the guild's people, so the cap's number is the
// founder's without an off-by-one. The read runs without the write
// lock, like Members and Floor: the single connection serializes it.
func (s *Store) MemberCount(ctx context.Context) (int, error) {
	n, err := s.q.CountMembers(ctx)
	if err != nil {
		return 0, fmt.Errorf("ledger: member count: %w", err)
	}
	return int(n), nil
}

// AdmitGrowth reports whether a mint for member grows the guild's
// enabled size (#280): the name has no row, or its row carries the
// disabled mark — the grant re-admits the disabled and adds the
// new. A counted member grows nothing, and so does the common box:
// the box was never a member of the guild, and the #264 gate
// refuses its redemption on its own. The cap gate reads this before
// the mint.
func (s *Store) AdmitGrowth(
	ctx context.Context, member string,
) (bool, error) {
	if member == "" {
		return false, fmt.Errorf(
			"ledger: admit growth needs a member, not an empty string")
	}
	r, err := s.q.GetMember(ctx, member)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"ledger: admit growth %s: %w", member, err)
	}
	return r.Disabled != "", nil
}

// SetFloor records a member's floor — the assembly's number, negative or
// zero. The member must exist: a floor on a ghost member is an
// operator typo and must not succeed silently. The club's account
// holds no floor (#264): it does not spend against one, and a floor
// row on the box would be a number nothing reads.
func (s *Store) SetFloor(
	ctx context.Context, member string, groats int64,
) error {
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
	r, err := s.q.GetMember(ctx, member)
	if err == nil && r.System != 0 {
		return fmt.Errorf(
			"ledger: floor %d for %s: %w — it holds no floor and does "+
				"not spend against one",
			groats,
			member,
			ErrSystemMember,
		)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		// A ghost stands for the foreign key to refuse below, as it
		// always has; a store failure is the caller's to hear.
		return fmt.Errorf("ledger: floor: member %s: %w", member, err)
	}
	if err := s.q.SetFloor(ctx, queries.SetFloorParams{
		Member: member, Groats: groats,
	}); err != nil {
		return fmt.Errorf("ledger: floor %d for %s: %w", groats, member, err)
	}
	return nil
}

// Floor reads a member's per-member floor. ok is false when no floor
// row exists — the caller then applies its default (the assembly's
// number from config).
func (s *Store) Floor(
	ctx context.Context, member string,
) (groats int64, ok bool, err error) {
	if member == "" {
		return 0, false, fmt.Errorf(
			"ledger: floor needs a member, not an empty string",
		)
	}
	g, err := s.q.GetFloor(ctx, member)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("ledger: floor for %s: %w", member, err)
	}
	return g, true, nil
}
