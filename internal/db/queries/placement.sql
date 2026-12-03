-- name: CreateRepository :one
INSERT INTO repositories (name, type, protocol, config, locked, managed_by)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetRepositoryByName :one
SELECT * FROM repositories
WHERE name = $1;

-- name: GetRepositoryByID :one
SELECT * FROM repositories
WHERE id = $1;

-- name: ListRepositories :many
SELECT * FROM repositories
WHERE (sqlc.narg('after_name')::text IS NULL OR name > sqlc.narg('after_name'))
ORDER BY name
LIMIT sqlc.arg('page_limit');

-- name: DeleteRepositoryByName :execrows
DELETE FROM repositories
WHERE name = $1;

-- name: UpsertBlob :one
-- Every placement touches last_seen_at, so a blob being placed right now is
-- inside the collector's grace period (ADR 19).
INSERT INTO blobs (digest, size, storage_backend)
VALUES ($1, $2, $3)
ON CONFLICT (digest) DO UPDATE
SET size = EXCLUDED.size,
    last_seen_at = now()
RETURNING *;

-- name: ReserveBlob :exec
-- The write intent for bytes whose digest has been computed from the bytes
-- themselves. It runs, and commits, before the bytes are written, so every
-- byte object the CAS holds has a row the collector can see, and a blob the
-- collector is deleting blocks this until it has finished (ADR 19).
INSERT INTO blobs (digest, size, storage_backend)
VALUES ($1, $2, $3)
ON CONFLICT (digest) DO UPDATE
SET size = EXCLUDED.size,
    last_seen_at = now();

-- name: TouchBlob :execrows
-- The write intent for a claimed digest the server has not verified yet. It
-- only refreshes an existing row: an unverified claim never creates one.
UPDATE blobs
SET last_seen_at = now()
WHERE digest = $1;

-- name: InsertBlobPlaceholder :exec
-- Records a blob a proxied manifest references before its bytes are fetched,
-- so manifest_children can point at it. An existing row is left alone: its
-- size came from real bytes and a descriptor's claim must not replace it.
INSERT INTO blobs (digest, size, storage_backend)
VALUES ($1, $2, $3)
ON CONFLICT (digest) DO NOTHING;

-- name: GetBlob :one
SELECT * FROM blobs
WHERE digest = $1;

-- name: GetOrCreatePackage :one
INSERT INTO packages (repo_id, normalized_name, display_name)
VALUES ($1, $2, $3)
ON CONFLICT (repo_id, normalized_name) DO UPDATE
SET display_name = EXCLUDED.display_name
RETURNING *;

-- name: GetPackageByRepoAndName :one
SELECT * FROM packages
WHERE repo_id = $1 AND normalized_name = $2;

-- name: ListPackagesByRepo :many
-- A hosted package row outlives its last version, because it is the name's
-- claim. Such a name has nothing to show, so it is not listed. OCI is exempt:
-- an image is a package and tags, and never has a versions row. A version whose
-- every file upstream stopped listing has nothing to show either (SIN-65).
SELECT p.* FROM packages p
JOIN repositories r ON r.id = p.repo_id
WHERE p.repo_id = sqlc.arg('repo_id')
  AND (sqlc.narg('after_name')::text IS NULL OR p.normalized_name > sqlc.narg('after_name'))
  AND (r.protocol = 'oci' OR EXISTS (
        SELECT 1 FROM versions v
        JOIN files f ON f.version_id = v.id AND f.upstream_gone_at IS NULL
        WHERE v.package_id = p.id))
ORDER BY p.normalized_name
LIMIT sqlc.arg('page_limit');

-- name: GetOrCreateVersion :one
INSERT INTO versions (package_id, version)
VALUES ($1, $2)
ON CONFLICT (package_id, version) DO UPDATE
SET version = EXCLUDED.version
RETURNING *;

-- name: GetVersion :one
SELECT * FROM versions
WHERE package_id = $1 AND version = $2;

-- name: ListVersionsByPackage :many
-- A version whose every file upstream stopped listing is hidden (SIN-65).
SELECT * FROM versions
WHERE package_id = sqlc.arg('package_id')
  AND EXISTS (SELECT 1 FROM files f WHERE f.version_id = versions.id AND f.upstream_gone_at IS NULL)
  AND (sqlc.narg('after_version')::text IS NULL OR version > sqlc.narg('after_version'))
ORDER BY version
LIMIT sqlc.arg('page_limit');

