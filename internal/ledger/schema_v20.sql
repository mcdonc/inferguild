-- Migration v20 (#473): catalog provenance — which member's
-- blessed proposal put an entry in the Book of Rates, and under
-- which id it landed. The approval row keeps the proposal's own
-- model, but the entry can land under a namespaced --as id, and
-- this table is the only record of that choice. The member delist
-- reads it to answer "their own model". One row per approval act:
-- two members who blessed identical bytes each stand behind the
-- one entry, and a re-approval adds its own row. Operational
-- state, not records: no immutability trigger — the approval row
-- and the member events carry the history this table only points
-- at.

CREATE TABLE IF NOT EXISTS catalog_ownership (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    entry_id TEXT NOT NULL,
    member   TEXT NOT NULL REFERENCES members(name)
);

CREATE INDEX IF NOT EXISTS catalog_ownership_entry
ON catalog_ownership(entry_id);