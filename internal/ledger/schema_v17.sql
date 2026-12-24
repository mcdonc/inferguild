-- Migration v17 (#270): the commitment tracker's buckets — the
-- capacity ad is a commitment, and this table is how the guildhall
-- measures it across restarts. One row per node per hour: the ad-up
-- time, the ad-active (offered) time, the jobs the node completed,
-- the in-flight jobs its own session end cut, and the churn — ad
-- state flips and session ends. Operational state, not records: the
-- tracker rewrites rows in place as eras bank, and deletes the rows
-- the thirty-day window has aged out. No append-only trigger — the
-- journal and the immutable records answer the audit questions; this
-- table only keeps the window across a restart.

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