-- name: UpsertFile :one
INSERT INTO files (version_id, blob_digest, filename, media_type, metadata)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (version_id, filename) DO UPDATE
SET blob_digest = EXCLUDED.blob_digest,
    media_type = EXCLUDED.media_type,
    metadata = EXCLUDED.metadata
RETURNING *;

-- name: InsertFileImmutable :one
-- Places a file that may never be replaced by different bytes. The DO UPDATE
-- is a no-op refresh of the derived columns and fires only when the stored
-- digest already equals the incoming one, so a re-upload of identical bytes is
-- idempotent and a re-upload of different bytes returns no row at all.
INSERT INTO files (version_id, blob_digest, filename, media_type, metadata)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (version_id, filename) DO UPDATE
SET media_type = EXCLUDED.media_type,
    metadata = EXCLUDED.metadata,
    upstream_gone_at = NULL
WHERE files.blob_digest = EXCLUDED.blob_digest
RETURNING *;

-- name: CountPackageFilesWithFilename :one
-- Counts the same filename under a *different* version of one package. The
-- files unique constraint is per version, so this is what stops one filename
-- from resolving to two different blobs on the version-less download path.
SELECT count(*) FROM files f
JOIN versions v ON v.id = f.version_id
WHERE v.package_id = sqlc.arg('package_id')
  AND f.filename = sqlc.arg('filename')
  AND f.version_id <> sqlc.arg('version_id');

-- name: DeletePackageFilesByFilename :many
-- Unlinks one filename under every version of a package and says which
-- versions held it. Hosted PyPI delete uses it (SIN-75): the version-less
-- download path resolves by filename alone, so a delete cannot leave a copy
-- under another version.
WITH gone AS (
    DELETE FROM files f
    WHERE f.filename = sqlc.arg('filename')
      AND f.version_id IN (SELECT pv.id FROM versions pv WHERE pv.package_id = sqlc.arg('package_id'))
    RETURNING f.version_id
)
SELECT v.id AS version_id, v.version
FROM versions v
JOIN gone ON gone.version_id = v.id;

-- name: GetFile :one
SELECT f.* FROM files f
JOIN versions v ON v.id = f.version_id
JOIN packages p ON p.id = v.package_id
JOIN repositories r ON r.id = p.repo_id
WHERE r.name = $1
  AND p.normalized_name = $2
  AND v.version = $3
  AND f.filename = $4;

-- name: GetFileByFilename :one
SELECT f.*, v.version, b.size AS blob_size FROM files f
JOIN versions v ON v.id = f.version_id
JOIN packages p ON p.id = v.package_id
JOIN repositories r ON r.id = p.repo_id
JOIN blobs b ON b.digest = f.blob_digest
WHERE r.name = $1
  AND p.normalized_name = $2
  AND f.filename = $3
  AND f.upstream_gone_at IS NULL
ORDER BY v.version, f.id
LIMIT 1;

-- name: ProxyFileGone :one
-- Whether a refresh flagged the file as gone upstream. Called only after
-- GetFileByFilename found nothing, which hides flagged rows.
SELECT EXISTS (
    SELECT 1 FROM files f
    JOIN versions v ON v.id = f.version_id
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE r.name = $1
      AND p.normalized_name = $2
      AND f.filename = $3
      AND f.upstream_gone_at IS NOT NULL
) AS gone;

-- name: ListFilesByPackage :many
SELECT f.id, f.version_id, f.blob_digest, f.filename, f.media_type, f.metadata,
       f.yanked_at, f.yank_reason,
       v.version, v.published_at, b.size AS blob_size
FROM files f
JOIN versions v ON v.id = f.version_id
JOIN packages p ON p.id = v.package_id
JOIN repositories r ON r.id = p.repo_id
JOIN blobs b ON b.digest = f.blob_digest
WHERE r.name = sqlc.arg('repo_name')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND f.upstream_gone_at IS NULL
ORDER BY v.version, f.filename;

-- name: DeleteFile :execrows
DELETE FROM files f
USING versions v, packages p, repositories r
WHERE f.version_id = v.id
  AND v.package_id = p.id
  AND p.repo_id = r.id
  AND r.name = $1
  AND p.normalized_name = $2
  AND v.version = $3
  AND f.filename = $4;

-- name: CountFilesByVersion :one
SELECT count(*)::bigint FROM files
WHERE version_id = $1;

