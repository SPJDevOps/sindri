-- name: GCCandidates :many
-- The mark phase (ADR 19). A blob is live when a root reaches it, directly or
-- through an edge; everything else older than the grace period is a
-- candidate. An edge runs from a manifest to each of its children, and from a
-- subject to each manifest that refers to it and is placed in a repository
-- that also places the subject: a signature lives as long as the image it
-- signs (ADR 32). Without the placement condition a referrer deleted from its
-- repository would stay forever, and anyone could pin bytes to an image they
-- do not own. The sweep re-checks each candidate under a row lock, so this
-- query only proposes: it never decides on its own that bytes may go.
--
-- Roots: tags, PyPI files, proxy cache hits, evidence documents and the
-- subjects they describe, every subject with ledger history, Hugging Face
-- commit manifests, and unexpired staged uploads.
-- repository_blobs is deliberately not a root: a layer uploaded and never
-- referenced by a manifest is garbage.
WITH RECURSIVE roots (digest) AS (
    SELECT target_digest FROM tags
    UNION
    SELECT blob_digest FROM files
    UNION
    SELECT blob_digest FROM remote_cache WHERE blob_digest IS NOT NULL
    UNION
    SELECT blob_digest FROM evidence
    UNION
    SELECT subject_digest FROM evidence
    UNION
    SELECT subject_digest FROM lifecycle_events
    UNION
    -- A hosted Hugging Face commit's manifest: an unpromoted commit has no
    -- ledger history to keep it alive (ADR 37).
    SELECT manifest_digest FROM versions WHERE manifest_digest IS NOT NULL
    UNION
    -- An upload waiting for the commit that places it (ADR 37 decision 9).
    SELECT blob_digest FROM hf_staged_blobs WHERE expires_at > now()
    UNION
    -- A part of an upload in flight, until its completion or its expiry.
    SELECT blob_digest FROM hf_staged_parts WHERE expires_at > now()
    UNION
    -- A xorb waiting for the commit that references it.
    SELECT blob_digest FROM hf_staged_xorbs WHERE expires_at > now()
),
edges (from_digest, to_digest) AS (
    SELECT parent_digest, child_digest FROM manifest_children
    UNION ALL
    SELECT ms.subject_digest, ms.referrer_digest
    FROM manifest_subjects ms
    WHERE EXISTS (
        SELECT 1
        FROM repository_blobs placed_referrer
        JOIN repository_blobs placed_subject
          ON placed_subject.repo_id = placed_referrer.repo_id
         AND placed_subject.digest = ms.subject_digest
        WHERE placed_referrer.digest = ms.referrer_digest
    )
),
live (digest) AS (
    SELECT digest FROM roots
    UNION
    SELECT e.to_digest
    FROM edges e
    JOIN live l ON e.from_digest = l.digest
)
SELECT b.digest, b.size, b.last_seen_at,
       EXISTS (SELECT 1 FROM manifest_children p WHERE p.parent_digest = b.digest)::bool AS is_parent
FROM blobs b
WHERE b.last_seen_at < now() - (sqlc.arg('grace_seconds')::bigint * interval '1 second')
  AND NOT EXISTS (SELECT 1 FROM live l WHERE l.digest = b.digest)
  AND (sqlc.narg('after_digest')::text IS NULL OR b.digest > sqlc.narg('after_digest')::text)
ORDER BY b.digest
LIMIT sqlc.arg('page_limit');

-- name: LockBlobForGC :one
-- Takes the row lock the sweep holds while it deletes bytes. SKIP LOCKED: a
-- row some writer holds is in use by definition, so it is skipped, not waited
-- for. expired re-reads the grace period against the row as it is now.
SELECT digest, size,
       (last_seen_at < now() - (sqlc.arg('grace_seconds')::bigint * interval '1 second'))::bool AS expired
FROM blobs
WHERE digest = sqlc.arg('digest')
FOR UPDATE SKIP LOCKED;

-- name: BlobExists :one
SELECT EXISTS (SELECT 1 FROM blobs WHERE digest = $1)::bool AS exists;

