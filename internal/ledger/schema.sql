-- The ledger's schema (issue #32): sqlc parses this file to
-- type-check queries.sql at generate time, so the queries and the
-- schema cannot drift apart. The store does not execute it — it
-- applies the frozen migrations (schema_v1.sql, then every later
-- one) whose composition must equal this file.
--
-- Amounts are integer groats (floors instead of floats, DESIGN's
-- architecture sketch): an entry's groats are a magnitude that
-- moves from debit to credit, so direction is explicit and zero is
-- representable (a metered job that delivered nothing). kind is the
-- entry's reason — the writers own the vocabulary ("spend", "earn",
-- "void", fees later) — so an entry always says what it was for.
-- job, node, and model carry the provenance when the entry came
-- from a relayed job.
--
-- A floor is negative or zero: mutual credit starts at zero and
-- spends down; a floor above zero would be a minimum balance, not a
-- limit. Members are keyed by name — the phase-0 id (the relay's
-- Identify returns one; identity binds nodes to them).
--
-- The triggers enforce the append-only discipline in the database,
-- not by convention (#23's rule, applied to accounting). UPDATE,
-- DELETE, and REPLACE are refused (recursive_triggers is on, so
-- REPLACE's implicit delete fires the guard too). DDL — DROP
-- TRIGGER, DROP TABLE — is file ownership, outside the store's
-- promise.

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
    model  TEXT NOT NULL DEFAULT '',
    voided INTEGER NOT NULL DEFAULT 0
);

-- One entry per job, when the entry carries one: the relay's
-- terminal funnel is the only writer (#34), and a second post for
-- the same job — a refactor that reaches a terminal path twice,
-- a race — must refuse instead of double-billing. Entries without
-- a job (manual adjustments, later) are exempt.

CREATE UNIQUE INDEX IF NOT EXISTS journal_job
ON journal(job) WHERE job <> '';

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
    created     TEXT NOT NULL,
    sharpened   INTEGER NOT NULL DEFAULT 0
);

-- Metering rows are written once, on the terminal path (#33's
-- contract), and never rewritten — the node's report is audit data
-- beside the gateway's count, never a number that moves a balance.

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
