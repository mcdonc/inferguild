-- The ledger's queries (issue #32). sqlc compiles these against
-- schema.sql; see sqlc.yaml for the rules this file follows.

-- name: EnsureMember :exec
INSERT OR IGNORE INTO members (name, created) VALUES (?, ?);

-- name: ListMembers :many
SELECT name FROM members ORDER BY created, name;

-- name: ListGuildMembers :many
SELECT name FROM members WHERE system = 0 AND disabled = '' AND name <> 'dev' ORDER BY created, name;

-- name: CountMembers :one
SELECT COUNT(*) FROM members WHERE system = 0 AND disabled = '' AND name <> 'dev';

-- name: SetMemberDisabled :execrows
UPDATE members SET disabled = ? WHERE name = ? AND disabled = '';

-- name: ClearMemberDisabled :execrows
UPDATE members SET disabled = '' WHERE name = ? AND disabled <> '';

-- name: SetFloor :exec
INSERT INTO floors (member, groats) VALUES (?, ?)
ON CONFLICT (member) DO UPDATE SET groats = excluded.groats;

-- name: GetFloor :one
SELECT groats FROM floors WHERE member = ?;

-- name: AppendEntry :one
INSERT INTO journal (ts, debit, credit, groats, kind, job, node, model, voided, note)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING entry;

-- name: BalanceOf :one
SELECT COALESCE(SUM(CASE WHEN credit = ? AND voided = 0 THEN groats ELSE 0 END), 0)
     - COALESCE(SUM(CASE WHEN debit  = ? THEN groats ELSE 0 END), 0)
FROM journal;

-- name: EarningsOf :one
SELECT CAST(COALESCE(SUM(CASE WHEN credit = ? AND kind NOT IN ('gift', 'draw', 'sweep', 'reversal') THEN groats ELSE 0 END), 0)
     - COALESCE(SUM(CASE WHEN debit = ? AND kind = 'reversal' THEN groats ELSE 0 END), 0) AS INTEGER)
FROM journal WHERE voided = 0;

-- name: ReplayJournal :many
SELECT debit, credit, groats, voided, ts FROM journal ORDER BY entry;

-- name: ListJournal :many
SELECT entry, debit, credit, groats, kind, job, node, model, voided, note FROM journal ORDER BY entry;

-- name: GetEntryByJob :one
SELECT entry, ts, debit, credit, groats, kind, job, node, model, voided, note
FROM journal WHERE job = ?;

-- name: InsertMetered :exec
INSERT INTO metered_jobs (job, member, node, model, prompt, output, node_prompt, node_output, node_cached, created, sharpened, token)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: MaxJobNum :one
SELECT CAST(COALESCE(MAX(num), 0) AS INTEGER) FROM (
    SELECT CAST(SUBSTR(job, INSTR(job, '_') + 1) AS INTEGER) AS num FROM metered_jobs
    UNION ALL
    SELECT CAST(SUBSTR(job, INSTR(job, '_') + 1) AS INTEGER) AS num FROM journal
);

-- name: GetMetered :one
SELECT job, member, node, model, prompt, output, node_prompt, node_output, node_cached, sharpened, token, created
FROM metered_jobs WHERE job = ?;

-- name: ListFlaggedJobs :many
SELECT job, member, node, model, prompt, output, node_prompt, node_output, node_cached, sharpened, token, created
FROM metered_jobs WHERE sharpened = 1 ORDER BY created, job;

-- name: GetMember :one
SELECT name, created, elevated, system, disabled FROM members WHERE name = ?;

-- name: EnsureBox :exec
INSERT INTO members (name, created, system) VALUES (?, ?, 1)
ON CONFLICT (name) DO UPDATE SET system = 1 WHERE members.system = 0;

-- name: ElevateMember :execrows
UPDATE members SET elevated = ? WHERE name = ? AND elevated = '';

-- name: InsertMemberEvent :one
INSERT INTO member_events (ts, member, kind, detail) VALUES (?, ?, ?, ?)
RETURNING id;

-- name: ListMemberEvents :many
SELECT id, ts, member, kind, detail FROM member_events
WHERE member = ? ORDER BY id;

-- name: DraftInvitation :one
INSERT INTO invitations (invitee, email, reason, sponsor, drafted_at)
VALUES (?, ?, ?, ?, ?)
RETURNING id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash;

