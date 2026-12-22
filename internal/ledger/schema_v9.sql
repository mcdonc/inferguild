-- Migration v9 (#228): the invitation grant's recorded fingerprint
-- carries the token word, not the key one. The column holds the
-- minted member token's SHA-256 hex — the same value key_hash held;
-- the rename answers the vocabulary, not the storage. RENAME COLUMN
-- keeps every granted row's fingerprint exactly where it was.

ALTER TABLE invitations RENAME COLUMN key_hash TO token_hash;
