-- Migration v4 (#117): invitations — the two-member attestation —
-- beside the founding-cohort elevation mark and its visible event.

-- The elevation mark: non-empty when the guild brought the member
-- into the founding cohort late. The rationale rides member_events,
-- not this column — the mark is state, the event is the record.

ALTER TABLE members ADD COLUMN elevated TEXT NOT NULL DEFAULT '';

-- Member events: the visible ledger events about a member that are
-- not money (the journal's job). Phase 0 writes one kind — the
-- elevation, with the assembly decision as its detail. Append-only,
-- like everything else that is a record rather than a projection.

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

-- Invitations: the two-member attestation. One row per invitation;
-- the lifecycle moves status drafted → signed → minted, guarded by
-- the WHERE clauses on the update queries — no code exists until
-- the row is signed, and a signed row mints exactly once. cosigner
-- is NULL until the second signature lands (an empty string would
-- break the foreign key to members).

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
    granted_at  TEXT NOT NULL DEFAULT ''
);

-- A minted code is unique — the code is the capability, and two
-- live invitations cannot share one. Drafts carry no code yet, so
-- the uniqueness is partial.

CREATE UNIQUE INDEX IF NOT EXISTS invitations_code
ON invitations(code) WHERE code <> '';

-- The attested fields are immutable. An UPDATE may move the
-- lifecycle (cosigner, status, the timestamps, the code) — never
-- rewrite who vouched for whom, for whom, or why.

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

-- An invitation is a record: the lifecycle moves it forward, and
-- nothing erases it.

CREATE TRIGGER IF NOT EXISTS invitations_no_delete
BEFORE DELETE ON invitations
BEGIN
    SELECT RAISE(ABORT, 'ledger: invitations are append-only records');
END;
