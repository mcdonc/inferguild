-- Migration v18 (#280): the disabled mark on the member row —
-- the founder's disable (#186) leaves its state where the guild's
-- size cap can read it: a disabled member frees a slot against
-- --max-members, and a redemption re-admits the member, clearing
-- the mark in the grant's own transaction. Frozen at release like
-- every migration text; schema.sql is the current shape this
-- composes into.

ALTER TABLE members ADD COLUMN disabled TEXT NOT NULL DEFAULT '';