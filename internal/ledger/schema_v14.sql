-- Migration v14 (#264): the system flag on the member row — the
-- common box's mark. The club's own account is a member row in the
-- members table flagged system: it holds a balance, appears in the
-- journal, and receives gifts through the plain gift path, but it
-- holds no floor, binds no node, and carries no API key — it cannot
-- spend or serve, and groats leave it only by draw or assembly
-- spending. Every member row before #264 carries 0: the flag was
-- never a fact until the box arrived.

ALTER TABLE members ADD COLUMN system INTEGER NOT NULL DEFAULT 0;