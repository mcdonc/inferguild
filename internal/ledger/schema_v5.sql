-- Migration v5 (#119): model proposals — the node's draft catalog
-- entry, queued hall-side until the founder blesses or refuses it.
-- One open draft per member+model; a re-proposal replaces the
-- draft in place; a decided row is a record, immutable by trigger.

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
    decided_at  TEXT NOT NULL DEFAULT ''
);

CREATE UNIQUE INDEX IF NOT EXISTS model_proposals_open
ON model_proposals(member, model) WHERE status = 'pending';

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
