-- Queries behind global search (SIN-101). Every query is scoped to the
-- repositories the caller may read: the UI passes only names auth.Authorize
-- allowed, so the limit applies after the readability filter and no
-- repository outside the list can change, name, or count in the result
-- (invariant I2, security rule 8).

-- name: SearchText :many
-- One row per matching package, tag, or version, at most page_limit of each.
-- The kind column says which, and the branch order puts a prefix match before a
-- substring match so a typed name is easy to pick. A package is listed by its
-- name even when it holds no artifact yet: a claim is a name, and the package
-- page says what it has. A version is listed only while a file of it is still
-- visible, because a version whose every file the upstream stopped listing has
-- nothing to show (SIN-65).
(SELECT 'package'::text AS kind,
        r.name AS repository, r.protocol,
        p.normalized_name AS package, p.display_name AS display,
        ''::text AS name, ''::text AS digest
 FROM packages p
 JOIN repositories r ON r.id = p.repo_id
 WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
   AND (p.normalized_name ILIKE sqlc.arg('pattern')::text ESCAPE '!'
        OR p.display_name ILIKE sqlc.arg('pattern')::text ESCAPE '!')
 ORDER BY (p.normalized_name ILIKE sqlc.arg('prefix')::text ESCAPE '!'
           OR p.display_name ILIKE sqlc.arg('prefix')::text ESCAPE '!') DESC,
          p.normalized_name, r.name
 LIMIT sqlc.arg('page_limit'))
UNION ALL
(SELECT 'tag'::text,
        r.name, r.protocol,
        p.normalized_name, p.display_name,
        t.name, t.target_digest
 FROM tags t
 JOIN packages p ON p.id = t.package_id
 JOIN repositories r ON r.id = t.repo_id
 WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
   AND t.name ILIKE sqlc.arg('pattern')::text ESCAPE '!'
 ORDER BY (t.name ILIKE sqlc.arg('prefix')::text ESCAPE '!') DESC,
          r.name, p.normalized_name, t.name
 LIMIT sqlc.arg('page_limit'))
UNION ALL
(SELECT 'version'::text,
        r.name, r.protocol,
        p.normalized_name, p.display_name,
        v.version, ''::text
 FROM versions v
 JOIN packages p ON p.id = v.package_id
 JOIN repositories r ON r.id = p.repo_id
 WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
   AND v.version ILIKE sqlc.arg('pattern')::text ESCAPE '!'
   AND EXISTS (SELECT 1 FROM files f
               WHERE f.version_id = v.id AND f.upstream_gone_at IS NULL)
 ORDER BY (v.version ILIKE sqlc.arg('prefix')::text ESCAPE '!') DESC,
          r.name, p.normalized_name, v.version
 LIMIT sqlc.arg('page_limit'));

-- name: SearchDigestPlacements :many
-- The readable repositories that place a digest whose text starts with the
-- given prefix, by the placement predicate of CheckPlacement (invariant I2).
-- repo_names is the readable set, so an unreadable repository is never read:
-- an absent digest and one placed only somewhere the caller cannot read
-- produce the same empty answer. The range is a prefix on the digest text; a
-- digest is lowercase hexadecimal, so prefix || 'g' bounds it (every hex
-- digit is below 'g'). repository_blobs and files are the placement rows a
-- manifest or file push writes; tags and a hosted Hugging Face commit's
-- manifest_digest are placements too.
WITH placed AS (
    SELECT f.blob_digest AS digest, p.repo_id
    FROM files f
    JOIN versions v ON v.id = f.version_id
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
      AND f.upstream_gone_at IS NULL
      AND f.blob_digest >= sqlc.arg('prefix')::text
      AND f.blob_digest < sqlc.arg('prefix')::text || 'g'
    UNION
    SELECT t.target_digest, t.repo_id
    FROM tags t
    JOIN repositories r ON r.id = t.repo_id
    WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
      AND t.target_digest >= sqlc.arg('prefix')::text
      AND t.target_digest < sqlc.arg('prefix')::text || 'g'
    UNION
    SELECT rb.digest, rb.repo_id
    FROM repository_blobs rb
    JOIN repositories r ON r.id = rb.repo_id
    WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
      AND rb.digest >= sqlc.arg('prefix')::text
      AND rb.digest < sqlc.arg('prefix')::text || 'g'
    UNION
    SELECT v.manifest_digest, p.repo_id
    FROM versions v
    JOIN packages p ON p.id = v.package_id
    JOIN repositories r ON r.id = p.repo_id
    WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
      AND r.type = 'hosted'
      AND r.protocol = 'huggingface'
      AND v.manifest_digest IS NOT NULL
      AND v.manifest_digest >= sqlc.arg('prefix')::text
      AND v.manifest_digest < sqlc.arg('prefix')::text || 'g'
)
SELECT d.digest, r.name AS repository, r.protocol
FROM placed d
JOIN repositories r ON r.id = d.repo_id
ORDER BY d.digest, r.name
LIMIT sqlc.arg('page_limit');

-- name: FindTag :many
-- An exact image tag in the repositories the caller may read. A pasted OCI
-- reference, host/repo/image:tag, resolves through it. Reading the tag row is
-- also the placement check: the row exists only in a repository that holds
-- the manifest (invariant I2), and a tag in an unreadable repository is not in
-- repo_names, so it cannot answer.
SELECT r.name AS repository, r.protocol,
       p.normalized_name AS package, p.display_name AS display,
       t.name, t.target_digest AS digest
FROM tags t
JOIN packages p ON p.id = t.package_id
JOIN repositories r ON r.id = t.repo_id
WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
  AND p.normalized_name = sqlc.arg('normalized_name')::text
  AND t.name = sqlc.arg('tag_name')::text
ORDER BY r.name
LIMIT sqlc.arg('page_limit');

-- name: FindVersion :many
-- An exact package version in a protocol, among the repositories the caller may
-- read. A pasted PyPI (name==version) or npm (@scope/name@version) reference
-- resolves through it. A version whose every file is gone is not a result, for
-- the same reason SearchText does not list one.
SELECT r.name AS repository, r.protocol,
       p.normalized_name AS package, p.display_name AS display,
       v.version
FROM versions v
JOIN packages p ON p.id = v.package_id
JOIN repositories r ON r.id = p.repo_id
WHERE r.name = ANY(sqlc.arg('repo_names')::text[])
  AND r.protocol = sqlc.arg('protocol')::text
  AND p.normalized_name = sqlc.arg('normalized_name')::text
  AND v.version = sqlc.arg('version')::text
  AND EXISTS (SELECT 1 FROM files f
              WHERE f.version_id = v.id AND f.upstream_gone_at IS NULL)
ORDER BY r.name
LIMIT sqlc.arg('page_limit');