-- name: DeleteVersionIfEmpty :execrows
DELETE FROM versions v
WHERE v.id = sqlc.arg('id')
  AND NOT EXISTS (SELECT 1 FROM files f WHERE f.version_id = sqlc.arg('id'));

-- name: CountVersionsByPackage :one
SELECT count(*)::bigint FROM versions
WHERE package_id = $1;

-- name: DeletePackageIfEmpty :execrows
DELETE FROM packages p
WHERE p.id = sqlc.arg('id')
  AND NOT EXISTS (SELECT 1 FROM versions v WHERE v.package_id = sqlc.arg('id'));

-- name: LinkRepositoryBlob :exec
INSERT INTO repository_blobs (repo_id, digest)
VALUES ($1, $2)
ON CONFLICT (repo_id, digest) DO NOTHING;

-- name: IsBlobLinkedToRepository :one
-- Placement of one digest in one repository by id: the check a manifest put
-- makes for each child, inside its transaction.
SELECT EXISTS (
  SELECT 1 FROM repository_blobs
  WHERE repo_id = $1 AND digest = $2
) AS linked;

-- name: UnlinkRepositoryBlob :execrows
DELETE FROM repository_blobs
WHERE repo_id = $1 AND digest = $2;

-- name: UpsertTag :one
INSERT INTO tags (repo_id, package_id, name, target_digest)
VALUES ($1, $2, $3, $4)
ON CONFLICT (repo_id, package_id, name) DO UPDATE
SET target_digest = EXCLUDED.target_digest
RETURNING *;

-- name: GetTag :one
SELECT t.* FROM tags t
JOIN repositories r ON r.id = t.repo_id
JOIN packages p ON p.id = t.package_id
WHERE r.name = sqlc.arg('repo_name')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND t.name = sqlc.arg('tag_name');

-- name: DeleteTag :execrows
DELETE FROM tags t
USING repositories r, packages p
WHERE t.repo_id = r.id
  AND t.package_id = p.id
  AND r.name = sqlc.arg('repo_name')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND t.name = sqlc.arg('tag_name');

-- name: ListTags :many
SELECT t.name FROM tags t
JOIN repositories r ON r.id = t.repo_id
JOIN packages p ON p.id = t.package_id
WHERE r.name = sqlc.arg('repo_name')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND (sqlc.narg('after_name')::text IS NULL OR t.name > sqlc.narg('after_name'))
ORDER BY t.name
LIMIT sqlc.arg('page_limit');

-- name: DeleteTagsByDigest :exec
DELETE FROM tags
WHERE repo_id = $1 AND target_digest = $2;

-- name: UpsertManifestChild :exec
INSERT INTO manifest_children (parent_digest, child_digest)
VALUES ($1, $2)
ON CONFLICT (parent_digest, child_digest) DO NOTHING;

-- name: DeleteManifestChildren :exec
DELETE FROM manifest_children
WHERE parent_digest = $1;

-- name: CheckPlacement :one
-- Invariant I2: a digest is readable in a repository only when a placement
-- row (file, tag, or repository_blobs) links it into that repository.
SELECT EXISTS (
    SELECT 1
    FROM files f
    JOIN versions v ON v.id = f.version_id
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE r.name = sqlc.arg('repo_name')
      AND f.blob_digest = sqlc.arg('digest')
      AND f.upstream_gone_at IS NULL
    UNION ALL
    SELECT 1
    FROM tags t
    JOIN repositories r ON r.id = t.repo_id
    WHERE r.name = sqlc.arg('repo_name')
      AND t.target_digest = sqlc.arg('digest')
    UNION ALL
    SELECT 1
    FROM repository_blobs rb
    JOIN repositories r ON r.id = rb.repo_id
    WHERE r.name = sqlc.arg('repo_name')
      AND rb.digest = sqlc.arg('digest')
    UNION ALL
    -- A hosted Hugging Face commit's subject is its manifest, which no files row
    -- holds. It is placed in the repository that holds the version recording it,
    -- and in no other (ADR 37).
    SELECT 1
    FROM versions v
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE r.name = sqlc.arg('repo_name')
      AND r.type = 'hosted'
      AND r.protocol = 'huggingface'
      AND v.manifest_digest = sqlc.arg('digest')
)::bool AS placed;

