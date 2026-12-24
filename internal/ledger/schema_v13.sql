-- Migration v13 (#263): the journal's note column — a gift's
-- optional one-line note, written by the gift verb and carried on
-- the entry like every other field. Empty for every entry written
-- before #263 and for every entry that carries no note.

ALTER TABLE journal ADD COLUMN note TEXT NOT NULL DEFAULT '';