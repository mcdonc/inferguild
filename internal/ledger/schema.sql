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
-- "void", "gift", fees later) — so an entry always says what it was
-- for. job, node, and model carry the provenance when the entry came
-- from a relayed job. note is an optional one-line record on the
-- entry — the gift verb's note (#263) — empty when it carries none.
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

-- The system column is the common box's mark (#264): the club's own
-- account is a member row in the members table, flagged system, so
-- it holds a balance and receives gifts like any member — but it
-- holds no floor, binds no node, and carries no API key. Every
-- member other than the box carries 0.
--
-- The disabled column is the founder's disable mark (#186's state,
-- #280's read): a timestamp when the disable swept the member's
-- credentials, '' when the member stands. A disabled member frees
-- a slot against the guild's --max-members cap and counts nowhere;
-- a redemption re-admits the member and clears the mark in the
-- grant's own transaction (#280).

CREATE TABLE IF NOT EXISTS members (
    name     TEXT PRIMARY KEY,
    created  TEXT NOT NULL,
    elevated TEXT NOT NULL DEFAULT '',
    system   INTEGER NOT NULL DEFAULT 0,
    disabled TEXT NOT NULL DEFAULT ''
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
    voided INTEGER NOT NULL DEFAULT 0,
    note   TEXT NOT NULL DEFAULT ''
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
    sharpened   INTEGER NOT NULL DEFAULT 0,
    token       TEXT NOT NULL DEFAULT '',
    node_cached INTEGER
);

-- Metering rows are written once, on the terminal path (#33's
-- contract), and never rewritten — the node's report is audit data
-- beside the gateway's count, never a number that moves a balance.
-- token is the API key's label (#133) — the app that held the
-- credential the request authenticated with. Empty for the dev
-- loop and for rows written before #133.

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