-- name: InsertRetiredFile :exec
-- Remembers that a hosted repository published and then deleted this file
-- (SIN-52). Idempotent: a name retires once. Keyed by repository and
-- normalized name so a claim release (SIN-56) does not forget it; package_id
-- is kept populated for a binary one version back.
INSERT INTO retired_files (package_id, repo_id, name, version, filename)
VALUES (sqlc.arg('package_id')::uuid, sqlc.arg('repo_id')::uuid, sqlc.arg('name')::text, sqlc.arg('version'), sqlc.arg('filename'))
ON CONFLICT (repo_id, name, version, filename) DO NOTHING;

-- name: IsVersionRetired :one
SELECT EXISTS (
    SELECT 1 FROM retired_files
    WHERE repo_id = sqlc.arg('repo_id')::uuid AND name = sqlc.arg('name')::text AND version = sqlc.arg('version')
);

-- name: IsFilenameRetired :one
-- By filename within the package, whichever version it was under: the
-- version-less PyPI download path resolves by filename alone.
SELECT EXISTS (
    SELECT 1 FROM retired_files
    WHERE repo_id = sqlc.arg('repo_id')::uuid AND name = sqlc.arg('name')::text AND filename = sqlc.arg('filename')
);

-- name: InsertManifestSubject :exec
-- Records what a hosted manifest says about its subject (ADR 32). The facts
-- come from the bytes, and the row is shared by every repository that places
-- the digest, so a later push of the same digest never changes it.
INSERT INTO manifest_subjects (referrer_digest, subject_digest, media_type, artifact_type, size, annotations)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (referrer_digest) DO NOTHING;

-- name: ListReferrers :many
-- Invariant I2: only referrers placed in this repository are listed. The
-- repository_blobs join is the placement check; without it every tenant's
-- signatures would be visible through any repository that holds the subject.
SELECT ms.referrer_digest, ms.media_type, ms.artifact_type, ms.size, ms.annotations
FROM manifest_subjects ms
JOIN repository_blobs rb
  ON rb.repo_id = sqlc.arg('repo_id') AND rb.digest = ms.referrer_digest
WHERE ms.subject_digest = sqlc.arg('subject_digest')
  AND (sqlc.arg('artifact_type')::text = '' OR ms.artifact_type = sqlc.arg('artifact_type')::text)
  AND ms.referrer_digest > sqlc.arg('after_digest')::text
ORDER BY ms.referrer_digest
LIMIT sqlc.arg('page_limit');

