-- Migration v7 (#120): the account-accepted grant records the
-- minted key's fingerprint. The column carries the key's SHA-256
-- hex — the same storage form the member-keys file holds — so the
-- founder can match a ledger grant row to the keys-file entry it
-- minted, and every account answers through the attestation chain:
-- sponsor, cosigner, reason, accepted-at, key fingerprint. Empty
-- for rows granted before #120 (and never for CLI-minted keys,
-- which leave no grant row at all); the attested fields' immutability
-- trigger does not name it, so the grant's single UPDATE writes it.

ALTER TABLE invitations ADD COLUMN key_hash TEXT NOT NULL DEFAULT '';