-- name: SelfExecuteInvitation :one
INSERT INTO invitations
    (invitee, email, reason, sponsor, cosigner, status, code,
     drafted_at, cosigned_at, minted_at, expires)
VALUES (?, ?, ?, ?, ?, 'minted', ?, ?, ?, ?, ?)
RETURNING id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash;

-- name: CosignInvitation :one
UPDATE invitations
SET cosigner = ?, cosigned_at = ?, status = 'signed'
WHERE id = ? AND status = 'drafted' AND cosigner IS NULL
  AND sponsor <> ?
RETURNING id;

-- name: MintInvitation :one
UPDATE invitations
SET code = ?, minted_at = ?, expires = ?, status = 'minted'
WHERE id = ? AND status = 'signed' AND code = ''
RETURNING id;

-- name: GetInvitation :one
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations WHERE id = ?;

-- name: GetInvitationByCode :one
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations WHERE code = ? AND code <> '';

-- name: ListInvitations :many
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations ORDER BY id;

-- name: ListInvitationsFor :many
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations WHERE sponsor = ? OR cosigner = ? ORDER BY id;

-- name: ListPendingInvitations :many
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations WHERE status = 'drafted' ORDER BY id;

-- name: GrantInvitation :execrows
UPDATE invitations SET granted_at = ?, token_hash = ?
WHERE id = ? AND status = 'minted' AND granted_at = ''
  AND expires > ?;

-- name: GrantedInvitations :many
SELECT id, invitee, email, reason, sponsor, cosigner, status, code,
    drafted_at, cosigned_at, minted_at, expires, granted_at, token_hash
FROM invitations WHERE granted_at <> '' ORDER BY granted_at, id;

