-- Migration v21 (#538): the proposal's declared facts — the
-- parameter count and the serving-box VRAM the hall's tier
-- suggestion will read (#536, once the hall lands it). The row
-- holds the member's word, never a measurement the hall took: an
-- old row reads as zero, the honest unstated value. Frozen at
-- release like every migration text; schema.sql is the current
-- shape this composes into.

ALTER TABLE model_proposals ADD COLUMN params INTEGER NOT NULL DEFAULT 0;
ALTER TABLE model_proposals ADD COLUMN vram_total_mb INTEGER NOT NULL DEFAULT 0;
