-- The ledger's queries (issue #32). sqlc compiles these against
-- schema.sql: placeholders, column names, and types are checked at
-- generate time, and the generated Go is committed. Every value is
-- a bound parameter: nothing user-derived is ever interpolated into
-- SQL text. (sqlc's sqlite parser mangles queries preceded by
-- multi-line comments, so keep annotations directly above each
-- query and prose up here only.)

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
INSERT INTO journal (ts, debit, credit, groats, kind, job, node, model)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING entry;

-- name: BalanceOf :one
SELECT COALESCE(SUM(CASE WHEN credit = ? THEN groats ELSE 0 END), 0)
     - COALESCE(SUM(CASE WHEN debit  = ? THEN groats ELSE 0 END), 0)
FROM journal;

-- name: ReplayJournal :many
SELECT debit, credit, groats FROM journal ORDER BY entry;

-- name: InsertMetered :exec
INSERT INTO metered_jobs (job, member, node, model, prompt, output, node_prompt, node_output, created)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetMetered :one
SELECT job, member, node, model, prompt, output, node_prompt, node_output
FROM metered_jobs WHERE job = ?;
