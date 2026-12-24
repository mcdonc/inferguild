-- Migration v15 (#265): the sweep's two tables — the public sweep
-- log and the opt-out state. The sweep_log row is the interval's
-- proof: one row per swept interval, the day's primary key the
-- dedup that makes "each interval is swept once" true across
-- restarts and races. The log is append-only like the journal:
-- the assembly reviews it monthly, and nothing rewrites
-- history. sweep_opt_out
-- is state, not records: the assembly's per-member decision the
-- sweep reads, the decision itself riding member_events where the
-- member's history can see it.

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
