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

-- name: HFHistoryFloor :one
-- The oldest event id that may belong to a repository id as it exists now. Events
-- outlive what they describe, so a repository deleted and created again under its
-- name, or an id emptied through the API, must not show its predecessor's history.
-- An id emptied through the API has a removal event for each ref it had, written in
-- the deletion's transaction and so with its time. The floor is above those ids: a
-- time is when a transaction began, and a commit that waited for the deletion's
-- lock has an earlier one, but never a smaller id. Time decides only where no event
-- marks the boundary: a new repository, and an emptied id that had no ref.
WITH ev AS NOT MATERIALIZED (
    SELECT e.id, e.to_commit, e.at FROM hf_ref_events e
    WHERE e.repository = sqlc.arg('repository')::text
      AND lower(e.package COLLATE "C") = sqlc.arg('package')::text
), emptied AS (
    SELECT d.deleted_at FROM hf_repo_deletions d
    WHERE d.repository = sqlc.arg('repository')::text
      AND lower(d.package COLLATE "C") = sqlc.arg('package')::text
    ORDER BY d.id DESC
    LIMIT 1
)
SELECT GREATEST(
    COALESCE((SELECT min(ev.id) FROM ev JOIN repositories r ON r.name = sqlc.arg('repository')::text AND ev.at >= r.created_at),
             9223372036854775807),
    (SELECT COALESCE(
        (SELECT max(ev.id) + 1 FROM ev WHERE ev.to_commit IS NULL AND ev.at = d.deleted_at),
        (SELECT min(ev.id) FROM ev WHERE ev.at >= d.deleted_at),
        9223372036854775807) FROM emptied d)
)::bigint AS floor_id;

-- name: HFHistoryStart :one
-- The event that put a commit where a revision finds it: the newest move to it on the
-- named branch, or on any branch when branch is empty. With a tag it is the newest
-- move before the tag was set, so a later revert to the same commit is not taken for
-- the tag's history.
SELECT e.id FROM hf_ref_events e
WHERE e.repository = sqlc.arg('repository')::text
  AND lower(e.package COLLATE "C") = sqlc.arg('package')::text
  AND e.id >= sqlc.arg('floor_id')::bigint
  AND e.kind = 'branch'
  AND e.to_commit = sqlc.arg('commit')::text
  AND e.from_commit IS DISTINCT FROM e.to_commit
  AND (sqlc.arg('branch')::text = '' OR e.ref = sqlc.arg('branch')::text)
  AND (sqlc.arg('tag')::text = '' OR e.id < (
      SELECT max(t.id) FROM hf_ref_events t
      WHERE t.repository = sqlc.arg('repository')::text
        AND lower(t.package COLLATE "C") = sqlc.arg('package')::text
        AND t.kind = 'tag' AND t.ref = sqlc.arg('tag')::text
        AND t.to_commit = sqlc.arg('commit')::text))
ORDER BY e.id DESC
LIMIT 1;

-- name: WalkHFHistory :many
-- Branch moves from start_id back in time, start included, at most max_rows. A
-- commit stores no parent, and a revert gives an old commit id again, so the events
-- are the history and not the versions. A move follows the previous move of its
-- branch. A branch created at a commit has no previous move, and follows the move
-- that had put that commit on a branch. Each step goes to a smaller id, so the walk
-- ends, and reads each event of the package at most once. Moves that changed
-- nothing are skipped.
WITH RECURSIVE walk AS (
    (SELECT e.id, e.ref, e.from_commit, e.to_commit, e.actor, e.message, e.at, 1 AS step
     FROM hf_ref_events e
     WHERE e.id = sqlc.arg('start_id')::bigint
       AND e.repository = sqlc.arg('repository')::text
       AND lower(e.package COLLATE "C") = sqlc.arg('package')::text
       AND e.id >= sqlc.arg('floor_id')::bigint
       AND e.kind = 'branch'
       AND e.to_commit IS NOT NULL
       AND e.from_commit IS DISTINCT FROM e.to_commit)
    UNION ALL
    SELECT p.id, p.ref, p.from_commit, p.to_commit, p.actor, p.message, p.at, w.step + 1
    FROM walk w
    CROSS JOIN LATERAL (
        SELECT e.id, e.ref, e.from_commit, e.to_commit, e.actor, e.message, e.at
        FROM hf_ref_events e
        WHERE e.repository = sqlc.arg('repository')::text
          AND lower(e.package COLLATE "C") = sqlc.arg('package')::text
          AND e.id < w.id
          AND e.id >= sqlc.arg('floor_id')::bigint
          AND e.kind = 'branch'
          AND e.to_commit IS NOT NULL
          AND e.from_commit IS DISTINCT FROM e.to_commit
          AND CASE WHEN w.from_commit IS NULL THEN e.to_commit = w.to_commit ELSE e.ref = w.ref END
        ORDER BY e.id DESC
        LIMIT 1
    ) p
    WHERE w.step < sqlc.arg('max_rows')::int
)
SELECT id, from_commit, to_commit, actor, message, at FROM walk ORDER BY step;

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

