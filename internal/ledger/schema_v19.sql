-- Migration v19 (#437): the browser session — the board's login
-- mints one and the cookie carries its ID. The row holds the ID's
-- SHA-256 hash, never the ID, the same storage story as the member
-- tokens. The member disable sweeps the member's rows with the
-- other credentials; an expired row dies at the next lookup, and
-- a lookup slides the expiry forward (rolling, thirty days).
-- Frozen at release like every migration text; schema.sql is the
-- current shape this composes into.

CREATE TABLE IF NOT EXISTS sessions (
    id_hash TEXT PRIMARY KEY,
    member  TEXT NOT NULL,
    issued  TEXT NOT NULL,
    expires TEXT NOT NULL
);