-- name: SubjectExists :one
SELECT EXISTS (SELECT 1 FROM subjects WHERE digest = $1)::bool AS exists;

-- name: LockSubjectForGC :one
-- Blocks a concurrent promotion or evidence attach, whose foreign keys need
-- a share lock on this row, until the sweep has decided.
SELECT digest FROM subjects
WHERE digest = $1
FOR UPDATE SKIP LOCKED;

-- name: GCBlobReferenced :one
-- The sweep's re-check, run under the row locks. Every reference a live blob
-- can have, counted conservatively: an edge from a dead parent still counts,
-- and the next pass collects the child once the parent has gone. A referrer
-- is held the same way for as long as some repository places both it and its
-- subject.
SELECT (
    EXISTS (SELECT 1 FROM tags WHERE target_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM files WHERE blob_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM manifest_children WHERE child_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM remote_cache WHERE blob_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM evidence WHERE blob_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM evidence WHERE subject_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM lifecycle_events WHERE subject_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM versions WHERE manifest_digest = sqlc.arg('digest'))
    OR EXISTS (SELECT 1 FROM hf_staged_blobs WHERE blob_digest = sqlc.arg('digest') AND expires_at > now())
    OR EXISTS (SELECT 1 FROM hf_staged_parts WHERE blob_digest = sqlc.arg('digest') AND expires_at > now())
    OR EXISTS (SELECT 1 FROM hf_staged_xorbs WHERE blob_digest = sqlc.arg('digest') AND expires_at > now())
    OR EXISTS (
        SELECT 1
        FROM manifest_subjects ms
        JOIN repository_blobs placed_referrer ON placed_referrer.digest = ms.referrer_digest
        JOIN repository_blobs placed_subject
          ON placed_subject.repo_id = placed_referrer.repo_id
         AND placed_subject.digest = ms.subject_digest
        WHERE ms.referrer_digest = sqlc.arg('digest')
    )
)::bool AS referenced;

-- name: GCDeleteManifestEdges :exec
DELETE FROM manifest_children WHERE parent_digest = $1;

-- name: GCDeletePlacements :exec
DELETE FROM repository_blobs WHERE digest = $1;

-- name: GCDeleteExpiredStagedBlobs :exec
-- A staged upload whose row has expired is garbage with its blob. The mark query
-- and the re-check both treat an unexpired row as a root, so only an expired row
-- can reach here with the blob (ADR 37 decision 9).
DELETE FROM hf_staged_blobs WHERE blob_digest = $1 AND expires_at <= now();

-- name: GCDeleteExpiredStagedParts :exec
-- The same for a part of an upload that never completed.
DELETE FROM hf_staged_parts WHERE blob_digest = $1 AND expires_at <= now();

-- name: GCDeleteExpiredStagedXorbs :exec
-- The same for a xorb whose commit never came.
DELETE FROM hf_staged_xorbs WHERE blob_digest = $1 AND expires_at <= now();

-- name: GCDeleteHFXorbRangesOfBlob :exec
-- A blob being collected is unplaced, so the knowledge of where xorb chunks sit
-- inside it is dead. The rows reference the blob, so they go before it.
DELETE FROM hf_xorb_ranges WHERE blob_digest = $1;

-- name: GCDeleteSubjectOwners :exec
DELETE FROM subject_owners WHERE digest = $1;

-- name: GCDeleteProvenance :exec
DELETE FROM provenance WHERE digest = $1;

-- name: GCDeleteSubject :exec
DELETE FROM subjects WHERE digest = $1;

-- name: GCDeleteBlob :execrows
-- The foreign keys from tags, files, evidence, and remote_cache restrict, so
-- a reference the re-check somehow missed fails this delete loudly.
DELETE FROM blobs WHERE digest = $1;

-- name: GCDeleteManifestSubject :exec
-- referrer_digest references blobs, so the row goes before the blob does
-- (ADR 32).
DELETE FROM manifest_subjects WHERE referrer_digest = $1;
