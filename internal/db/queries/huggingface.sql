-- name: HFOrgClaimedInRepo :one
-- A hosted Hugging Face repository claims a whole organisation across models and
-- datasets, root-level names included (ADR 37 decision 6). names holds the exact
-- package names that claim it ("models/acme", "datasets/acme") and prefixes the
-- "models/acme/" forms. starts_with, not LIKE, so a name needs no escaping.
SELECT EXISTS (
    SELECT 1 FROM packages
    WHERE repo_id = sqlc.arg('repo_id')
      AND (normalized_name = ANY(sqlc.arg('names')::text[])
           OR EXISTS (
               SELECT 1 FROM unnest(sqlc.arg('prefixes')::text[]) AS pre
               WHERE starts_with(normalized_name, pre)))
)::bool AS exists;

-- name: ListHFCommitFiles :many
-- Every file of one commit: the placement rows a resolve reads and a manifest is
-- derived from. A file upstream no longer lists is hidden, as everywhere.
SELECT f.filename, f.blob_digest, f.metadata, b.size AS blob_size
FROM files f
JOIN blobs b ON b.digest = f.blob_digest
WHERE f.version_id = $1
  AND f.upstream_gone_at IS NULL
ORDER BY f.filename COLLATE "C";

-- name: GetHFFile :one
-- One file of one commit by path. The column list matches GetFileByFilename, so
-- the registry reads it through the same placement-checked opener.
SELECT f.*, v.version, b.size AS blob_size FROM files f
JOIN versions v ON v.id = f.version_id
JOIN packages p ON p.id = v.package_id
JOIN repositories r ON r.id = p.repo_id
JOIN blobs b ON b.digest = f.blob_digest
WHERE r.name = $1
  AND p.normalized_name = $2
  AND v.version = $3
  AND f.filename = $4
  AND f.upstream_gone_at IS NULL;

-- name: GetHFRef :one
SELECT hr.ref, hr.kind, v.version
FROM hf_refs hr
JOIN versions v ON v.id = hr.version_id
WHERE hr.package_id = $1 AND hr.ref = $2;

-- name: ListHFRefs :many
SELECT hr.ref, hr.kind, v.version
FROM hf_refs hr
JOIN versions v ON v.id = hr.version_id
WHERE hr.package_id = $1
ORDER BY hr.kind, hr.ref COLLATE "C";

-- name: UpsertHFRef :exec
INSERT INTO hf_refs (package_id, ref, kind, version_id)
VALUES ($1, $2, $3, $4)
ON CONFLICT (package_id, ref) DO UPDATE SET version_id = EXCLUDED.version_id
WHERE hf_refs.kind = EXCLUDED.kind;

-- name: InsertHFRefEvent :exec
INSERT INTO hf_ref_events (repository, package, ref, kind, from_commit, to_commit, actor, message)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8);

-- name: SetVersionManifest :exec
UPDATE versions SET manifest_digest = $2 WHERE id = $1;

-- name: ListHFCommits :many
-- Commits of a package, newest first, with what the UI shows of each.
SELECT v.version, v.published_at, v.manifest_digest,
       (SELECT count(*) FROM files f WHERE f.version_id = v.id AND f.upstream_gone_at IS NULL)::bigint AS file_count,
       (SELECT COALESCE(sum(b.size), 0) FROM files f JOIN blobs b ON b.digest = f.blob_digest
         WHERE f.version_id = v.id AND f.upstream_gone_at IS NULL)::bigint AS total_size
FROM versions v
WHERE v.package_id = $1
ORDER BY v.published_at DESC NULLS LAST, v.version;

-- name: LatestHFRevisionDoc :one
-- The stored revision document of a proxied package that was fetched last, by the
-- cache-key prefix "hf:rev:<package>:". starts_with, not LIKE, so a name needs no
-- escaping.
SELECT rc.blob_digest
FROM remote_cache rc
WHERE rc.repo_id = sqlc.arg('repo_id')
  AND starts_with(rc.cache_key, sqlc.arg('prefix')::text)
  AND rc.status = 'hit'
  AND rc.blob_digest IS NOT NULL
ORDER BY rc.fetched_at DESC
LIMIT 1;
