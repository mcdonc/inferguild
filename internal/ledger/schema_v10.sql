-- Migration v10 (#232): the credential hashes move out of the
-- operator's 0600 files and into the ledger. One source of truth:
-- the hall reads and writes credentials only through this store,
-- and the acts that touch a credential and a member row at once
-- (the join redeem, the member disable) run as one transaction.
--
-- These tables are state, not history: like members and floors
-- they take updates and deletes, so they carry no append-only
-- triggers. A revocation is a delete, and the counts it returns
-- are the sweep's answer.
--
-- The node token rides the tokens file's own shape — the hub
-- compares the presented token against what a node minted — while
-- the member token and the API key ride their files' own shape:
-- SHA-256 hex, hashes only, never the secret.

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