-- name: ListHFSigningKeys :many
-- Every key verification accepts, newest first. The first row signs.
SELECT id, secret, created_at FROM hf_signing_keys ORDER BY seq DESC;

-- name: LockHFSigningKeys :exec
-- Serialises key creation and rotation across replicas for one transaction.
SELECT pg_advisory_xact_lock(hashtext('sindri.hf_signing_keys'));

-- name: InsertHFSigningKey :exec
INSERT INTO hf_signing_keys (id, secret) VALUES ($1, $2);

-- name: DeleteSupersededHFSigningKeys :execrows
-- A key goes once the next newer key has been current for longer than the
-- overlap, which the caller sets above the longest URL lifetime: a URL signed
-- with it has expired by then. The newest key has no successor and stays.
DELETE FROM hf_signing_keys k
WHERE (SELECT min(n.created_at) FROM hf_signing_keys n WHERE n.seq > k.seq)
      < now() - (sqlc.arg('overlap_seconds')::bigint * interval '1 second');

-- name: UpsertHFStagedBlob :exec
-- A verified upload waiting for the commit that places it. The blob row exists:
-- the CAS reserved it before the bytes landed.
INSERT INTO hf_staged_blobs (repo_id, blob_digest, size, actor, expires_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (repo_id, blob_digest, actor)
DO UPDATE SET size = EXCLUDED.size, expires_at = EXCLUDED.expires_at;

-- name: GetHFStagedBlob :one
-- The unexpired staging this actor made for this repository, or no row.
SELECT size FROM hf_staged_blobs
WHERE repo_id = $1 AND blob_digest = $2 AND actor = $3 AND expires_at > now();

-- name: ExtendHFStagedBlob :execrows
-- Extends the expiry of an unexpired staged blob of this scope, and says by the
-- row count whether there was one.
UPDATE hf_staged_blobs SET expires_at = GREATEST(expires_at, sqlc.arg('expires_at')::timestamptz)
WHERE repo_id = $1 AND blob_digest = $2 AND actor = $3 AND expires_at > now();

-- name: DeleteHFStagedBlobs :exec
-- The commit consumed these: they are placed now.
DELETE FROM hf_staged_blobs
WHERE repo_id = $1 AND actor = $2 AND blob_digest = ANY(sqlc.arg('digests')::text[]);

-- name: UpsertHFStagedPart :exec
INSERT INTO hf_staged_parts (repo_id, actor, oid, part_number, blob_digest, size, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (repo_id, actor, oid, part_number)
DO UPDATE SET blob_digest = EXCLUDED.blob_digest, size = EXCLUDED.size, expires_at = EXCLUDED.expires_at;

-- name: ListHFStagedParts :many
SELECT part_number, blob_digest, size FROM hf_staged_parts
WHERE repo_id = $1 AND actor = $2 AND oid = $3 AND expires_at > now()
ORDER BY part_number;

-- name: DeleteHFStagedParts :exec
DELETE FROM hf_staged_parts WHERE repo_id = $1 AND actor = $2 AND oid = $3;

-- name: LockHFStagedXorb :one
-- Locks this scope's row for the hash, expired or not, and says whether it has
-- lapsed. The upsert that follows runs in the same transaction, so the answer
-- cannot change between the two: both read now() as of the transaction's start.
SELECT (expires_at <= now())::bool AS expired FROM hf_staged_xorbs
WHERE repo_id = $1 AND actor = $2 AND xorb_hash = $3
FOR UPDATE;

-- name: UpsertHFStagedXorb :one
-- A verified xorb waiting for the commit that references it. A live row keeps
-- its first bytes and only has its expiry extended. A lapsed row is replaced
-- whole by the new bytes, so it is never revived with a blob the collector may
-- be taking. inserted is true only for a row this statement created: xmax is 0
-- on a freshly inserted tuple and holds the updater's transaction id on one the
-- DO UPDATE branch rewrote. The caller ORs in the result of LockHFStagedXorb
-- for the replaced-lapsed-row case, which xmax cannot see.
INSERT INTO hf_staged_xorbs (repo_id, actor, xorb_hash, blob_digest, size, uncompressed_size, chunk_count, chunk_index, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
ON CONFLICT (repo_id, actor, xorb_hash)
DO UPDATE SET
    blob_digest       = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.blob_digest ELSE hf_staged_xorbs.blob_digest END,
    size              = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.size ELSE hf_staged_xorbs.size END,
    uncompressed_size = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.uncompressed_size ELSE hf_staged_xorbs.uncompressed_size END,
    chunk_count       = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.chunk_count ELSE hf_staged_xorbs.chunk_count END,
    chunk_index       = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.chunk_index ELSE hf_staged_xorbs.chunk_index END,
    expires_at        = CASE WHEN hf_staged_xorbs.expires_at <= now() THEN EXCLUDED.expires_at ELSE GREATEST(hf_staged_xorbs.expires_at, EXCLUDED.expires_at) END
RETURNING (xmax = 0) AS inserted;

-- name: TouchHFStagedXorb :one
-- Extends the expiry of an unexpired row of this scope and says whether there
-- was one. The upload then need not send the body again.
WITH touched AS (
    UPDATE hf_staged_xorbs SET expires_at = GREATEST(expires_at, sqlc.arg('expires_at')::timestamptz)
    WHERE repo_id = $1 AND actor = $2 AND xorb_hash = $3 AND expires_at > now()
    RETURNING 1
)
SELECT EXISTS (SELECT 1 FROM touched)::bool AS existed;

-- name: GetHFStagedXorb :one
SELECT xorb_hash, blob_digest, size, uncompressed_size, chunk_count, chunk_index FROM hf_staged_xorbs
WHERE repo_id = $1 AND actor = $2 AND xorb_hash = $3 AND expires_at > now();

-- name: ListHFStagedXorbs :many
-- The unexpired xorbs this actor staged for this repository, for several hashes.
SELECT xorb_hash, blob_digest, size, uncompressed_size, chunk_count, chunk_index FROM hf_staged_xorbs
WHERE repo_id = $1 AND actor = $2 AND expires_at > now()
  AND xorb_hash = ANY(sqlc.arg('hashes')::text[]);

-- name: ListHFStagedXorbChunkCounts :many
-- The chunk count of each unexpired xorb of this scope among the hashes, without
-- the index, so a shard's work can be capped before any index is read.
SELECT xorb_hash, chunk_count FROM hf_staged_xorbs
WHERE repo_id = $1 AND actor = $2 AND expires_at > now()
  AND xorb_hash = ANY(sqlc.arg('hashes')::text[]);

-- name: LeaseHFStagedXorbs :many
-- Leases the unexpired xorbs of this scope for a shard rebuild under one lease
-- id, and lifts their expiry to cover the lease so the rows stay roots. Expired
-- rows are skipped. Other leases of the same xorbs are untouched.
WITH touched AS (
    UPDATE hf_staged_xorbs AS x
    SET expires_at = GREATEST(x.expires_at, sqlc.arg('until')::timestamptz)
    WHERE x.repo_id = $1 AND x.actor = $2 AND x.expires_at > now()
      AND x.xorb_hash = ANY(sqlc.arg('hashes')::text[])
    RETURNING x.xorb_hash, x.blob_digest, x.size, x.uncompressed_size, x.chunk_count, x.chunk_index
), leased AS (
    INSERT INTO hf_staged_xorb_leases (repo_id, actor, xorb_hash, lease_id, leased_until)
    SELECT $1, $2, t.xorb_hash, sqlc.arg('lease_id')::uuid, sqlc.arg('until')::timestamptz FROM touched t
)
SELECT xorb_hash, blob_digest, size, uncompressed_size, chunk_count, chunk_index FROM touched;

-- name: ReleaseHFStagedXorbs :exec
-- Ends one lease and no other.
DELETE FROM hf_staged_xorb_leases
WHERE repo_id = $1 AND actor = $2 AND lease_id = $3;

-- name: InsertHFBlobXorbs :exec
-- Links a staged blob to the xorbs it was rebuilt from. The staged blob row must
-- exist: the foreign key says so.
INSERT INTO hf_staged_blob_xorbs (repo_id, actor, blob_digest, xorb_hash)
SELECT $1, $2, $3, unnest(sqlc.arg('hashes')::text[])
ON CONFLICT DO NOTHING;

-- name: InsertHFStagedBlobRanges :exec
-- Records where the terms of a rebuilt staged file landed in it. The staged blob
-- row must exist: the foreign key says so. A retry repeats rows harmlessly.
INSERT INTO hf_staged_blob_ranges (repo_id, actor, blob_digest, xorb_hash, chunk_start, chunk_end, file_offset)
SELECT $1, $2, $3, unnest(sqlc.arg('xorb_hashes')::text[]), unnest(sqlc.arg('chunk_starts')::int[]),
       unnest(sqlc.arg('chunk_ends')::int[]), unnest(sqlc.arg('file_offsets')::bigint[])
ON CONFLICT DO NOTHING;

-- name: PromoteHFStagedBlobRanges :exec
-- Promotes the ranges of the staged blobs a commit placed to the repository's
-- knowledge. Run in the consuming transaction, before the staged rows go. It
-- skips nothing a placed range already covers: an older file may be deleted
-- later, and the newer file's range is then what keeps the knowledge. Identical
-- rows are one, by the primary key (xorb, chunks, blob, offset). The cap bounds
-- what a hostile writer can make one xorb of one repository grow to; a promote
-- counts the rows before its own insert, so one batch overshoots by at most the
-- ranges of the consumed blobs.
INSERT INTO hf_xorb_ranges (repo_id, xorb_hash, chunk_start, chunk_end, blob_digest, file_offset)
SELECT g.repo_id, g.xorb_hash, g.chunk_start, g.chunk_end, g.blob_digest, g.file_offset
FROM hf_staged_blob_ranges g
WHERE g.repo_id = $1 AND g.actor = $2 AND g.blob_digest = ANY(sqlc.arg('digests')::text[])
  AND (SELECT count(*) FROM hf_xorb_ranges e WHERE e.repo_id = g.repo_id AND e.xorb_hash = g.xorb_hash)
      < sqlc.arg('max_per_xorb')::bigint
ON CONFLICT DO NOTHING;

-- name: CopyHFStagedXorbChunks :exec
-- Keeps the chunk list of every staged xorb of this scope that the named blobs'
-- ranges refer to, wherever its staged row still exists. A list that is already
-- kept has its created_at refreshed: the purge removes a list only when it is
-- old, so a list a consume just used cannot be purged by a sweep that took its
-- snapshot before the consume committed.
INSERT INTO hf_xorb_chunks (repo_id, xorb_hash, chunk_count, chunk_index)
SELECT x.repo_id, x.xorb_hash, x.chunk_count, x.chunk_index
FROM hf_staged_xorbs x
WHERE x.repo_id = $1 AND x.actor = $2
  AND x.xorb_hash IN (
      SELECT g.xorb_hash FROM hf_staged_blob_ranges g
      WHERE g.repo_id = $1 AND g.actor = $2 AND g.blob_digest = ANY(sqlc.arg('digests')::text[]))
ON CONFLICT (repo_id, xorb_hash) DO UPDATE SET created_at = now();

-- name: ListHFXorbPlacedRanges :many
-- For each term (xorb, chunk_start, chunk_end), the ranges of this repository
-- that intersect it and whose blob is still placed in it. Placement is checked
-- here, in the one statement, every time (I2). A term never needs more ranges
-- than it has chunks, so each is limited to that many: the widest overlap
-- first, then the newest. The rows are bounded by the chunks the terms span. A
-- range two terms share comes back once per term; the caller merges.
SELECT t.xorb_hash::text AS xorb_hash, r.chunk_start, r.chunk_end, r.blob_digest, r.file_offset
FROM (
    SELECT h.xorb_hash, s.chunk_start, e.chunk_end
    FROM unnest(sqlc.arg('xorb_hashes')::text[]) WITH ORDINALITY AS h(xorb_hash, n)
    JOIN unnest(sqlc.arg('starts')::int[]) WITH ORDINALITY AS s(chunk_start, n) ON s.n = h.n
    JOIN unnest(sqlc.arg('ends')::int[]) WITH ORDINALITY AS e(chunk_end, n) ON e.n = h.n
) t
-- The kept chunk list bounds each term, whatever the caller sent: a xorb with
-- no list yields no rows, and a term is limited to the chunks it spans inside
-- the list, not to the width the client claimed.
JOIN hf_xorb_chunks c ON c.repo_id = $1 AND c.xorb_hash = t.xorb_hash
CROSS JOIN LATERAL (
    SELECT x.chunk_start, x.chunk_end, x.blob_digest, x.file_offset
    FROM hf_xorb_ranges x
    WHERE x.repo_id = $1 AND x.xorb_hash = t.xorb_hash
      AND x.chunk_start < t.chunk_end AND x.chunk_end > t.chunk_start
      AND EXISTS (SELECT 1 FROM hf_placed_blobs pb WHERE pb.repo_id = x.repo_id AND pb.digest = x.blob_digest)
    ORDER BY (least(x.chunk_end, t.chunk_end) - greatest(x.chunk_start, t.chunk_start)) DESC,
             x.created_at DESC, x.chunk_start, x.file_offset
    LIMIT (least(t.chunk_end, c.chunk_count) - least(t.chunk_start, c.chunk_count))
) r;

-- name: DeleteHFXorbRange :exec
-- Drops one range the adapter found, twice, to disagree with the bytes it names.
-- Scoped to the repository; the purge removes a chunk list left with no range.
DELETE FROM hf_xorb_ranges
WHERE repo_id = $1 AND xorb_hash = $2 AND chunk_start = $3 AND chunk_end = $4
  AND blob_digest = $5 AND file_offset = $6;

-- name: ListHFXorbChunkLists :many
-- The kept chunk lists of these xorbs in this repository, with the index.
SELECT xorb_hash, chunk_count, chunk_index FROM hf_xorb_chunks
WHERE repo_id = $1 AND xorb_hash = ANY(sqlc.arg('hashes')::text[]);

-- name: ListHFXorbKnowledgeCounts :many
-- The chunk count of each xorb that has at least one placed range, without the
-- index, so a shard's work can be capped before any index is read.
SELECT c.xorb_hash, c.chunk_count FROM hf_xorb_chunks c
WHERE c.repo_id = $1 AND c.xorb_hash = ANY(sqlc.arg('hashes')::text[])
  AND EXISTS (
      SELECT 1 FROM hf_xorb_ranges r
      WHERE r.repo_id = c.repo_id AND r.xorb_hash = c.xorb_hash
        AND EXISTS (SELECT 1 FROM hf_placed_blobs pb WHERE pb.repo_id = r.repo_id AND pb.digest = r.blob_digest));

-- name: LockConsumedHFStagedXorbs :many
-- Step one of consuming xorbs, in the transaction that deletes the consumed
-- staged blobs and before it, so the links are still there. Locks, in hash
-- order so two consumes cannot deadlock, the xorbs of the scope that those
-- blobs were rebuilt from and that no other staged blob still links. Whether a
-- shard leases them is NOT decided here: DeleteLockedHFStagedXorbs decides it
-- in a later statement, with a snapshot taken after these locks are held.
SELECT x.xorb_hash FROM hf_staged_xorbs x
WHERE x.repo_id = $1 AND x.actor = $2
  AND EXISTS (
      SELECT 1 FROM hf_staged_blob_xorbs l
      WHERE l.repo_id = x.repo_id AND l.actor = x.actor AND l.xorb_hash = x.xorb_hash
        AND l.blob_digest = ANY(sqlc.arg('digests')::text[]))
  AND NOT EXISTS (
      SELECT 1 FROM hf_staged_blob_xorbs l
      WHERE l.repo_id = x.repo_id AND l.actor = x.actor AND l.xorb_hash = x.xorb_hash
        AND NOT (l.blob_digest = ANY(sqlc.arg('digests')::text[])))
ORDER BY x.xorb_hash
FOR UPDATE OF x;

-- name: DeleteLockedHFStagedXorbs :exec
-- Step two: deletes the xorbs step one locked that no unexpired lease
-- protects. Under READ COMMITTED a statement that waits on a row lock re-checks
-- the row but not a subquery on another table, so the lease test must not share
-- a statement with the wait. This statement starts after the locks are held, so
-- its snapshot sees every lease that committed before them, and a lease that
-- comes later blocks on the row lock until the consume commits and then finds
-- no row.
DELETE FROM hf_staged_xorbs x
WHERE x.repo_id = $1 AND x.actor = $2
  AND x.xorb_hash = ANY(sqlc.arg('hashes')::text[])
  AND NOT EXISTS (
      SELECT 1 FROM hf_staged_xorb_leases z
      WHERE z.repo_id = x.repo_id AND z.actor = x.actor AND z.xorb_hash = x.xorb_hash
        AND z.leased_until > now());

-- name: DeleteExpiredHFStaging :one
-- Rows only, never bytes: an expired row stops being a root, and the garbage
-- collector reclaims the blob when nothing else reaches it. The sweep deletes
-- the rows of a blob it collects; this deletes the rows of a blob that lives on
-- for another reason, so they do not pile up.
WITH blobs_gone AS (
    DELETE FROM hf_staged_blobs WHERE expires_at <= now() RETURNING 1
), parts_gone AS (
    DELETE FROM hf_staged_parts WHERE expires_at <= now() RETURNING 1
), xorbs_gone AS (
    DELETE FROM hf_staged_xorbs WHERE expires_at <= now() RETURNING 1
), leases_gone AS (
    DELETE FROM hf_staged_xorb_leases WHERE leased_until <= now() RETURNING 1
), ranges_gone AS (
    -- Knowledge whose source blob is no longer placed in its repository is dead.
    DELETE FROM hf_xorb_ranges r
    WHERE NOT EXISTS (SELECT 1 FROM hf_placed_blobs pb WHERE pb.repo_id = r.repo_id AND pb.digest = r.blob_digest)
    RETURNING r.repo_id, r.xorb_hash
), chunks_gone AS (
    -- Sibling statements share one snapshot and so do not see ranges_gone's
    -- deletes: a chunk list is dead when no range of it is still placed. It
    -- must also be an hour old. A consume promotes ranges and keeps the list in
    -- one transaction, but this sweep's snapshot can predate that commit and
    -- see a list with no range yet; the copy refreshes created_at, so a list a
    -- consume just used is never old enough to go.
    DELETE FROM hf_xorb_chunks c
    WHERE c.created_at < now() - interval '1 hour'
      AND NOT EXISTS (
        SELECT 1 FROM hf_xorb_ranges r
        WHERE r.repo_id = c.repo_id AND r.xorb_hash = c.xorb_hash
          AND EXISTS (SELECT 1 FROM hf_placed_blobs pb WHERE pb.repo_id = r.repo_id AND pb.digest = r.blob_digest))
    RETURNING 1
)
SELECT ((SELECT count(*) FROM blobs_gone) + (SELECT count(*) FROM parts_gone) + (SELECT count(*) FROM xorbs_gone) + (SELECT count(*) FROM leases_gone)
      + (SELECT count(*) FROM ranges_gone) + (SELECT count(*) FROM chunks_gone))::bigint AS removed;

-- name: GetBlobSize :one
SELECT size FROM blobs WHERE digest = $1;

-- name: LockHFClaimRows :many
-- The package rows of a Hugging Face organisation claim: the exact names
-- ("models/acme", "datasets/acme") and the prefixes ("models/acme/"). They are
-- locked, so a commit that would reuse a row waits for the release.
SELECT p.id, p.normalized_name,
       EXISTS (SELECT 1 FROM versions v WHERE v.package_id = p.id)::bool AS has_versions
FROM packages p
WHERE p.repo_id = sqlc.arg('repo_id')
  AND (p.normalized_name = ANY(sqlc.arg('names')::text[])
       OR EXISTS (
           SELECT 1 FROM unnest(sqlc.arg('prefixes')::text[]) AS pre
           WHERE starts_with(p.normalized_name, pre)))
ORDER BY p.normalized_name
FOR UPDATE OF p;

-- name: ListHFPackageVersionIDs :many
SELECT id FROM versions WHERE package_id = $1;

-- name: DeleteHFRef :execrows
DELETE FROM hf_refs WHERE package_id = $1 AND ref = $2 AND kind = $3;

-- name: ListHFStagedBlobs :many
-- The unexpired staging this actor made for this repository, for several digests.
SELECT blob_digest, size FROM hf_staged_blobs
WHERE repo_id = $1 AND actor = $2 AND expires_at > now()
  AND blob_digest = ANY(sqlc.arg('digests')::text[]);

-- name: DeleteOtherHFSigningKeys :execrows
-- Revokes every key but the one named: a leaked key stops verifying at once, and
-- so does every URL signed with an older one.
DELETE FROM hf_signing_keys WHERE id <> $1;

-- name: HFPackageHasLedgerHistory :one
-- Whether any commit of a package has a manifest the lifecycle ledger refers to.
SELECT EXISTS (
    SELECT 1 FROM versions v
    JOIN lifecycle_events e ON e.subject_digest = v.manifest_digest
    WHERE v.package_id = $1
)::bool AS has_history;

-- name: InsertHFRepoDeletion :exec
INSERT INTO hf_repo_deletions (repository, package, commits, deleted_by)
VALUES ($1, $2, $3, $4);
