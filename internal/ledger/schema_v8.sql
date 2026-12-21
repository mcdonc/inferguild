-- Migration v8 (#122): the absence doorbell's memory. The sweep's
-- observations (what the hall last saw hold), the open episodes
-- (what it already rang about), and the owner-mail daily cap live
-- here so a restart loses nothing: an episode the daily cap held
-- overnight still sends the next day, and a quiet spell that
-- started before the restart still dates its mail honestly.
--
-- Operational state, not records: the sweep rewrites rows in place
-- and deletes rows for nodes, models, and resolved conditions the
-- hall no longer tracks. Nothing here answers an audit question —
-- the journal and the immutable records do that. These tables only
-- keep the sweep from re-nagging.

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
