-- name: UpsertSubject :exec
-- A subject is created on first publish and never rewritten: its digest names
-- the bytes, so neither size nor kind can change.
INSERT INTO subjects (digest, size, kind)
VALUES ($1, $2, $3)
ON CONFLICT (digest) DO NOTHING;

-- name: GetSubject :one
SELECT * FROM subjects
WHERE digest = $1;

-- name: AddSubjectOwner :exec
INSERT INTO subject_owners (digest, owner_ref)
VALUES ($1, $2)
ON CONFLICT (digest, owner_ref) DO NOTHING;

-- name: ListSubjectOwners :many
SELECT owner_ref FROM subject_owners
WHERE digest = $1
ORDER BY owner_ref;

-- name: RecordProvenance :exec
INSERT INTO provenance (digest, source_type, source_ref, build_ref)
VALUES ($1, $2, $3, $4)
ON CONFLICT ON CONSTRAINT provenance_claim_unique DO NOTHING;

-- name: ListProvenance :many
SELECT * FROM provenance
WHERE digest = $1
ORDER BY recorded_at, id;

-- name: InsertEvidence :one
INSERT INTO evidence (subject_digest, type, media_type, blob_digest, metadata, created_by, repo_id)
VALUES ($1, $2, $3, $4, $5, $6, sqlc.narg('repo_id'))
RETURNING *;

-- name: ListEvidence :many
SELECT * FROM evidence
WHERE subject_digest = $1
ORDER BY created_at, id;

-- name: GetEvidence :one
-- Scoped by subject: an evidence id alone never reaches bytes.
SELECT * FROM evidence
WHERE subject_digest = $1 AND id = $2;

-- name: ListNewestEvidenceByType :many
-- The evidence a presence gate reads: the newest row of each type. A row
-- verified in another repository (repo_id set) is not this repository's.
SELECT DISTINCT ON (type) id, type FROM evidence
WHERE subject_digest = $1
  AND (repo_id IS NULL OR repo_id = $2)
ORDER BY type, created_at DESC, id DESC;

-- name: ListNewestSindriScans :many
-- The scans a severity gate reads: the newest Sindri-produced scan per
-- platform (ADR 29, ADR 30). Evidence a client attached carries {} metadata
-- and never matches; only the worker writes producer.
SELECT DISTINCT ON (coalesce(metadata->>'platform', ''))
       id, coalesce(metadata->>'platform', '')::text AS platform, metadata, created_at
FROM evidence
WHERE subject_digest = $1
  AND type = 'scan'
  AND metadata->>'producer' = 'sindri'
ORDER BY coalesce(metadata->>'platform', ''), created_at DESC, id DESC;

-- name: ListStages :many
SELECT * FROM lifecycle_stages
ORDER BY position;

-- name: GetStageByName :one
SELECT * FROM lifecycle_stages
WHERE name = $1;

-- name: UpsertStage :one
INSERT INTO lifecycle_stages (name, position)
VALUES ($1, $2)
ON CONFLICT (name) DO UPDATE
SET position = EXCLUDED.position
RETURNING *;

-- name: DeleteStagesNotIn :execrows
DELETE FROM lifecycle_stages
WHERE NOT (name = ANY (sqlc.arg('keep')::text[]));

-- name: ListStageNamesWithHistoryNotIn :many
SELECT s.name FROM lifecycle_stages s
WHERE NOT (s.name = ANY (sqlc.arg('keep')::text[]))
  AND EXISTS (SELECT 1 FROM lifecycle_events e WHERE e.stage_id = s.id)
ORDER BY s.name;

-- name: DeleteGatesForStage :exec
DELETE FROM promotion_gates
WHERE stage_id = $1;

-- name: InsertGate :exec
INSERT INTO promotion_gates (stage_id, position, rule)
VALUES ($1, $2, $3);

-- name: ListGates :many
SELECT g.id, g.stage_id, g.rule, s.name AS stage_name
FROM promotion_gates g
JOIN lifecycle_stages s ON s.id = g.stage_id
ORDER BY s.position, g.position;

-- name: ListGatesForStage :many
SELECT * FROM promotion_gates
WHERE stage_id = $1
ORDER BY position;

-- name: AppendLifecycleEvent :one
-- The only write to the ledger. There is no UPDATE or DELETE query for this
-- table, and the database refuses one (invariant I3).
INSERT INTO lifecycle_events (subject_digest, repo_id, stage_id, action, actor, reason, evidence_ids)
VALUES ($1, $2, $3, $4, $5, $6, $7)
RETURNING *;

