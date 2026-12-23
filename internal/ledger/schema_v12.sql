-- Migration v12 (#257): the metered row's cached-token count. The
-- engine reports how many prompt tokens it served from its prefix
-- cache, and the gateway discounts those from the billed prompt.
-- This column keeps the engine's measured count beside the node's
-- prompt and output — the audit half of the discount. NULL when no
-- report arrived (a dead job), like node_prompt and node_output,
-- and for every row written before #257.

ALTER TABLE metered_jobs ADD COLUMN node_cached INTEGER;