-- name: ProposeModel :one
INSERT INTO model_proposals
    (member, node, model, container, quant, context, engine, files,
     params, vram_total_mb, proposed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (member, model) WHERE status = 'pending' DO UPDATE SET
    node = excluded.node, container = excluded.container,
    quant = excluded.quant, context = excluded.context,
    engine = excluded.engine, files = excluded.files,
    params = excluded.params, vram_total_mb = excluded.vram_total_mb,
    proposed_at = excluded.proposed_at
RETURNING id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params,
    vram_total_mb;

-- name: GetPendingModelProposal :one
SELECT id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params, vram_total_mb
FROM model_proposals WHERE member = ? AND model = ? AND status = 'pending';

-- name: ListPendingModelProposals :many
SELECT id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params, vram_total_mb
FROM model_proposals WHERE status = 'pending' ORDER BY proposed_at, id;

-- name: ListPendingModelProposalsForModel :many
SELECT id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params, vram_total_mb
FROM model_proposals WHERE model = ? AND status = 'pending'
ORDER BY proposed_at, id;

-- name: DecideModelProposal :one
UPDATE model_proposals
SET status = ?, reason = ?, decided_at = ?
WHERE member = ? AND model = ? AND status = 'pending'
RETURNING id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params, vram_total_mb;

-- name: ListJournalForMember :many
SELECT entry, debit, credit, groats, kind, job, node, model, voided, note
FROM journal WHERE debit = ? OR credit = ?
ORDER BY entry DESC LIMIT ?;

-- name: ListModelProposalsForMember :many
SELECT id, member, node, model, container, quant, context, engine,
    files, status, reason, proposed_at, decided_at, params, vram_total_mb
FROM model_proposals WHERE member = ?
ORDER BY proposed_at DESC, id DESC;

-- name: InsertCatalogOwnership :exec
INSERT INTO catalog_ownership (entry_id, member) VALUES (?, ?);

-- name: CountCatalogOwnership :one
SELECT COUNT(*) FROM catalog_ownership
WHERE entry_id = ? AND member = ?;

-- name: ListCatalogOwners :many
SELECT member FROM catalog_ownership WHERE entry_id = ?;

-- name: DeleteCatalogOwnership :exec
DELETE FROM catalog_ownership WHERE entry_id = ?;

-- name: UpsertAbsenceSeen :exec
INSERT INTO absence_seen (node, model, last_seen) VALUES (?, ?, ?)
ON CONFLICT (node, model) DO UPDATE SET last_seen = excluded.last_seen;

-- name: ListAbsenceSeen :many
SELECT node, model, last_seen FROM absence_seen
ORDER BY node, model;

-- name: DeleteAbsenceSeenNode :exec
DELETE FROM absence_seen WHERE node = ?;

-- name: DeleteAbsenceSeenModel :execrows
DELETE FROM absence_seen WHERE node = ? AND model = ?;

-- name: UpsertAbsenceEpisode :exec
INSERT INTO absence_episodes (subject, kind, detail, opened_at, mailed_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (subject, kind) DO UPDATE
SET detail = excluded.detail,
    opened_at = excluded.opened_at,
    mailed_at = excluded.mailed_at;

-- name: GetAbsenceEpisode :one
SELECT subject, kind, detail, opened_at, mailed_at
FROM absence_episodes WHERE subject = ? AND kind = ?;

-- name: ListAbsenceEpisodes :many
SELECT subject, kind, detail, opened_at, mailed_at FROM absence_episodes
ORDER BY kind, subject;

-- name: DeleteAbsenceEpisode :exec
DELETE FROM absence_episodes WHERE subject = ? AND kind = ?;

-- name: GetAbsenceOwnerDay :one
SELECT day FROM absence_owner_mail WHERE member = ?;

-- name: SetAbsenceOwnerDay :exec
INSERT INTO absence_owner_mail (member, day) VALUES (?, ?)
ON CONFLICT (member) DO UPDATE SET day = excluded.day;

-- name: InsertMemberToken :exec
INSERT INTO member_tokens (token_hash, member, issued) VALUES (?, ?, ?)
ON CONFLICT (token_hash) DO NOTHING;

-- name: MemberTokenByHash :one
SELECT member FROM member_tokens WHERE token_hash = ?;

-- name: DeleteMemberToken :execrows
DELETE FROM member_tokens WHERE token_hash = ?;

-- name: DeleteMemberTokensByMember :execrows
DELETE FROM member_tokens WHERE member = ?;

-- name: InsertApiKey :exec
INSERT INTO api_keys (token_hash, member, label, issued) VALUES (?, ?, ?, ?)
ON CONFLICT (token_hash) DO NOTHING;

-- name: ApiKeyByHash :one
SELECT member, label FROM api_keys WHERE token_hash = ?;

-- name: DeleteApiKey :execrows
DELETE FROM api_keys WHERE token_hash = ?;

-- name: DeleteApiKeysByMember :execrows
DELETE FROM api_keys WHERE member = ?;

-- name: UpsertNodeToken :exec
INSERT INTO node_tokens (node_id, token, member, issued) VALUES (?, ?, ?, ?)
ON CONFLICT (node_id) DO UPDATE SET token = excluded.token, issued = excluded.issued;

-- name: NodeTokenByNode :one
SELECT token, member FROM node_tokens WHERE node_id = ?;

-- name: AllNodeTokens :many
SELECT node_id, token FROM node_tokens ORDER BY node_id;

-- name: UpdateNodeToken :exec
UPDATE node_tokens SET token = ? WHERE node_id = ?;

-- name: BindNodeToken :execrows
UPDATE node_tokens SET member = ? WHERE node_id = ?;

-- name: DeleteNodeToken :execrows
DELETE FROM node_tokens WHERE node_id = ?;

-- name: DeleteNodeTokenOwnedBy :execrows
DELETE FROM node_tokens WHERE node_id = ? AND member = ?;

-- name: NodeTokensByMember :many
SELECT node_id, issued FROM node_tokens WHERE member = ?
ORDER BY issued, node_id;

-- name: LastSeenForNodes :many
SELECT a.node AS node, MAX(a.last_seen) AS last_seen
FROM absence_seen a
JOIN node_tokens nt ON nt.node_id = a.node
WHERE nt.member = ?
GROUP BY a.node;

-- name: CountNodeTokensByMember :one
SELECT COUNT(*) FROM node_tokens WHERE member = ?;

-- name: InsertSession :exec
INSERT INTO sessions (id_hash, member, issued, expires) VALUES (?, ?, ?, ?)
ON CONFLICT (id_hash) DO NOTHING;

-- name: SessionByHash :one
SELECT member, expires FROM sessions WHERE id_hash = ?;

-- name: TouchSession :exec
UPDATE sessions SET expires = ? WHERE id_hash = ?;

-- name: DeleteSession :execrows
DELETE FROM sessions WHERE id_hash = ?;

-- name: DeleteSessionsByMember :execrows
DELETE FROM sessions WHERE member = ?;

-- name: DeleteExpiredSessions :execrows
DELETE FROM sessions WHERE expires <= ?;

-- name: CountSessionsByMember :one
SELECT COUNT(*) FROM sessions WHERE member = ?;

-- name: OldestSessionsForMember :many
SELECT id_hash FROM sessions WHERE member = ? ORDER BY expires, issued LIMIT ?;

-- name: DeleteNodeTokensByMember :execrows
DELETE FROM node_tokens WHERE member = ?;

-- name: ListNodeTokens :many
SELECT node_id, member FROM node_tokens ORDER BY node_id;

-- name: CountNodeTokensNoMember :one
SELECT count(*) FROM node_tokens WHERE member = '';

-- name: DeleteApiKeyByLabel :execrows
DELETE FROM api_keys WHERE member = ? AND label = ?;

-- name: InsertNodeTokenIfAbsent :exec
INSERT INTO node_tokens (node_id, token, member, issued) VALUES (?, ?, ?, ?)
ON CONFLICT (node_id) DO NOTHING;

-- name: SeedMarkerHeld :one
SELECT count(*) FROM credstore_seeds WHERE store = ?;

-- name: MarkSeeded :exec
INSERT INTO credstore_seeds (store, seeded) VALUES (?, ?)
ON CONFLICT (store) DO NOTHING;

-- name: InsertSweepLog :one
INSERT INTO sweep_log (day, ts, interval, slice_bp, keep_back, members, groats)
VALUES (?, ?, ?, ?, ?, ?, ?)
RETURNING day;

-- name: GetSweepLog :one
SELECT day, ts, interval, slice_bp, keep_back, members, groats
FROM sweep_log WHERE day = ?;

-- name: ListSweepLogs :many
SELECT day, ts, interval, slice_bp, keep_back, members, groats
FROM sweep_log ORDER BY day;

-- name: ListSweepOptOuts :many
SELECT member FROM sweep_opt_out ORDER BY member;

-- name: SetSweepOptOut :exec
INSERT INTO sweep_opt_out (member, decided) VALUES (?, ?)
ON CONFLICT (member) DO UPDATE SET decided = excluded.decided;

-- name: DeleteSweepOptOut :execrows
DELETE FROM sweep_opt_out WHERE member = ?;

-- name: GetDrawCap :one
SELECT member, cap, decided FROM draw_cap WHERE member = ?;

-- name: ListDrawCaps :many
SELECT member, cap, decided FROM draw_cap ORDER BY member;

-- name: SetDrawCap :exec
INSERT INTO draw_cap (member, cap, decided) VALUES (?, ?, ?)
ON CONFLICT (member) DO UPDATE SET cap = excluded.cap, decided = excluded.decided;

-- name: SumDrawsInWindow :one
SELECT COALESCE(SUM(groats), 0) + 0 FROM journal
WHERE kind = 'draw' AND credit = ? AND ts >= ? AND ts < ?;

-- name: CountMemberEventsInWindow :one
SELECT COUNT(*) FROM member_events
WHERE member = ? AND kind = ? AND ts >= ? AND ts < ?;

-- name: LeaderboardReleased :many
SELECT m.name AS member,
       COALESCE(SUM(CASE
           WHEN j.debit = m.name AND j.kind IN ('sweep', 'gift') THEN j.groats
           WHEN j.credit = m.name AND j.kind = 'gift' THEN -j.groats
           ELSE 0
       END), 0) + 0 AS released
FROM members m
LEFT JOIN journal j
    ON (j.debit = m.name OR j.credit = m.name)
    AND j.kind IN ('sweep', 'gift')
    AND j.voided = 0
    AND j.ts >= ? AND j.ts < ?
WHERE m.system = 0
GROUP BY m.name
ORDER BY released DESC, m.name ASC;

-- name: UpsertReliabilityBucket :exec
INSERT INTO node_reliability (node, bucket, advertised_ms, offered_ms, completed, interrupted, transitions)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (node, bucket) DO UPDATE SET
    advertised_ms = excluded.advertised_ms,
    offered_ms = excluded.offered_ms,
    completed = excluded.completed,
    interrupted = excluded.interrupted,
    transitions = excluded.transitions;

-- name: ListReliabilityBuckets :many
SELECT node, bucket, advertised_ms, offered_ms, completed, interrupted, transitions
FROM node_reliability
WHERE bucket >= ?
ORDER BY node, bucket;

-- name: DeleteReliabilityBucketsBefore :execrows
DELETE FROM node_reliability WHERE bucket < ?;