-- name: GetCurrentState :one
SELECT * FROM lifecycle_current
WHERE subject_digest = $1 AND stage_id = $2 AND repo_id = $3;

-- name: ListCurrentApprovals :many
-- The admission decision: is exactly this digest approved for this stage in
-- any hosted repository? One indexed lookup on lifecycle_current.
SELECT c.repo_id, r.name AS repo_name, c.actor, c.reason, c.at
FROM lifecycle_current c
JOIN repositories r ON r.id = c.repo_id
WHERE c.subject_digest = sqlc.arg('subject_digest')
  AND c.stage_id = sqlc.arg('stage_id')
  AND c.action = 'approve'
ORDER BY r.name;

-- name: ListCurrentStates :many
SELECT c.action, c.actor, c.reason, c.at, r.name AS repo_name, s.name AS stage_name
FROM lifecycle_current c
JOIN repositories r ON r.id = c.repo_id
JOIN lifecycle_stages s ON s.id = c.stage_id
WHERE c.subject_digest = $1
ORDER BY s.position, r.name;

-- name: ListLifecycleEvents :many
SELECT e.id, e.action, e.actor, e.reason, e.at, e.evidence_ids, r.name AS repo_name, s.name AS stage_name
FROM lifecycle_events e
JOIN repositories r ON r.id = e.repo_id
JOIN lifecycle_stages s ON s.id = e.stage_id
WHERE e.subject_digest = $1
ORDER BY e.at, e.id;

-- name: ListAuditEvents :many
-- The audit trail (GET /api/v1/audit), newest first by id, which is stable
-- where timestamps tie. A null repo_ids means every repository, for an
-- administrator; anyone else passes the repositories they may read.
SELECT e.id, e.subject_digest, e.action, e.actor, e.reason, e.at, e.evidence_ids,
       r.name AS repo_name, s.name AS stage_name
FROM lifecycle_events e
JOIN repositories r ON r.id = e.repo_id
JOIN lifecycle_stages s ON s.id = e.stage_id
WHERE (sqlc.narg('repo_ids')::uuid[] IS NULL OR e.repo_id = ANY (sqlc.narg('repo_ids')::uuid[]))
  AND (sqlc.narg('before_id')::bigint IS NULL OR e.id < sqlc.narg('before_id')::bigint)
  AND (sqlc.narg('subject_digest')::text IS NULL OR e.subject_digest = sqlc.narg('subject_digest')::text)
  AND (sqlc.narg('stage_name')::text IS NULL OR s.name = sqlc.narg('stage_name')::text)
  AND (sqlc.narg('actor')::text IS NULL OR e.actor = sqlc.narg('actor')::text)
  AND (sqlc.narg('action')::text IS NULL OR e.action = sqlc.narg('action')::text)
  AND (sqlc.narg('since')::timestamptz IS NULL OR e.at >= sqlc.narg('since')::timestamptz)
  AND (sqlc.narg('until')::timestamptz IS NULL OR e.at < sqlc.narg('until')::timestamptz)
ORDER BY e.id DESC
LIMIT sqlc.arg('page_limit');

-- name: ListApprovedSubjectsForRescan :many
-- Every subject with a current approval, for any stage, with the
-- lowest-named hosted repository that owns it and still places it (ADR 31).
-- owner_ref is "repository:<name>" (registry.OwnerRef). Owner rows outlive a
-- placement (only GC removes them), so placement is checked with the
-- predicate of CheckPlacement (invariant I2). A subject no hosted owner
-- places is left out.
SELECT s.digest, s.kind, min(r.name)::text AS repository
FROM subjects s
JOIN subject_owners o ON o.digest = s.digest
JOIN repositories r ON o.owner_ref = 'repository:' || r.name AND r.type = 'hosted'
WHERE EXISTS (
    SELECT 1 FROM lifecycle_current c
    WHERE c.subject_digest = s.digest AND c.action = 'approve'
)
  AND (
    EXISTS (
        SELECT 1
        FROM files f
        JOIN versions v ON v.id = f.version_id
        JOIN packages p ON p.id = v.package_id
        WHERE p.repo_id = r.id
          AND f.blob_digest = s.digest
          AND f.upstream_gone_at IS NULL
    )
    OR EXISTS (
        SELECT 1 FROM tags t
        WHERE t.repo_id = r.id AND t.target_digest = s.digest
    )
    OR EXISTS (
        SELECT 1 FROM repository_blobs rb
        WHERE rb.repo_id = r.id AND rb.digest = s.digest
    )
)
GROUP BY s.digest, s.kind
ORDER BY s.digest;

