-- Migration v11 (#232): the seed-once marker. The pre-#232 JSON
-- stores can ride into the ledger as boot-time seeds, and a seed
-- must land exactly once — a revoke followed by a reboot with the
-- same file must not bring the credential back. One row per
-- credential table, written in the same transaction as the rows
-- it seeded; the importer refuses a table that already holds its
-- marker.

CREATE TABLE IF NOT EXISTS credstore_seeds (
    store  TEXT PRIMARY KEY,
    seeded TEXT NOT NULL
);