-- Member events (#117): the visible non-money events about a
-- member — phase 0, the late-founder elevation with the assembly
-- decision as its detail. Append-only, like every record.

CREATE TABLE IF NOT EXISTS member_events (
    id     INTEGER PRIMARY KEY AUTOINCREMENT,
    ts     TEXT NOT NULL,
    member TEXT NOT NULL REFERENCES members(name),
    kind   TEXT NOT NULL,
    detail TEXT NOT NULL DEFAULT ''
);

CREATE TRIGGER IF NOT EXISTS member_events_no_update
BEFORE UPDATE ON member_events
BEGIN
    SELECT RAISE(ABORT, 'ledger: member events are append-only');
END;

CREATE TRIGGER IF NOT EXISTS member_events_no_delete
BEFORE DELETE ON member_events
BEGIN
    SELECT RAISE(ABORT, 'ledger: member events are append-only');
END;

-- Invitations (#117): the two-member attestation. One row per
-- invitation; the lifecycle moves status drafted → signed →
-- minted, guarded by the update queries' WHERE clauses — no code
-- exists until the row is signed, and a signed row mints exactly
-- once. cosigner is NULL until the second signature lands.

CREATE TABLE IF NOT EXISTS invitations (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    invitee     TEXT NOT NULL,
    email       TEXT NOT NULL,
    reason      TEXT NOT NULL,
    sponsor     TEXT NOT NULL REFERENCES members(name),
    cosigner    TEXT REFERENCES members(name),
    status      TEXT NOT NULL DEFAULT 'drafted'
                CHECK (status IN ('drafted', 'signed', 'minted')),
    code        TEXT NOT NULL DEFAULT '',
    drafted_at  TEXT NOT NULL,
    cosigned_at TEXT NOT NULL DEFAULT '',
    minted_at   TEXT NOT NULL DEFAULT '',
    expires     TEXT NOT NULL DEFAULT '',
    granted_at  TEXT NOT NULL DEFAULT '',
    token_hash    TEXT NOT NULL DEFAULT ''
);

-- A minted code is unique — the code is the capability, and two
-- live invitations cannot share one. Drafts carry no code yet, so
-- the uniqueness is partial. token_hash (#120) is the minted member
-- token's fingerprint, written by the grant — the accepted account
-- is answerable: sponsor, cosigner, reason, accepted-at, token_hash.

CREATE UNIQUE INDEX IF NOT EXISTS invitations_code
ON invitations(code) WHERE code <> '';

-- The attested fields are immutable: an UPDATE may move the
-- lifecycle (cosigner, status, timestamps, code) — never rewrite
-- who vouched for whom, for whom, or why.

CREATE TRIGGER IF NOT EXISTS invitations_attestation_immutable
BEFORE UPDATE ON invitations
WHEN OLD.invitee <> NEW.invitee
    OR OLD.email <> NEW.email
    OR OLD.reason <> NEW.reason
    OR OLD.sponsor <> NEW.sponsor
    OR OLD.drafted_at <> NEW.drafted_at
BEGIN
    SELECT RAISE(ABORT, 'ledger: the attestation is immutable');
END;

CREATE TRIGGER IF NOT EXISTS invitations_no_delete
BEFORE DELETE ON invitations
BEGIN
    SELECT RAISE(ABORT, 'ledger: invitations are append-only records');
END;

-- Model proposals (#119): the node's draft catalog entry — the
-- member's machine measures its own weights (container, files,
-- sha256, bytes) and the hall holds the draft until the founder
-- blesses it. One open draft per member+model: a re-proposal
-- (a corrected path, a re-measured set) replaces the draft in
-- place. The technical fields are the draft's body, so an UPDATE
-- may rewrite them while the row is pending; once decided, the row
-- is a record — approve and deny move it forward and nothing moves
-- it again. The declared facts (#538) — params and vram_total_mb —
-- carry the member's word, zero when unstated: the honest value,
-- never a guess.

CREATE TABLE IF NOT EXISTS model_proposals (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    member      TEXT NOT NULL REFERENCES members(name),
    node        TEXT NOT NULL,
    model       TEXT NOT NULL,
    container   TEXT NOT NULL,
    quant       TEXT NOT NULL,
    context     INTEGER NOT NULL,
    engine      TEXT NOT NULL,
    files       TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'pending'
                CHECK (status IN ('pending', 'approved', 'denied')),
    reason      TEXT NOT NULL DEFAULT '',
    proposed_at TEXT NOT NULL,
    decided_at  TEXT NOT NULL DEFAULT '',
    params      INTEGER NOT NULL DEFAULT 0,
    vram_total_mb INTEGER NOT NULL DEFAULT 0
);

-- One open draft per member+model. Decided rows keep their own
-- history — a member may propose again after a deny, and the
-- earlier decision stays readable — so the uniqueness is partial,
-- like the invitations' code.

CREATE UNIQUE INDEX IF NOT EXISTS model_proposals_open
ON model_proposals(member, model) WHERE status = 'pending';

-- A decided proposal is a record: no update may touch it, and
-- nothing erases it.

CREATE TRIGGER IF NOT EXISTS model_proposals_decided_immutable
BEFORE UPDATE ON model_proposals
WHEN OLD.status <> 'pending'
BEGIN
    SELECT RAISE(ABORT, 'ledger: a decided proposal is a record');
END;

CREATE TRIGGER IF NOT EXISTS model_proposals_no_delete
BEFORE DELETE ON model_proposals
BEGIN
    SELECT RAISE(ABORT, 'ledger: model proposals are records');
END;

-- Absence (#122): the doorbell sweep's memory, so episodes and the
-- daily cap survive a restart. Operational state, not records: the
-- sweep rewrites rows in place and deletes rows for nodes, models,
-- and resolved conditions the hall no longer tracks. Nothing here
-- answers an audit question — the journal and the immutable
-- records do that. These tables only keep the sweep from
-- re-nagging.

CREATE TABLE IF NOT EXISTS absence_seen (
    node      TEXT NOT NULL,
    model     TEXT NOT NULL DEFAULT '',
    last_seen TEXT NOT NULL,
    PRIMARY KEY (node, model)
);

-- One row per observed presence: the node's own session (model '')
-- and one row per cataloged model the node has advertised.
-- last_seen is UTC (the store's fixed-width shape) and moves
-- forward on every sweep that still observes the presence it
-- names; a row that stops moving is the absence clock.

CREATE TABLE IF NOT EXISTS absence_episodes (
    subject   TEXT NOT NULL,
    kind      TEXT NOT NULL CHECK (kind IN ('node', 'model')),
    detail    TEXT NOT NULL DEFAULT '',
    opened_at TEXT NOT NULL,
    mailed_at TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (subject, kind)
);

-- One open doorbell per subject: kind 'node' is the owner mail's
-- episode (the member's beadle gone quiet — disconnected past the
-- hold, or a cataloged slot that vanished while the node stayed
-- up), kind 'model' the founder's (a catalog promise with no
-- serving node). detail names the last serving node on the model
-- kind. mailed_at stays '' until the mail that answers the episode
-- actually left: the daily cap may hold an episode overnight, and
-- it then rides the next day's mail.

CREATE TABLE IF NOT EXISTS absence_owner_mail (
    member TEXT PRIMARY KEY,
    day    TEXT NOT NULL
);

-- The daily cap: the UTC day of the member's last owner mail,
-- whatever fired it. One owner mail per member per day, whatever
-- fires — the flap storm's ceiling.

-- The credential tables (#232): member tokens and API keys by
-- SHA-256 hash, node tokens in the tokens file's own shape. State,
-- not history: no append-only triggers, revocation is a delete.

CREATE TABLE IF NOT EXISTS member_tokens (
    token_hash TEXT PRIMARY KEY,
    member     TEXT NOT NULL,
    issued     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS api_keys (
    token_hash TEXT PRIMARY KEY,
    member     TEXT NOT NULL,
    label      TEXT NOT NULL,
    issued     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS node_tokens (
    node_id    TEXT PRIMARY KEY,
    token      TEXT NOT NULL,
    member     TEXT NOT NULL DEFAULT '',
    issued     TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS credstore_seeds (
    store  TEXT PRIMARY KEY,
    seeded TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
    id_hash TEXT PRIMARY KEY,
    member  TEXT NOT NULL,
    issued  TEXT NOT NULL,
    expires TEXT NOT NULL
);

-- The sweep's tables (#265): the public sweep log and the opt-out
-- state. The sweep_log row is the interval's proof — one row per
-- swept interval, the day's primary key the dedup that makes "each
-- interval is swept once" true across restarts and races. The log
-- is append-only like the journal: the assembly reviews it monthly.
-- sweep_opt_out is state, not records: the assembly's per-member
-- decision the sweep reads; the decision itself rides
-- member_events.

CREATE TABLE IF NOT EXISTS sweep_log (
    day       TEXT PRIMARY KEY,
    ts        TEXT NOT NULL,
    interval  TEXT NOT NULL,
    slice_bp  INTEGER NOT NULL,
    keep_back INTEGER NOT NULL,
    members   INTEGER NOT NULL,
    groats    INTEGER NOT NULL
);

-- One row per swept interval: day is the interval bucket the sweep
-- covered (the dedup key), ts is when the sweep actually ran — a
-- backfilled day carries its real run time beside the day it
-- replays. interval, slice_bp, and keep_back are the settings in
-- force at the sweep, so the assembly's monthly review sees what
-- the numbers were produced under. members and groats are the
-- sweep's totals; the per-member detail lives in the journal.

CREATE TRIGGER IF NOT EXISTS sweep_log_no_update
BEFORE UPDATE ON sweep_log
BEGIN
    SELECT RAISE(ABORT, 'ledger: the sweep log is append-only');
END;

CREATE TRIGGER IF NOT EXISTS sweep_log_no_delete
BEFORE DELETE ON sweep_log
BEGIN
    SELECT RAISE(ABORT, 'ledger: the sweep log is append-only');
END;

CREATE TABLE IF NOT EXISTS sweep_opt_out (
    member  TEXT PRIMARY KEY REFERENCES members(name),
    decided TEXT NOT NULL
);

-- The opt-out state: one row per member the assembly has exempted
-- from the sweep. decided is when the decision was recorded. The
-- default contributes — a member with no row here is swept like
-- any other. The decision itself is a member_events record; this
-- table is only what the sweep reads.

CREATE TABLE IF NOT EXISTS draw_cap (
    member  TEXT PRIMARY KEY REFERENCES members(name),
    cap     INTEGER NOT NULL,
    decided TEXT NOT NULL
);

-- The draw's per-member cap (#266): one row per member the assembly
-- has given a draw bound. cap is the groats the member may draw in
-- one sweep interval; decided is when the assembly recorded it. A
-- member with no row draws at the guild's default cap. The decision
-- itself is a member_events record; this table is only what the
-- draw reads.

-- The commitment tracker's buckets (#270): the capacity ad is a
-- commitment, and this table is how the guildhall measures it across
-- restarts. One row per node per hour: advertised_ms is the ad-up
-- time, offered_ms the ad-active time, completed and interrupted the
-- job receipts and the in-flight jobs the node's own session end
-- cut, transitions the churn — ad state flips and session ends.
-- Operational state, not records: the tracker rewrites rows in place
-- as eras bank, and deletes the rows the thirty-day window has aged
-- out. No append-only trigger — the journal and the immutable
-- records answer the audit questions; this table only keeps the
-- window across a restart.

CREATE TABLE IF NOT EXISTS node_reliability (
    node          TEXT NOT NULL,
    bucket        TEXT NOT NULL,
    advertised_ms INTEGER NOT NULL,
    offered_ms    INTEGER NOT NULL,
    completed     INTEGER NOT NULL,
    interrupted   INTEGER NOT NULL,
    transitions   INTEGER NOT NULL,
    PRIMARY KEY (node, bucket)
);

-- The catalog's provenance (#473): which member's blessed proposal
-- put an entry in the Book of Rates, and under which id it landed.
-- The approval row keeps the proposal's own model, but the entry can
-- land under a namespaced --as id, and this table is the only record
-- of that choice. The member delist reads it to answer "their own
-- model". One row per approval act: two members who blessed identical
-- bytes each stand behind the one entry, and a re-approval adds its
-- own row.

CREATE TABLE IF NOT EXISTS catalog_ownership (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    entry_id TEXT NOT NULL,
    member   TEXT NOT NULL REFERENCES members(name)
);

CREATE INDEX IF NOT EXISTS catalog_ownership_entry
ON catalog_ownership(entry_id);
