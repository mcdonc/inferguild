-- Migration v16 (#266): the draw's per-member cap. The common box
-- funds a member at their floor; this table is the bound the
-- assembly sets on each member's draw. cap is the groats a member
-- may draw in one sweep interval. decided is when the assembly
-- recorded the cap. A member with no row draws at the guild's
-- default cap. The decision itself is a member_events record; this
-- table is only what the draw reads.

CREATE TABLE IF NOT EXISTS draw_cap (
    member  TEXT PRIMARY KEY REFERENCES members(name),
    cap     INTEGER NOT NULL,
    decided TEXT NOT NULL
);
