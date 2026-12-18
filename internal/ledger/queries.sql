-- The ledger's queries (issue #32). sqlc compiles these against
-- schema.sql; see sqlc.yaml for the rules this file follows.

-- name: EnsureMember :exec
INSERT OR IGNORE INTO members (name, created) VALUES (?, ?);

-- name: ListMembers :many
SELECT name FROM members ORDER BY created, name;

-- name: SetFloor :exec
INSERT INTO floors (member, groats) VALUES (?, ?)
ON CONFLICT (member) DO UPDATE SET groats = excluded.groats;

-- name: GetFloor :one
SELECT groats FROM floors WHERE member = ?;

-- name: AppendEntry :one
INSERT INTO journal (ts, debit, credit, groats, kind, job, node, model, voided)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING entry;

-- name: BalanceOf :one
SELECT COALESCE(SUM(CASE WHEN credit = ? AND voided = 0 THEN groats ELSE 0 END), 0)
     - COALESCE(SUM(CASE WHEN debit  = ? THEN groats ELSE 0 END), 0)
FROM journal;

-- name: EarningsOf :one
SELECT CAST(COALESCE(SUM(groats), 0) AS INTEGER) FROM journal WHERE credit = ? AND voided = 0;

-- name: ReplayJournal :many
SELECT debit, credit, groats, voided FROM journal ORDER BY entry;

-- name: ListJournal :many
SELECT entry, debit, credit, groats, kind, job, node, model, voided FROM journal ORDER BY entry;

-- name: InsertMetered :exec
INSERT INTO metered_jobs (job, member, node, model, prompt, output, node_prompt, node_output, created, sharpened)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMetered :one
SELECT job, member, node, model, prompt, output, node_prompt, node_output, sharpened
FROM metered_jobs WHERE job = ?;