-- name: ListNewestReferrers :many
-- Invariant I2: placed in this repository, as ListReferrers. Newest first (the
-- referrer manifest blob's creation time, then digest), which is the order the
-- signature verifier reads them in, so that a pusher cannot hide a real
-- signature behind older junk.
SELECT ms.referrer_digest
FROM manifest_subjects ms
JOIN repository_blobs rb
  ON rb.repo_id = sqlc.arg('repo_id') AND rb.digest = ms.referrer_digest
JOIN blobs b ON b.digest = ms.referrer_digest
WHERE ms.subject_digest = sqlc.arg('subject_digest')
  AND ms.artifact_type = sqlc.arg('artifact_type')::text
ORDER BY b.created_at DESC, ms.referrer_digest DESC
LIMIT sqlc.arg('page_limit');

-- name: InsertBlockedDigest :one
-- Idempotent: a second block of the same digest keeps the first audit row.
WITH ins AS (
    INSERT INTO repository_blocked_digests (repo_id, digest, blocked_by, reason)
    VALUES ($1, $2, $3, $4)
    ON CONFLICT (repo_id, digest) DO NOTHING
    RETURNING *
)
SELECT * FROM ins
UNION ALL
SELECT * FROM repository_blocked_digests
WHERE repo_id = $1 AND digest = $2
LIMIT 1;

-- name: DeleteBlockedDigest :execrows
DELETE FROM repository_blocked_digests
WHERE repo_id = $1 AND digest = $2;

-- name: ListBlockedDigests :many
SELECT * FROM repository_blocked_digests
WHERE repo_id = $1
ORDER BY blocked_at, digest;

-- name: IsDigestBlocked :one
SELECT EXISTS (
    SELECT 1 FROM repository_blocked_digests b
    JOIN repositories r ON r.id = b.repo_id
    WHERE r.name = sqlc.arg('repo_name') AND b.digest = sqlc.arg('digest')
) AS blocked;

-- name: DeleteRemoteCacheByBlobDigest :execrows
DELETE FROM remote_cache
WHERE repo_id = $1 AND blob_digest = $2;

-- name: ListManifestChildren :many
SELECT child_digest FROM manifest_children
WHERE parent_digest = $1;

-- name: IsChildReferencedInRepo :one
-- True when a manifest still placed in the repository, other than the ones
-- being evicted, lists child among its children.
SELECT EXISTS (
    SELECT 1 FROM manifest_children mc
    JOIN repository_blobs rb ON rb.digest = mc.parent_digest AND rb.repo_id = sqlc.arg('repo_id')
    WHERE mc.child_digest = sqlc.arg('child')
      AND NOT (mc.parent_digest = ANY(sqlc.arg('evicting')::text[]))
) AS referenced;

-- name: DeleteRemoteCacheByManifestDigestKey :execrows
-- Removes a proxy's cache entries for one manifest reached by digest, whatever
-- the image: keys are "<prefix><image>:<digest>".
DELETE FROM remote_cache
WHERE repo_id = sqlc.arg('repo_id')
  AND starts_with(cache_key, sqlc.arg('prefix')::text)
  AND right(cache_key, length(sqlc.arg('digest')::text) + 1) = ':' || sqlc.arg('digest')::text;

-- name: ListTagTargets :many
-- A tag's name and the digest it points at. A tag row is itself a placement
-- of that digest in the repository (CheckPlacement), so the pair needs no
-- second lookup.
-- shared is how many tags of the same image name this digest, itself included,
-- so the UI can say that two tags are one image without paging through all.
SELECT t.name, t.target_digest,
       (SELECT count(*) FROM tags t2
         WHERE t2.repo_id = t.repo_id AND t2.package_id = t.package_id
           AND t2.target_digest = t.target_digest)::bigint AS shared
FROM tags t
JOIN repositories r ON r.id = t.repo_id
JOIN packages p ON p.id = t.package_id
WHERE r.name = sqlc.arg('repo_name')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND (sqlc.narg('after_name')::text IS NULL OR t.name > sqlc.narg('after_name'))
ORDER BY t.name
LIMIT sqlc.arg('page_limit');

-- name: LockClaimRows :many
-- The package rows that make up one claim: the exact name, plus every name in
-- the scope when scope_prefix is not empty. They are locked, so a publish that
-- would reuse a row (npm.sql locks it too) waits for the release. has_versions
-- says whether the row still holds anything.
SELECT p.id, p.normalized_name,
       EXISTS (SELECT 1 FROM versions v WHERE v.package_id = p.id)::bool AS has_versions
FROM packages p
WHERE p.repo_id = sqlc.arg('repo_id')
  AND (p.normalized_name = sqlc.arg('normalized_name')
       OR (sqlc.arg('scope_prefix')::text <> ''
           AND starts_with(p.normalized_name, sqlc.arg('scope_prefix')::text)))
ORDER BY p.normalized_name
FOR UPDATE OF p;

-- name: InsertClaimRelease :one
INSERT INTO repository_claim_releases (repo_id, name, released, released_by, reason)
VALUES ($1, $2, $3, $4, $5)
RETURNING *;

-- name: ListClaimReleases :many
SELECT * FROM repository_claim_releases
WHERE repo_id = $1
ORDER BY released_at, id;

-- name: YankVersionFiles :execrows
-- Marks every file of a hosted PyPI version yanked (PEP 592), as PyPI's own UI
-- does. Yanking again replaces the reason and who yanked, and keeps the
-- original yanked_at so the first yank stays the answer to "since when".
UPDATE files f
SET yanked_at = COALESCE(f.yanked_at, now()),
    yank_reason = sqlc.arg('reason')::text,
    yanked_by = sqlc.arg('actor')::text
FROM versions v, packages p
WHERE f.version_id = v.id
  AND v.package_id = p.id
  AND p.repo_id = sqlc.arg('repo_id')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND v.version = sqlc.arg('version')
  AND f.upstream_gone_at IS NULL;

-- name: UnyankVersionFiles :execrows
UPDATE files f
SET yanked_at = NULL, yank_reason = NULL, yanked_by = NULL
FROM versions v, packages p
WHERE f.version_id = v.id
  AND v.package_id = p.id
  AND p.repo_id = sqlc.arg('repo_id')
  AND p.normalized_name = sqlc.arg('normalized_name')
  AND v.version = sqlc.arg('version')
  AND f.upstream_gone_at IS NULL;