-- name: CountApprovedSubjectsBySeverity :many
-- Among currently approved subjects, the number whose newest Sindri scan (per
-- platform) has at least one finding of each severity (ADR 31). The scan
-- predicate is that of ListNewestSindriScans.
WITH approved AS (
    SELECT DISTINCT subject_digest AS digest
    FROM lifecycle_current
    WHERE action = 'approve'
), newest AS (
    SELECT DISTINCT ON (e.subject_digest, coalesce(e.metadata->>'platform', ''))
           e.subject_digest, e.metadata
    FROM evidence e
    JOIN approved a ON a.digest = e.subject_digest
    WHERE e.type = 'scan'
      AND e.metadata->>'producer' = 'sindri'
    ORDER BY e.subject_digest, coalesce(e.metadata->>'platform', ''), e.created_at DESC, e.id DESC
)
SELECT sev.severity::text AS severity,
       count(DISTINCT n.subject_digest)::bigint AS subjects
FROM newest n
JOIN (VALUES ('CRITICAL'), ('HIGH'), ('MEDIUM'), ('LOW'), ('UNKNOWN')) AS sev(severity)
  ON coalesce((n.metadata->'severity_counts'->>sev.severity)::int, 0) > 0
GROUP BY sev.severity
ORDER BY sev.severity;

-- name: ListSubjectTimeline :many
-- The artifact page's read-only timeline: the ledger, attached evidence, Sindri
-- scans, and the first publish merged newest first with one cursor order
-- (at DESC, sort_rank DESC, sort_id DESC). Only repositories named in repos
-- contribute ledger events or repository-scoped evidence; subject-wide
-- evidence is visible with the subject. The ranks are fixed so the cursor is
-- stable across pages (published 1, evidence 2, scan 3, approve 4, revoke 5).
WITH entries AS (
    SELECT
        e.at,
        e.action::text AS kind,
        CASE e.action WHEN 'approve' THEN 4 ELSE 5 END AS sort_rank,
        lpad(e.id::text, 20, '0') AS sort_id,
        r.name::text AS repo_name,
        s.name::text AS stage_name,
        e.actor::text AS actor,
        e.reason::text AS reason,
        ''::text AS evidence_type,
        ''::text AS media_type,
        NULL::jsonb AS metadata
    FROM lifecycle_events e
    JOIN repositories r ON r.id = e.repo_id
    JOIN lifecycle_stages s ON s.id = e.stage_id
    WHERE e.subject_digest = sqlc.arg('digest')::text
      AND r.name = ANY(sqlc.arg('repos')::text[])
    UNION ALL
    SELECT
        ev.created_at AS at,
        CASE WHEN ev.type = 'scan' AND ev.metadata->>'producer' = 'sindri' THEN 'scan' ELSE 'evidence' END AS kind,
        CASE WHEN ev.type = 'scan' AND ev.metadata->>'producer' = 'sindri' THEN 3 ELSE 2 END AS sort_rank,
        lpad(ev.id::text, 20, '0') AS sort_id,
        COALESCE(er.name, '')::text AS repo_name,
        ''::text AS stage_name,
        ev.created_by::text AS actor,
        ''::text AS reason,
        ev.type::text AS evidence_type,
        ev.media_type::text AS media_type,
        ev.metadata
    FROM evidence ev
    LEFT JOIN repositories er ON er.id = ev.repo_id
    WHERE ev.subject_digest = sqlc.arg('digest')::text
      AND (ev.repo_id IS NULL OR er.name = ANY(sqlc.arg('repos')::text[]))
    UNION ALL
    SELECT
        sub.created_at AS at,
        'published'::text AS kind,
        1 AS sort_rank,
        '0'::text AS sort_id,
        ''::text AS repo_name,
        ''::text AS stage_name,
        ''::text AS actor,
        ''::text AS reason,
        sub.kind::text AS evidence_type,
        ''::text AS media_type,
        NULL::jsonb AS metadata
    FROM subjects sub
    WHERE sub.digest = sqlc.arg('digest')::text
)
SELECT at, kind, sort_rank, sort_id, repo_name, stage_name, actor, reason, evidence_type, media_type, metadata
FROM entries
WHERE (
    sqlc.narg('before_at')::timestamptz IS NULL
    OR (at, sort_rank, sort_id) < (
        sqlc.narg('before_at')::timestamptz,
        sqlc.narg('before_rank')::int,
        sqlc.narg('before_id')::text
    )
)
ORDER BY at DESC, sort_rank DESC, sort_id DESC
LIMIT sqlc.arg('page_limit');
