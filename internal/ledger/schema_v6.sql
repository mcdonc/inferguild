-- Migration v6 (#133): the metered row names the serving token.
-- The column carries the token's issue-time label — the app that
-- held the credential the request authenticated with — so a leak
-- is attributable to its app in the ledger, not only in the log.
-- Empty for the dev loop (-auth=false's "dev" member needs no
-- token) and for rows written before #133. Rows are append-only,
-- so this is a plain ALTER with a default: every existing row
-- reads as pre-token, which is the truth.

ALTER TABLE metered_jobs ADD COLUMN token TEXT NOT NULL DEFAULT '';
